package activation

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const windowsInterruptHelper = "OBS_COPILOT_WINDOWS_INTERRUPT_HELPER"

func TestWindowsExecuteTargetInterruptWrapper(t *testing.T) {
	if os.Getenv(windowsInterruptHelper) != "wrapper" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		os.Exit(91)
	}
	env := append(os.Environ(), windowsInterruptHelper+"=native")
	os.Exit(executeTarget(self, []string{"-test.run=^TestWindowsExecuteTargetInterruptNative$"}, env))
}

func TestWindowsExecuteTargetInterruptNative(t *testing.T) {
	if os.Getenv(windowsInterruptHelper) != "native" {
		return
	}
	interrupts := make(chan os.Signal, 2)
	signal.Notify(interrupts, os.Interrupt)
	path := os.Getenv("OBS_COPILOT_WINDOWS_INTERRUPT_DIR")
	if os.WriteFile(filepath.Join(path, "ready"), []byte(strconv.Itoa(os.Getpid())), 0600) != nil {
		os.Exit(92)
	}
	<-interrupts
	// Deliberately finish after the console event. The Go parent must remain
	// alive for this stand-in for the native runtime's telemetry flush.
	select {
	case <-interrupts:
		os.Exit(95) // a signal relay must not cancel the native runtime twice
	case <-time.After(300 * time.Millisecond):
	}
	if os.WriteFile(filepath.Join(path, "native-finished"), []byte("flush completed"), 0600) != nil {
		os.Exit(93)
	}
	os.Exit(130)
}

func TestWindowsExecuteTargetWaitsForNativeConsoleCancellation(t *testing.T) {
	if os.Getenv("OBS_COPILOT_NATIVE_CONSOLE_TEST") != "1" {
		t.Skip("opt in on an interactive Windows test host to generate one isolated console Ctrl+C")
	}
	// Attaching a console changes process-local handler state: this integration
	// test is intentionally not parallel and is run alone on the native host.
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	attach := kernel.NewProc("AttachConsole")
	free := kernel.NewProc("FreeConsole")
	ignore := kernel.NewProc("SetConsoleCtrlHandler")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	output, err := os.Create(filepath.Join(dir, "helper.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	cmd := exec.Command(self, "-test.run=^TestWindowsExecuteTargetInterruptWrapper$")
	cmd.Env = append(os.Environ(), windowsInterruptHelper+"=wrapper", "OBS_COPILOT_WINDOWS_INTERRUPT_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE}
	cmd.Stdout, cmd.Stderr = output, output
	// Do not let a caller's ignored-Ctrl+C attribute leak into the new console.
	_, _, _ = ignore.Call(0, 0)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	var native windows.Handle
	nativeVerified := false
	defer func() {
		if native != 0 {
			var code uint32
			if nativeVerified && windows.GetExitCodeProcess(native, &code) == nil && code == 259 {
				_ = windows.TerminateProcess(native, 94)
			}
			_ = windows.CloseHandle(native)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	pid := 0
	for time.Now().Before(deadline) {
		if body, err := os.ReadFile(filepath.Join(dir, "ready")); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(body)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("native cancellation helper never became ready")
	}
	native, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	image := make([]uint16, 32768)
	imageLength := uint32(len(image))
	if err := windows.QueryFullProcessImageName(native, 0, &image[0], &imageLength); err != nil || !strings.EqualFold(windows.UTF16ToString(image[:imageLength]), self) {
		t.Fatal("native helper image did not match this test executable", err)
	}
	nativeVerified = true
	_, _, _ = free.Call()
	if ok, _, err := attach.Call(uintptr(cmd.Process.Pid)); ok == 0 {
		t.Fatal("attach exact isolated wrapper console:", err)
	}
	defer free.Call()
	if ok, _, err := ignore.Call(0, 1); ok == 0 {
		t.Fatal("ignore Ctrl+C only in test controller:", err)
	}
	defer ignore.Call(0, 0)
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_C_EVENT, 0); err != nil {
		t.Fatal(err)
	}
	// Wait only on retained process handles: no broad taskkill or signal relay.
	wrapperHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(wrapperHandle)
	if result, err := windows.WaitForSingleObject(wrapperHandle, 10000); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatal("wrapper did not exit after native cancellation:", result, err)
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 130 {
		t.Fatalf("wrapper did not preserve native cancellation exit 130: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(dir, "native-finished")); err != nil || string(body) != "flush completed" {
		t.Fatal("wrapper returned before native cancellation flush completed", err)
	}
	if result, err := windows.WaitForSingleObject(native, 0); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatal("wrapper returned while native child was still alive:", result, err)
	}
	t.Log(fmt.Sprintf("single console Ctrl+C waited for native PID %d and preserved exit130", pid))
}

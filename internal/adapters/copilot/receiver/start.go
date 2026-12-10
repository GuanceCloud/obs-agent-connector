package receiver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/config"
)

// EnsureRunning is a bounded, best-effort startup helper for explicit lifecycle
// operations and prompt Hooks. A stop marker is never removed by this helper.
func EnsureRunning(configFile, executable string) error {
	cfg := config.Resolve(config.ResolveOptions{ConfigFile: configFile})
	if !cfg.Enabled || !cfg.Receiver.Enabled {
		return nil
	}
	if len(cfg.Receiver.Token) < 16 {
		return errors.New("Copilot local receiver token is missing")
	}
	endpoint, err := url.Parse(cfg.Receiver.Endpoint)
	if err != nil {
		return errors.New("invalid Copilot receiver endpoint")
	}
	host := endpoint.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("Copilot receiver endpoint must use loopback")
	}
	if endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return errors.New("Copilot receiver endpoint requires HTTP or HTTPS")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	defer transport.CloseIdleConnections()
	if endpoint.Scheme == "https" {
		body, e := os.ReadFile(cfg.Receiver.CAFile)
		if e != nil {
			return e
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(body) {
			return errors.New("invalid Copilot receiver CA")
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client := &http.Client{Transport: transport, Timeout: 200 * time.Millisecond}
	probe := func() bool {
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Receiver.Endpoint+"/health", nil)
		if e != nil {
			return false
		}
		response, e := client.Do(req)
		if e != nil {
			return false
		}
		defer response.Body.Close()
		var health struct {
			Target string `json:"target"`
		}
		return response.StatusCode == 200 && json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&health) == nil && health.Target == "copilot"
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "receiver.stopped")); err == nil {
		return errors.New("Copilot receiver is stopped")
	}
	if probe() {
		return nil
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return err
	}
	startLock, lockErr := acquireNamedLock(cfg.StateDir, "receiver.start.lock")
	if lockErr == nil {
		defer startLock.Close()
		if !probe() {
			if executable == "" {
				executable, err = os.Executable()
				if err != nil {
					return err
				}
			}
			null, e := os.OpenFile(os.DevNull, os.O_RDWR, 0)
			if e != nil {
				return e
			}
			defer null.Close()
			cmd := exec.Command(executable, "serve", "copilot", "--config", configFile)
			cmd.Stdin = null
			cmd.Stdout = null
			cmd.Stderr = null
			detachProcess(cmd)
			if err := cmd.Start(); err != nil {
				return err
			}
			go func() { _ = cmd.Wait() }()
		}
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if probe() {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("Copilot receiver did not become ready within startup budget")
		case <-ticker.C:
		}
	}
}

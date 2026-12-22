package app

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"

	copilottarget "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/target"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

type receiverInstallHintError struct {
	cause error
	text  string
}

func (e *receiverInstallHintError) Error() string { return e.text }
func (e *receiverInstallHintError) Unwrap() error { return e.cause }

// Keep recovery commands in the application layer and socket diagnosis in the
// shared receiver. Never include upload options or credentials in these hints.
func receiverInstallPortHint(cause error, target, goos string, update bool) (error, bool) {
	var bind *receiver.ListenAddressError
	if !errors.As(cause, &bind) {
		return nil, false
	}
	host, portText, err := net.SplitHostPort(bind.Address)
	if err != nil {
		return nil, false
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, false
	}
	var inspect string
	switch goos {
	case "darwin":
		inspect = fmt.Sprintf("lsof -nP -iTCP:%d -sTCP:LISTEN", port)
	case "linux":
		inspect = fmt.Sprintf("ss -ltnp 'sport = :%d'", port)
	case "windows":
		inspect = fmt.Sprintf("Get-NetTCPConnection -LocalPort %d -State Listen | Select-Object LocalAddress, LocalPort, OwningProcess", port)
	default:
		return nil, false
	}
	action, actionLabel := "install", "installation"
	if update {
		action, actionLabel = "update", "update"
	}
	quote := shellQuote
	if goos == "windows" {
		quote = func(value string) string {
			if shellQuote(value) == value {
				return value
			}
			return powershellSingleQuote(value)
		}
	}
	configure := "obs-agent-connector receiver configure"
	if bind.ConfigPath != "" {
		// A first failed start may not yet have a service ownership receipt.
		// Retain an explicit nondefault receiver path in the recovery command.
		defaultPath, defaultErr := receiver.DefaultConfigPath()
		if defaultErr == nil {
			defaultPath, defaultErr = filepath.Abs(defaultPath)
		}
		if defaultErr != nil || filepath.Clean(bind.ConfigPath) != filepath.Clean(defaultPath) {
			configure += " --config " + quote(bind.ConfigPath)
		}
	}
	alternativePort := "24318"
	if port == 24318 {
		alternativePort = "24319"
	}
	configure += " --listen " + quote(net.JoinHostPort(host, alternativePort)) + " --enabled=false"
	check := "Check which process is using the port:"
	recovery := "Stop the conflicting service if appropriate and retry " + actionLabel + ",\nor configure an available port, then " + action + " again:"
	if !bind.InUse() {
		check = "Check the listener and address/port permissions:"
		recovery = "Resolve the address/port error or configure an available port,\nthen " + action + " again:"
	}
	if goos == "windows" {
		check = strings.TrimSuffix(check, ":") + " (PowerShell):"
	}
	message := strings.TrimPrefix(cause.Error(), "start shared Copilot ingress: ")
	message = strings.TrimSuffix(message, ".")
	text := fmt.Sprintf("%s.\n%s %s failed.\n\n%s\n  %s\n\n%s\n  %s\n  obs-agent-connector %s %s\n\n%s is an example. Choose an available port on your machine.",
		message, strings.TrimPrefix(copilottarget.DisplayName(target), "GitHub "), actionLabel,
		check, inspect, recovery, configure, action, target, alternativePort)
	if !update {
		text += "\nReuse your original upload options if they were provided on the command line."
	}
	return &receiverInstallHintError{cause: cause, text: text}, true
}

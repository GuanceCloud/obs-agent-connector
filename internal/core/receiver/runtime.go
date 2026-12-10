package receiver

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

// Run serves only explicitly enabled configurations. No Agent config, shell
// profile, system trust store, or persistent telemetry queue is changed.
func Run(configPath string) error {
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return errors.New("shared receiver is disabled")
	}
	if err = os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return err
	}
	lock, err := lockRuntime(filepath.Join(filepath.Dir(configPath), "runtime.lock"))
	if err != nil {
		return errors.New("shared receiver is already running or its runtime lock is unavailable")
	}
	defer lock.Close()
	server, err := New(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return server.Serve(ctx)
}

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
func Run(configPath string, registries ...Factories) error {
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return err
	}
	if !cfg.Active() {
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
	processors := map[string]Processor{}
	for name, consumer := range cfg.Consumers {
		if consumer.Enabled && (len(registries) == 0 || registries[0][name] == nil) {
			return errors.New("receiver consumer processor is not registered: " + name)
		}
	}
	for name, consumer := range cfg.Consumers {
		if !consumer.Enabled {
			continue
		}
		if len(registries) == 0 || registries[0][name] == nil {
			return errors.New("receiver consumer processor is not registered: " + name)
		}
		p, e := registries[0][name](consumer.ConfigFile)
		if e != nil {
			closeProcessorSet(processors)
			return e
		}
		processors[name] = p
	}
	server, err := New(cfg, processors)
	if err != nil {
		closeProcessorSet(processors)
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return server.Serve(ctx)
}

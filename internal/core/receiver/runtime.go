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
	available := cfg.Enabled && (cfg.Endpoint != "" || cfg.TracesEndpoint != "" || cfg.MetricsEndpoint != "" || cfg.LogsEndpoint != "")
	for name, consumer := range cfg.Consumers {
		if !consumer.Enabled {
			continue
		}
		var factory func(string) (Processor, error)
		if len(registries) > 0 {
			factory = registries[0][name]
		}
		p, e := createProcessor(factory, consumer.ConfigFile)
		if e != nil || p == nil {
			processors[name] = unavailableProcessor{}
			continue
		}
		available = true
		processors[name] = p
	}
	if !available {
		closeProcessorSet(processors)
		return errors.New("no available receiver route; check integration configurations and registered processors")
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

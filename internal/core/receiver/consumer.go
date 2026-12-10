package receiver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Consumer is an installed producer's demand for the shared process. Upload
// credentials and product-specific settings remain in ConfigFile.
type Consumer struct {
	Enabled    bool   `json:"enabled"`
	ConfigFile string `json:"config_file"`
}

// Processor converts one product's native OTLP into its configured output.
// Implementations must bound memory and latency and must honor ctx on Close.
type Processor interface {
	Process(ctx context.Context, signal, contentType string, body []byte) error
	Close(ctx context.Context) error
}

type Factories map[string]func(configFile string) (Processor, error)

func (c Config) Active() bool {
	if c.Enabled {
		return true
	}
	for _, consumer := range c.Consumers {
		if consumer.Enabled {
			return true
		}
	}
	return false
}

func validConsumerName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, ch := range name {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
			return false
		}
	}
	return true
}

// SetConsumer preserves manual demand and all other consumers. The caller owns
// lifecycle reconciliation after its product installation has succeeded.
func SetConsumer(path, name, configFile string, enabled bool) error {
	if !validConsumerName(name) {
		return errors.New("invalid receiver consumer name")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock, err := lockRuntime(path + ".write.lock")
	if err != nil {
		return errors.New("receiver configuration is being updated; retry the operation")
	}
	defer lock.Close()
	cfg, err := LoadConfig(path)
	if err != nil {
		return err
	}
	if cfg.Consumers == nil {
		cfg.Consumers = map[string]Consumer{}
	}
	if configFile == "" {
		delete(cfg.Consumers, name)
	} else {
		absolute, err := filepath.Abs(configFile)
		if err != nil {
			return err
		}
		cfg.Consumers[name] = Consumer{Enabled: enabled, ConfigFile: absolute}
	}
	return SaveConfig(path, cfg)
}

func closeProcessorSet(processors map[string]Processor) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, p := range processors {
		_ = p.Close(ctx)
	}
}

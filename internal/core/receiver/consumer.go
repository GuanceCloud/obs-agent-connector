package receiver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Consumer is an installed producer's demand for the shared process. Upload
// credentials and product-specific settings remain in ConfigFile.
type Consumer struct {
	Enabled    bool   `json:"enabled"`
	ConfigFile string `json:"config_file"`
	Revision   string `json:"config_revision,omitempty"`
}

func consumerRevision(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "unavailable"
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, (1<<20)+1))
	if err != nil || n > 1<<20 {
		return "unavailable"
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Processor converts one product's native OTLP into its configured output.
// Implementations must bound memory and latency and must honor ctx on Close.
type Processor interface {
	Process(ctx context.Context, signal, contentType string, body []byte) error
	Close(ctx context.Context) error
}

type Factories map[string]func(configFile string) (Processor, error)

type unavailableProcessor struct{}

func (unavailableProcessor) Available() bool { return false }
func (unavailableProcessor) Process(context.Context, string, string, []byte) error {
	return errors.New("integration processor is unavailable")
}
func (unavailableProcessor) Close(context.Context) error { return nil }

func createProcessor(factory func(string) (Processor, error), path string) (p Processor, err error) {
	defer func() {
		if recover() != nil {
			p = nil
			err = errors.New("integration processor initialization failed")
		}
	}()
	if factory == nil {
		return nil, errors.New("integration processor is not registered")
	}
	return factory(path)
}

func callProcessor(ctx context.Context, p Processor, signal, media string, body []byte) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("integration processor failed")
		}
	}()
	return p.Process(ctx, signal, media, body)
}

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
	if configFile == "" {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
	}
	// A connector-wide uninstall may remove the common configuration before
	// individual integrations unregister. Deletion must never recreate it.
	skipMissing := errors.New("receiver configuration was already removed")
	err := UpdateConfig(path, func(cfg *Config) error {
		if configFile == "" {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				return skipMissing
			} else if err != nil {
				return err
			}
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
		return nil
	})
	if errors.Is(err, skipMissing) {
		return nil
	}
	return err
}

func closeProcessorSet(processors map[string]Processor) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, p := range processors {
		closeProcessor(ctx, p)
	}
}

func closeProcessor(ctx context.Context, p Processor) {
	defer func() { _ = recover() }()
	_ = p.Close(ctx)
}

// UpdateConfig serializes configuration edits without replacing other consumers.
func UpdateConfig(path string, update func(*Config) error) error {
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
	if err = update(&cfg); err != nil {
		return err
	}
	return SaveConfig(path, cfg)
}

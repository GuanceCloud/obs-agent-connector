// Package receiver provides the connector's shared OTLP/HTTP ingress.
// Product-specific semantic conversion belongs in internal/adapters.
package receiver

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

const DefaultListen = "127.0.0.1:14318"

// Config is independent of Agent plugin configuration. Endpoint is a standard
// OTLP/HTTP base URL, not a GTrace semantic-conversion endpoint.
type Config struct {
	Enabled         bool                `json:"enabled"`
	Consumers       map[string]Consumer `json:"consumers,omitempty"`
	Listen          string              `json:"listen"`
	AllowRemote     bool                `json:"allow_remote,omitempty"`
	AuthToken       string              `json:"auth_token,omitempty"`
	TLSCertFile     string              `json:"tls_cert_file,omitempty"`
	TLSKeyFile      string              `json:"tls_key_file,omitempty"`
	Endpoint        string              `json:"endpoint,omitempty"`
	TracesEndpoint  string              `json:"traces_endpoint,omitempty"`
	MetricsEndpoint string              `json:"metrics_endpoint,omitempty"`
	LogsEndpoint    string              `json:"logs_endpoint,omitempty"`
	Headers         map[string]string   `json:"headers,omitempty"`
	CAFile          string              `json:"ca_file,omitempty"`
	MaxRequestBytes int64               `json:"max_request_bytes,omitempty"`
	MaxQueueBytes   int64               `json:"max_queue_bytes,omitempty"`
	QueueCapacity   int                 `json:"queue_capacity,omitempty"`
	Workers         int                 `json:"workers,omitempty"`
	MaxConnections  int                 `json:"max_connections,omitempty"`
	TimeoutMS       int                 `json:"timeout_ms,omitempty"`
	MaxAttempts     int                 `json:"max_attempts,omitempty"`
}

func DefaultConfig() Config {
	return Config{Listen: DefaultListen, MaxRequestBytes: 4 << 20, MaxQueueBytes: 32 << 20,
		QueueCapacity: 64, Workers: 2, MaxConnections: 32, TimeoutMS: 5000, MaxAttempts: 3}
}

func (c Config) WithDefaults() Config {
	d := DefaultConfig()
	if c.Listen == "" {
		c.Listen = d.Listen
	}
	if c.MaxRequestBytes == 0 {
		c.MaxRequestBytes = d.MaxRequestBytes
	}
	if c.MaxQueueBytes == 0 {
		c.MaxQueueBytes = d.MaxQueueBytes
	}
	if c.QueueCapacity == 0 {
		c.QueueCapacity = d.QueueCapacity
	}
	if c.Workers == 0 {
		c.Workers = d.Workers
	}
	if c.MaxConnections == 0 {
		c.MaxConnections = d.MaxConnections
	}
	if c.TimeoutMS == 0 {
		c.TimeoutMS = d.TimeoutMS
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = d.MaxAttempts
	}
	return c
}

func (c Config) Remote() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return true
	}
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func (c Config) SignalEndpoint(signal string) string {
	var explicit string
	switch signal {
	case "traces":
		explicit = c.TracesEndpoint
	case "metrics":
		explicit = c.MetricsEndpoint
	case "logs":
		explicit = c.LogsEndpoint
	}
	if explicit != "" {
		return explicit
	}
	if c.Endpoint == "" {
		return ""
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil {
		return ""
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/" + signal
	return u.String()
}

func (c Config) Validate() error {
	c = c.WithDefaults()
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("receiver listen must use HOST:PORT: %w", err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("receiver port must be between 1 and 65535")
	}
	if host != "" && host != "localhost" && net.ParseIP(host) == nil {
		return errors.New("receiver listen host must be an IP address or localhost")
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		return errors.New("receiver TLS requires both tls_cert_file and tls_key_file")
	}
	if c.Remote() && (!c.AllowRemote || len(c.AuthToken) < 32 || c.TLSCertFile == "") {
		return errors.New("remote receiver requires allow_remote=true, TLS, and an auth_token of at least 32 characters")
	}
	if c.AuthToken != "" && (len(c.AuthToken) < 32 || strings.ContainsAny(c.AuthToken, "\r\n")) {
		return errors.New("receiver auth_token must contain at least 32 characters and no line breaks")
	}
	activeConsumers := 0
	if len(c.Consumers) > 16 {
		return errors.New("receiver supports at most 16 consumer registrations")
	}
	for name, consumer := range c.Consumers {
		if !validConsumerName(name) || consumer.ConfigFile == "" || !filepath.IsAbs(consumer.ConfigFile) {
			return errors.New("receiver consumer requires a valid name and absolute config_file")
		}
		if consumer.Enabled {
			activeConsumers++
		}
	}
	if c.Active() && activeConsumers == 0 && c.Endpoint == "" && c.TracesEndpoint == "" && c.MetricsEndpoint == "" && c.LogsEndpoint == "" {
		return errors.New("enabled receiver requires at least one OTLP destination")
	}
	for _, value := range []string{c.Endpoint, c.TracesEndpoint, c.MetricsEndpoint, c.LogsEndpoint} {
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
			return errors.New("receiver destination requires an HTTP(S) URL without userinfo or fragment")
		}
	}
	for _, signal := range []string{"traces", "metrics", "logs"} {
		value := c.SignalEndpoint(signal)
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("invalid receiver %s destination: expected HTTP(S) URL without userinfo or fragment", signal)
		}
		// A local forwarding loop is a configuration error, not useful retry work.
		if u.Host == c.Listen || (u.Port() == port && (u.Hostname() == "localhost" || (net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback()))) {
			return errors.New("receiver destination must not point to its own listener")
		}
	}
	for key, value := range c.Headers {
		if key == "" || strings.ContainsAny(key, "\r\n :\t") || strings.ContainsAny(value, "\r\n") {
			return errors.New("invalid receiver forwarding header")
		}
		if strings.EqualFold(key, "Content-Type") || strings.EqualFold(key, "Content-Encoding") || strings.EqualFold(key, "Host") || strings.EqualFold(key, "Content-Length") {
			return errors.New("receiver forwarding headers cannot override transport headers")
		}
	}
	if c.MaxRequestBytes < 1 || c.MaxRequestBytes > 64<<20 || c.MaxQueueBytes < c.MaxRequestBytes || c.MaxQueueBytes > 512<<20 || c.QueueCapacity < 1 || c.QueueCapacity > 4096 || c.Workers < 1 || c.Workers > 32 || c.MaxConnections < 1 || c.MaxConnections > 1024 || c.TimeoutMS < 100 || c.TimeoutMS > 60000 || c.MaxAttempts < 1 || c.MaxAttempts > 5 {
		return errors.New("receiver resource limits are outside supported bounds")
	}
	return nil
}

// ValidateFiles checks static TLS material before replacing a healthy service.
// Disabled configurations can still be stopped after their certificates vanish.
func (c Config) ValidateFiles() error {
	if !c.Active() {
		return nil
	}
	if c.TLSCertFile != "" {
		if _, err := tls.LoadX509KeyPair(c.TLSCertFile, c.TLSKeyFile); err != nil {
			return errors.New("cannot load receiver TLS certificate and private key")
		}
	}
	if c.CAFile != "" {
		body, err := os.ReadFile(c.CAFile)
		if err != nil {
			return errors.New("cannot read receiver destination CA file")
		}
		if !x509.NewCertPool().AppendCertsFromPEM(body) {
			return errors.New("invalid receiver destination CA file")
		}
	}
	return nil
}

// DefaultConfigPath follows a custom connector config directory when supplied.
func DefaultConfigPath() (string, error) {
	if p := os.Getenv("OBS_AGENT_CONNECTOR_CONFIG"); p != "" {
		return filepath.Join(filepath.Dir(p), "receiver", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".obs-agent-connector", "receiver", "config.json"), nil
}

func LoadConfig(path string) (Config, error) {
	c := DefaultConfig()
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(body, &c); err != nil {
		return c, errors.New("invalid receiver config JSON")
	}
	c = c.WithDefaults()
	for name, consumer := range c.Consumers {
		consumer.Revision = consumerRevision(consumer.ConfigFile)
		c.Consumers[name] = consumer
	}
	for _, file := range []*string{&c.TLSCertFile, &c.TLSKeyFile, &c.CAFile} {
		if *file != "" && !filepath.IsAbs(*file) {
			*file = filepath.Join(filepath.Dir(path), *file)
		}
	}
	return c, c.Validate()
}

func SaveConfig(path string, c Config) error {
	c = c.WithDefaults()
	if err := c.Validate(); err != nil {
		return err
	}
	// Keep unknown fields through explicit edits as well as binary-only upgrades.
	current := map[string]json.RawMessage{}
	if old, readErr := os.ReadFile(path); readErr == nil {
		if json.Unmarshal(old, &current) != nil {
			return errors.New("invalid receiver config JSON")
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	if current == nil {
		current = map[string]json.RawMessage{}
	}
	configType := reflect.TypeOf(c)
	for i := 0; i < configType.NumField(); i++ {
		delete(current, strings.Split(configType.Field(i).Tag.Get("json"), ",")[0])
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return err
	}
	known := map[string]json.RawMessage{}
	if err = json.Unmarshal(encoded, &known); err != nil {
		return err
	}
	for key, value := range known {
		current[key] = value
	}
	body, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(append(body, '\n'))
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return replaceFile(f.Name(), path)
}

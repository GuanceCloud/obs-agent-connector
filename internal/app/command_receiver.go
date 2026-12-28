package app

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
)

var reconcileReceiver = reconcileSharedReceiver
var runReceiverProcess = runSharedReceiver
var stopReceiver = func(s receiver.Service) error { return s.Stop() }
var removeReceiverService = func(s receiver.Service, keep bool) error { return s.Remove(keep) }
var removeReceiver = func(s receiver.Service, keep bool) error {
	path, err := s.ResolvedConfigPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		if err = receiver.UpdateConfig(path, func(cfg *receiver.Config) error {
			cfg.Enabled = false
			for name, consumer := range cfg.Consumers {
				consumer.Enabled = false
				cfg.Consumers[name] = consumer
			}
			return nil
		}); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return s.Remove(keep)
}

func receiverCommand(args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Print(`Shared OTLP/HTTP receiver

Usage:
  obs-agent-connector receiver configure --endpoint <otlp-base-url> [options]
  obs-agent-connector receiver status [--config <path>]
  obs-agent-connector receiver enable|disable [--config <path>]
  obs-agent-connector receiver remove [--purge-config] [--config <path>]
  obs-agent-connector receiver run [--config <path>] [--connector-config <path>]

The default listener is 127.0.0.1:14318. Configuration enables and starts
a user service automatically. A disabled or unconfigured receiver runs no service.
Remote listeners require --allow-remote, TLS, and an authentication token.
See docs/receiver.md for destination, authentication, and resource settings.
`)
		return nil
	}
	command := args[0]
	switch command {
	case "configure", "status", "enable", "disable", "remove", "run", "reconcile", "prepare-upgrade":
	default:
		return fmt.Errorf("unknown receiver command %q", command)
	}
	fs := flag.NewFlagSet("receiver "+command, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	path := fs.String("config", "", "Shared receiver config path")
	connectorConfig := ""
	if command == "run" {
		fs.StringVar(&connectorConfig, "connector-config", "", "Connector configuration containing built-in Agent privacy settings")
	}
	var listen, endpoint, traces, metrics, logs, tokenFile, cert, key, ca *string
	var enabled, allowRemote *bool
	var headers repeatedValue
	var purge *bool
	if command == "configure" {
		listen = fs.String("listen", receiver.DefaultListen, "Listener HOST:PORT")
		endpoint = fs.String("endpoint", "", "Standard OTLP/HTTP destination base URL")
		traces = fs.String("traces-endpoint", "", "Full destination URL for traces")
		metrics = fs.String("metrics-endpoint", "", "Full destination URL for metrics")
		logs = fs.String("logs-endpoint", "", "Full destination URL for logs")
		tokenFile = fs.String("auth-token-file", "", "Read the ingress bearer token from this file; otherwise generate one")
		cert = fs.String("tls-cert-file", "", "Listener TLS certificate PEM file")
		key = fs.String("tls-key-file", "", "Listener TLS private key PEM file")
		ca = fs.String("ca-file", "", "CA PEM file for verifying the destination")
		enabled = fs.Bool("enabled", true, "Enable and automatically start the shared receiver")
		allowRemote = fs.Bool("allow-remote", false, "Explicitly allow a non-loopback listener")
		fs.Var(&headers, "header", "Destination HTTP header KEY=VALUE; repeatable")
	}
	if command == "remove" {
		purge = fs.Bool("purge-config", false, "Delete the managed receiver config")
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected receiver arguments: %s", strings.Join(fs.Args(), " "))
	}
	// Lifecycle calls without an explicit path follow the installed service's
	// ownership record, including custom config locations across CLI upgrades.
	if *path == "" && (command == "reconcile" || command == "prepare-upgrade") {
		svc := receiver.Service{}
		if command == "reconcile" {
			return reconcileReceiver(svc)
		}
		return stopReceiver(svc)
	}
	if *path == "" {
		var err error
		*path, err = (receiver.Service{}).ResolvedConfigPath()
		if err != nil {
			return err
		}
	}
	absolute, err := filepath.Abs(*path)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		absolute = resolved
	}
	svc := receiver.Service{ConfigPath: absolute}
	if command == "run" {
		return runReceiverWithConnectorConfig(absolute, connectorConfig)
	}
	if command == "reconcile" {
		return reconcileReceiver(svc)
	}
	if command == "prepare-upgrade" {
		return stopReceiver(svc)
	}
	if command == "remove" {
		// Retained configuration is disabled so a later install cannot silently
		// re-enable a receiver the user deliberately removed. Recheck consumer
		// demand inside the shared write lock rather than saving a stale snapshot.
		if _, err := os.Stat(absolute); err == nil {
			if err = receiver.UpdateConfig(absolute, func(cfg *receiver.Config) error {
				for _, consumer := range cfg.Consumers {
					if consumer.Enabled {
						return errors.New("shared receiver is required by enabled integrations; disable or remove those integrations first")
					}
				}
				cfg.Enabled = false
				return nil
			}); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		// Service.Remove holds the same write lock and checks demand again, so
		// an integration registered after the edit is never silently disabled.
		if err = removeReceiverService(svc, !*purge); err != nil {
			return err
		}
		printSingleDetail("Receiver", "removed")
		return nil
	}
	if command == "status" {
		status, err := svc.Status()
		if err != nil {
			return err
		}
		cfg, err := receiver.LoadConfig(absolute)
		if err != nil {
			return err
		}
		printDetails([][2]string{{"Config", absolute}, {"Enabled", fmt.Sprint(cfg.Active())}, {"Manual demand", fmt.Sprint(cfg.Enabled)}, {"Listen", cfg.Listen}, {"Installed", fmt.Sprint(status.Installed)}, {"Running", fmt.Sprint(status.Running)}, {"Manager", status.Manager}})
		return nil
	}
	cfg, err := receiver.LoadConfig(absolute)
	if err != nil {
		return err
	}
	if command == "configure" {
		visited := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
		set := func(name string, from *string, to *string) {
			if visited[name] {
				*to = strings.TrimSpace(*from)
			}
		}
		set("listen", listen, &cfg.Listen)
		set("endpoint", endpoint, &cfg.Endpoint)
		set("traces-endpoint", traces, &cfg.TracesEndpoint)
		set("metrics-endpoint", metrics, &cfg.MetricsEndpoint)
		set("logs-endpoint", logs, &cfg.LogsEndpoint)
		set("tls-cert-file", cert, &cfg.TLSCertFile)
		set("tls-key-file", key, &cfg.TLSKeyFile)
		set("ca-file", ca, &cfg.CAFile)
		if visited["allow-remote"] {
			cfg.AllowRemote = *allowRemote
		}
		cfg.Enabled = *enabled
		if visited["auth-token-file"] {
			body, err := os.ReadFile(*tokenFile)
			if err != nil {
				return fmt.Errorf("read receiver authentication token: %w", err)
			}
			cfg.AuthToken = strings.TrimSpace(string(body))
		}
		if cfg.AuthToken == "" {
			var secret [32]byte
			if _, err := rand.Read(secret[:]); err != nil {
				return err
			}
			cfg.AuthToken = hex.EncodeToString(secret[:])
		}
		if cfg.Headers == nil {
			cfg.Headers = map[string]string{}
		}
		for _, header := range headers {
			key, value, ok := strings.Cut(header, "=")
			if !ok {
				return errors.New("receiver header must use KEY=VALUE format")
			}
			cfg.Headers[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
		for _, file := range []*string{&cfg.TLSCertFile, &cfg.TLSKeyFile, &cfg.CAFile} {
			if *file != "" {
				*file, err = filepath.Abs(*file)
				if err != nil {
					return err
				}
			}
		}
	} else {
		cfg.Enabled = command == "enable"
	}
	if err = cfg.ValidateFiles(); err != nil {
		return err
	}
	if err = receiver.UpdateConfig(absolute, func(latest *receiver.Config) error {
		latest.Enabled = cfg.Enabled
		if command == "configure" {
			visited := map[string]bool{}
			fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
			fields := map[string]string{"listen": "Listen", "endpoint": "Endpoint", "traces-endpoint": "TracesEndpoint", "metrics-endpoint": "MetricsEndpoint", "logs-endpoint": "LogsEndpoint", "allow-remote": "AllowRemote", "tls-cert-file": "TLSCertFile", "tls-key-file": "TLSKeyFile", "ca-file": "CAFile"}
			for flag, field := range fields {
				if visited[flag] {
					reflect.ValueOf(latest).Elem().FieldByName(field).Set(reflect.ValueOf(cfg).FieldByName(field))
				}
			}
			if latest.AuthToken == "" || visited["auth-token-file"] {
				latest.AuthToken = cfg.AuthToken
			}
			if latest.Headers == nil {
				latest.Headers = map[string]string{}
			}
			for _, header := range headers {
				key, value, _ := strings.Cut(header, "=")
				key = strings.TrimSpace(key)
				for existing := range latest.Headers {
					if strings.EqualFold(existing, key) {
						delete(latest.Headers, existing)
					}
				}
				latest.Headers[key] = strings.TrimSpace(value)
			}
		}
		if err := latest.ValidateFiles(); err != nil {
			return err
		}
		cfg = *latest
		return nil
	}); err != nil {
		return err
	}
	if err = reconcileReceiver(svc); err != nil {
		return fmt.Errorf("receiver configuration saved, but service reconciliation failed: %w", err)
	}
	rows := [][2]string{{"Config", absolute}, {"Enabled", fmt.Sprint(cfg.Enabled)}, {"Listen", cfg.Listen}, {"Authentication", "Bearer token stored in the private receiver config"}}
	for _, signal := range []string{"traces", "metrics", "logs"} {
		if endpoint := cfg.SignalEndpoint(signal); endpoint != "" {
			rows = append(rows, [2]string{signal, safeReceiverURL(endpoint)})
		}
	}
	printDetails(rows)
	if !cfg.Enabled && cfg.Active() {
		printSingleDetail("Note", "The shared service remains required by an enabled integration.")
	}
	return nil
}

// The service pins only its own policy source. Hooks and applications outside
// this receiver process keep their existing connector configuration selection.
func runReceiverWithConnectorConfig(path, connectorConfig string) error {
	if connectorConfig == "" {
		return runReceiverProcess(path)
	}
	absolute, err := filepath.Abs(connectorConfig)
	if err != nil {
		return err
	}
	previous, present := os.LookupEnv("OBS_AGENT_CONNECTOR_CONFIG")
	if err := os.Setenv("OBS_AGENT_CONNECTOR_CONFIG", absolute); err != nil {
		return err
	}
	defer func() {
		if present {
			_ = os.Setenv("OBS_AGENT_CONNECTOR_CONFIG", previous)
		} else {
			_ = os.Unsetenv("OBS_AGENT_CONNECTOR_CONFIG")
		}
	}()
	return runReceiverProcess(path)
}

func safeReceiverURL(value string) string {
	u, err := url.Parse(value)
	if err != nil {
		return "configured"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

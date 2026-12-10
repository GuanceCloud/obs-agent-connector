package app

import (
	"os"

	copilotreceiver "github.com/GuanceCloud/obs-agent-connector/internal/adapters/copilot/receiver"
	"github.com/GuanceCloud/obs-agent-connector/internal/core/receiver"
	telemetryinstall "github.com/GuanceCloud/obs-agent-connector/internal/install"
)

func runSharedReceiver(path string) error {
	return receiver.Run(path, receiver.Factories{
		"copilot": func(configFile string) (receiver.Processor, error) {
			return copilotreceiver.NewProcessor(configFile)
		},
	})
}

// Reconfiguration refreshes only connector-owned producer settings before
// restarting the single shared service. Unmanaged remote clients remain manual.
func reconcileSharedReceiver(service receiver.Service) error {
	path, err := service.ResolvedConfigPath()
	if err != nil {
		return err
	}
	cfg, err := receiver.LoadConfig(path)
	if err != nil {
		return err
	}
	if consumer, ok := cfg.Consumers["copilot"]; ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		if err = telemetryinstall.SyncCopilotSharedReceiver(home, consumer.ConfigFile, path); err != nil {
			return err
		}
	}
	return service.Reconcile()
}

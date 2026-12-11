package install

import "reflect"

// A configFile identifies a reference to shared ingress, including malformed
// references that must never fall back to starting the retired private receiver.
func isCopilotReceiverReference(value map[string]any) bool {
	_, exists := value["configFile"]
	return exists
}

// Canonical receiver metadata takes precedence over the former sharedReceiver
// name. A legacy receiver without configFile is not a shared-ingress reference.
func copilotReceiverReference(config map[string]any) map[string]any {
	metadata := objectValue(config["receiver"])
	if !isCopilotReceiverReference(metadata) {
		metadata = objectValue(config["sharedReceiver"])
	}
	return copyJSONObject(metadata)
}

// Only reference metadata is retained. Private listener settings and its token
// belong to the retired Copilot-specific receiver, not the shared service.
func setCopilotReceiverReference(config, metadata map[string]any) bool {
	metadata = copyJSONObject(metadata)
	for _, key := range []string{"enabled", "listen", "token", "certFile", "keyFile"} {
		delete(metadata, key)
	}
	_, aliasExists := config["sharedReceiver"]
	changed := aliasExists || !reflect.DeepEqual(config["receiver"], metadata)
	if changed {
		config["receiver"] = metadata
		delete(config, "sharedReceiver")
	}
	return changed
}

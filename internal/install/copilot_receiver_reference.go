package install

import "reflect"

func copilotReceiverReference(config map[string]any) map[string]any {
	return copyJSONObject(objectValue(config["receiver"]))
}

func setCopilotReceiverReference(config, metadata map[string]any) bool {
	metadata = copyJSONObject(metadata)
	if reflect.DeepEqual(config["receiver"], metadata) {
		return false
	}
	config["receiver"] = metadata
	return true
}

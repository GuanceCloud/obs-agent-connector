package hook

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/config"
	"github.com/GuanceCloud/obs-agent-connector/internal/adapters/omp/parse"
)

const maxSnapshotBytes = 9 * 1024 * 1024

// prepareSnapshot is the bridge's only queue writer. The raw event payload
// reaches this process over stdin and is filtered before any file is created.
func prepareSnapshot(input io.Reader, path string, cfg config.Config) error {
	if !cfg.Enabled {
		return errors.New("telemetry is disabled")
	}
	absolute, err := validateSnapshotPath(path, cfg)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(input, maxSnapshotBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxSnapshotBytes {
		return errors.New("terminal snapshot exceeds size limit")
	}
	snapshot, err := parse.DecodeSnapshot(body)
	if err != nil {
		return err
	}
	if snapshot.Schema != 1 || snapshot.TurnID == "" || filepath.Base(absolute) != snapshot.TurnID+".json" {
		return errors.New("invalid terminal snapshot")
	}
	_, err = writeSnapshot(absolute, snapshot.Prepare(cfg))
	return err
}

func writeSnapshot(path string, snapshot parse.Snapshot) ([]byte, error) {
	body, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	if len(body) > maxSnapshotBytes {
		return nil, errors.New("filtered terminal snapshot exceeds size limit")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, ".snapshot-*.tmp")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(body); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return nil, err
	}
	return body, nil
}

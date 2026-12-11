package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/adamroach/go-dsc/panel"
	"go.uber.org/zap"
)

// stateVersion is the state file's format version.
const stateVersion = 1

// stateSaveDelay batches the changes of a burst (a door opening and
// closing, an arming sequence) into one write.
const stateSaveDelay = 2 * time.Second

// stateFile is the JSON in panel.state_file.
type stateFile struct {
	Version int       `json:"version"`
	Saved   time.Time `json:"saved"`
	panel.History
}

// loadState reads the state file. A missing file is an empty history.
func loadState(path string) (panel.History, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return panel.History{}, nil
	}
	if err != nil {
		return panel.History{}, err
	}
	var s stateFile
	if err := json.Unmarshal(b, &s); err != nil {
		return panel.History{}, fmt.Errorf("%s: %w", path, err)
	}
	if s.Version != stateVersion {
		return panel.History{}, fmt.Errorf("%s: unknown version %d", path, s.Version)
	}
	return s.History, nil
}

// writeState replaces the state file atomically, so a crash mid-write
// leaves the old file rather than a truncated one.
func writeState(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly after the rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// saveState writes the panel's history to path whenever dirty signals,
// at most once per stateSaveDelay, and once more when ctx ends.
func (d *Daemon) saveState(ctx context.Context, path string, dirty <-chan struct{}) error {
	var last []byte
	save := func() {
		h := d.panel.History()
		body, err := json.Marshal(h)
		if err != nil || bytes.Equal(body, last) {
			return
		}
		b, err := json.MarshalIndent(stateFile{Version: stateVersion, Saved: time.Now(), History: h}, "", "  ")
		if err == nil {
			err = writeState(path, append(b, '\n'))
		}
		if err != nil {
			d.log.Warn("can't save state", zap.String("file", path), zap.Error(err))
			return
		}
		last = body
	}
	save() // creates the file, and finds problems (permissions) at startup
	for {
		select {
		case <-ctx.Done():
			save()
			return nil
		case <-dirty:
		}
		select {
		case <-ctx.Done():
			save()
			return nil
		case <-time.After(stateSaveDelay):
		}
		save()
	}
}

// historyChanged reports whether changes touch what History keeps.
func historyChanged(changes []panel.Change) bool {
	for _, c := range changes {
		switch c := c.(type) {
		case panel.ZoneChange:
			if !c.Old.Changed.Equal(c.New.Changed) {
				return true
			}
		case panel.PartitionChange:
			if !c.Old.Changed.Equal(c.New.Changed) || c.Old.LastUser != c.New.LastUser || c.Old.Armed != c.New.Armed {
				return true
			}
		}
	}
	return false
}

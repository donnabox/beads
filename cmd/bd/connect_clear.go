package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
)

// clearSnapshot pins the directory and both regular files. An atomic
// replacement changes the metadata inode but must never change the others.
// This detects observed drift, not a lock against concurrent editors.
type clearSnapshot struct {
	dir, meta, side  os.FileInfo
	metadata, target []byte
}

func clearFile(path string) (os.FileInfo, []byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("expected regular file %s", path)
	}
	b, err := os.ReadFile(path) // #nosec G304 -- fixed workspace metadata or target path checked above
	return info, b, err
}

func clearWorkspace(dir string) (clearSnapshot, error) {
	var s clearSnapshot
	var err error
	s.dir, err = os.Lstat(dir)
	if err != nil {
		return s, err
	}
	if !s.dir.IsDir() {
		return s, errors.New("expected a workspace directory")
	}
	s.meta, s.metadata, err = clearFile(configfile.ConfigPath(dir))
	return s, err
}

func readClearSnapshot(dir string) (clearSnapshot, error) {
	s, err := clearWorkspace(dir)
	if err != nil {
		return s, err
	}
	s.side, s.target, err = clearFile(httpclient.TargetPath(dir))
	return s, err
}

func (s clearSnapshot) check(dir string) error {
	cur, err := readClearSnapshot(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(s.dir, cur.dir) || !os.SameFile(s.side, cur.side) || !os.SameFile(s.meta, cur.meta) ||
		!bytes.Equal(s.target, cur.target) || !bytes.Equal(s.metadata, cur.metadata) ||
		s.meta.Mode() != cur.meta.Mode() || s.side.Mode() != cur.side.Mode() {
		return errors.New("workspace, target or metadata changed during clear")
	}
	return nil
}

// Keep all unrelated fields and original JSON spelling, including numbers
// and unknown fields. Reject keys that encoding/json could match twice.
func clearBackend(raw []byte, previous string) ([]byte, error) {
	invalid := errors.New("expected unambiguous HTTP backend in metadata.json")
	if !json.Valid(raw) {
		return nil, invalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, invalid
	}
	var restored []byte
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, invalid
		}
		var value json.RawMessage
		if err = d.Decode(&value); err != nil {
			return nil, invalid
		}
		name, ok := key.(string)
		if !ok {
			return nil, invalid
		}
		if !strings.EqualFold(name, "backend") {
			continue
		}
		var current string
		if name != "backend" || restored != nil || json.Unmarshal(value, &current) != nil || current != httpclient.Backend {
			return nil, invalid
		}
		end := int(d.InputOffset())
		replacement, err := json.Marshal(previous)
		if err != nil {
			return nil, err
		}
		restored = append(bytes.Clone(raw[:end-len(value)]), replacement...)
		restored = append(restored, raw[end:]...)
	}
	if restored == nil {
		return nil, invalid
	}
	return restored, nil
}

func (s clearSnapshot) replace(dir string, data []byte) (clearSnapshot, error) {
	if err := s.check(dir); err != nil {
		return s, err
	}
	f, err := os.CreateTemp(dir, ".clear-*")
	if err != nil {
		return s, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(s.meta.Mode().Perm())
	}
	info, statErr := f.Stat()
	if err = errors.Join(err, statErr, f.Close()); err != nil {
		return s, err
	}
	if err = s.check(dir); err != nil {
		return s, err
	}
	if err = os.Rename(f.Name(), configfile.ConfigPath(dir)); err != nil {
		return s, err
	}
	s.meta, s.metadata = info, data
	return s, nil
}

func clearAnonymous(dir string, t httpclient.Target, remove func(string) (bool, error)) error {
	if t.PreviousBackend == "" || t.PreviousBackend == httpclient.Backend || !configfile.IsSupportedBackend(t.PreviousBackend) {
		return errors.New("cannot determine previous backend")
	}
	before, err := readClearSnapshot(dir)
	if err != nil {
		return err
	}
	current, err := httpclient.LoadTarget(dir)
	if err != nil || !reflect.DeepEqual(t, current) {
		return errors.New("saved BDP target changed")
	}
	data, err := clearBackend(before.metadata, t.PreviousBackend)
	if err != nil {
		return err
	}
	staged, err := before.replace(dir, data)
	if err != nil {
		return fmt.Errorf("restoring metadata before target removal: %w", err)
	}
	if err = staged.check(dir); err == nil {
		var removed bool
		removed, err = remove(dir)
		if err == nil && removed {
			actual, readErr := clearWorkspace(dir)
			if _, e := os.Lstat(httpclient.TargetPath(dir)); errors.Is(e, os.ErrNotExist) && readErr == nil &&
				os.SameFile(staged.dir, actual.dir) && os.SameFile(staged.meta, actual.meta) && bytes.Equal(staged.metadata, actual.metadata) {
				return nil
			}
			err = errors.New("could not confirm target removal")
		} else if err == nil {
			err = errors.New("target disappeared")
		}
	}
	if _, rollback := staged.replace(dir, before.metadata); rollback != nil {
		return fmt.Errorf("partial clear: %w; cannot restore prior HTTP metadata: %v; inspect metadata.json and http_target.json", err, rollback)
	}
	return fmt.Errorf("target removal failed, prior HTTP metadata restored: %w", err)
}

func clearAnonymousCommand(dir string, t httpclient.Target, remove func(string) (bool, error)) error {
	if err := clearAnonymous(dir, t, remove); err != nil {
		return HandleErrorRespectJSON("clearing %s: %v", httpclient.TargetFileName, err)
	}
	return nil
}

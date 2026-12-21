// Package node is the engine's node-local state: contains info about in-flight pushes
// and how far local repo has caught up with the log.
package node

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"toyengine/internal/model"
)

// Pending is the engine's memory of one in-flight push, written in pre-receive
// and consumed in the reference-transaction hooks. Key names the file: the receive-pack
// <pid>-<starttime>, which every hook of the same push shares.
// Different from push's identity in the log (Entry.PushID).
type Pending struct {
	Key   string      `json:"key"`
	Entry model.Entry `json:"entry"` // draft; Entry.Seq stays 0 until published
}

// State lives in a directory on the node's local disk.
type State struct{ dir string }

// Open creates node level directories (if required) and returns the state rooted at dir.
func Open(dir string) (*State, error) {
	if err := os.MkdirAll(filepath.Join(dir, "pending"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "committed"), 0o755); err != nil {
		return nil, err
	}
	return &State{dir: dir}, nil
}

// OpenRepo opens the state kept inside a bare repo's own directory (<repoDir>/toyengine), so it is
// deleted, copied and backed up together with the repo it describes.
func OpenRepo(repoDir string) (*State, error) {
	return Open(filepath.Join(repoDir, "toyengine"))
}

func (s *State) pendingPath(key string) string {
	return filepath.Join(s.dir, "pending", key+".json")
}

// SavePending writes (or modifies by overwrite) the pending record atomically.
func (s *State) SavePending(p Pending) error {
	return writeAtomic(s.pendingPath(p.Key), p)
}

// LoadPending returns the pending record or nil in absence.
func (s *State) LoadPending(key string) (*Pending, error) {
	b, err := os.ReadFile(s.pendingPath(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// DeletePending removes the record if exists. No error if does not exist.
func (s *State) DeletePending(key string) error {
	err := os.Remove(s.pendingPath(key))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SetApplied records that the local repo now reflects the log up to seq.
func (s *State) SetApplied(seq uint64) error {
	path := filepath.Join(s.dir, "committed", strconv.FormatUint(seq, 10))
	markerFile, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return markerFile.Close()
}

// markers returns the seq of every committed/<seq> file. Files with non-numeric names ignored. No committed directory = no markers.
func (s *State) markers() (map[uint64]bool, error) {
	dir, err := os.ReadDir(filepath.Join(s.dir, "committed"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found := make(map[uint64]bool)
	for _, entry := range dir {
		n, err := strconv.ParseUint(entry.Name(), 10, 64)
		if err != nil {
			continue
		}
		found[n] = true
	}
	return found, nil
}

// watermark is the highest N such that markers 1..N all exist.
func watermark(found map[uint64]bool) uint64 {
	w := uint64(0)
	for found[w+1] {
		w++
	}
	return w
}

// Applied returns the last applied log seq (0 if none).
func (s *State) Applied() (uint64, error) {
	found, err := s.markers()
	if err != nil {
		return 0, err
	}
	return watermark(found), nil
}

// TrimMarkersAboveGap deletes every marker above the first gap, so the markers form one
// unbroken run 1..N, and returns N. Without the trim, replaying the entry that fills a gap would
// make the watermark jump over markers of entries replay has not applied again yet. Callers
// should start from the returned N, not from a separate Applied() call, so both come from one scan.
// It scans the whole directory on each call, which is slow for a long log but fine for a toy.
func (s *State) TrimMarkersAboveGap() (uint64, error) {
	found, err := s.markers()
	if err != nil {
		return 0, err
	}
	w := watermark(found)
	for seq := range found {
		if seq <= w {
			continue
		}
		err := os.Remove(filepath.Join(s.dir, "committed", strconv.FormatUint(seq, 10)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
	}
	return w, nil
}

func writeAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Package replay rebuilds or catches up a bare git repo by replaying the engine's
// write-ahead log. It is the Go equivalent of engine/scripts/rebuild-check.py.
package replay

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"toyengine/internal/model"
	"toyengine/internal/node"
	"toyengine/internal/store"
)

// Opts controls replay behaviour.
type Opts struct {
	Logf func(string, ...any) // progress logger; nil = silent
}

// What classify decides for one ref update.
const (
	actionSkip  = "skip"  // the ref already has the new value
	actionWrite = "write" // the ref is at the old value, so the update can be written
	actionOther = "other" // anything else: ahead of this entry in the log, or a value the log never gave it
)

// classify compares the ref's current value with the update's old and new values.
func classify(cur, old, new string) (action string) {
	if cur == new {
		return actionSkip
	}
	if cur == old {
		return actionWrite
	}
	return actionOther
}

// readRef returns the commit id that ref points to in the bare repo at repoDir.
// A ref that does not exist gives model.ZeroOID, the same value the log uses for "no ref".
func readRef(repoDir string, ref string) (string, error) {
	cmd := exec.Command("git", "--git-dir", repoDir, "rev-parse", "--verify", "-q", ref)
	cmd.Env = append(os.Environ(), "TOY_REPLAY=1")
	out, err := cmd.Output()
	if err != nil {
		// With -q, exit code 1 and no output mean the ref is absent. Any other failure is a real error.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return model.ZeroOID, nil
		}
		return "", fmt.Errorf("read ref %s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// writeRef moves u.Ref from u.Old to u.New. Git refuses when the ref is not at u.Old at the moment
// of obtaining the ref lock. A New of model.ZeroOID deletes the ref, and an Old of model.ZeroOID means
// the ref must not exist yet.
func writeRef(repoDir string, u model.RefUpdate) error {
	var cmd *exec.Cmd
	if u.New == model.ZeroOID {
		cmd = exec.Command("git", "--git-dir", repoDir, "update-ref", "-d", u.Ref, u.Old)
	} else {
		cmd = exec.Command("git", "--git-dir", repoDir, "update-ref", u.Ref, u.New, u.Old)
	}
	cmd.Env = append(os.Environ(), "TOY_REPLAY=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("update-ref %s: %w\n%s", u.Ref, err, out)
	}
	return nil
}

// aheadInLog reports whether an entry after afterSeq gives ref the value cur, which means the ref
// is already ahead of the entry being replayed. It reads the head again because a push may have
// published an entry and moved the ref after Apply started.
func aheadInLog(s store.Store, afterSeq uint64, ref, cur string) (bool, error) {
	head, err := s.Head()
	if err != nil {
		return false, err
	}
	for j := afterSeq + 1; j <= head; j++ {
		e, err := s.ReadEntry(j)
		if err != nil {
			return false, err
		}
		for _, u := range e.Updates {
			if u.Ref == ref && u.New == cur {
				return true, nil
			}
		}
	}
	return false, nil
}

// applyUpdate brings a ref to the update's new value without moving it backwards. A ref that
// already has the value or is ahead of it in the log is not modified. A ref that holds a value the
// log never gave it is an error.
func applyUpdate(s store.Store, repoDir string, seq uint64, u model.RefUpdate) error {
	cur, err := readRef(repoDir, u.Ref)
	if err != nil {
		return err
	}
	action := classify(cur, u.Old, u.New)

	if action == actionWrite {
		writeErr := writeRef(repoDir, u)
		if writeErr == nil {
			return nil
		}
		// The write failed. Look at the ref once more, because a push may have moved it since the first look.
		cur, err = readRef(repoDir, u.Ref)
		if err != nil {
			return fmt.Errorf("%w (the write before it failed: %v)", err, writeErr)
		}
		action = classify(cur, u.Old, u.New)
		if action == actionWrite {
			return writeErr
		}
	}

	if action == actionSkip {
		return nil
	}

	ahead, err := aheadInLog(s, seq, u.Ref, cur)
	if err != nil {
		return err
	}
	if ahead {
		return nil
	}
	return fmt.Errorf("seq %d: ref %s is at %s, which is neither the old value %s nor the new value %s, "+
		"and no later entry explains it; rebuild this node by deleting its repo directory", seq, u.Ref, cur, u.Old, u.New)
}

// Apply replays the log in s into the bare git repo at repoDir, starting from
// the contiguous applied watermark in ns. It is resumable (safe to interrupt
// and re-run) and idempotent (running twice changes nothing).
//
// All git commands run with TOY_REPLAY=1 so any engine hooks installed in
// repoDir are no-ops and do not re-publish the ref updates to the log.
func Apply(s store.Store, repoDir string, ns *node.State, opts Opts) error {
	w, err := ns.TrimMarkersAboveGap()
	if err != nil {
		return err
	}
	head, err := s.Head()
	if err != nil {
		return err
	}

	// Repo is already up to date with log
	if head == w {
		return nil
	}

	// Marker seq beyond log's head
	if w > head {
		return fmt.Errorf("markers reach seq %d but the log head is %d (was the log wiped or replaced?)", w, head)
	}

	for seq := w + 1; seq <= head; seq++ {
		e, err := s.ReadEntry(seq)
		if err != nil {
			return err
		}

		if e.PackKey != "" {
			r, err := s.GetBlob(e.PackKey)
			if err != nil {
				return err
			}
			cmd := exec.Command("git", "--git-dir", repoDir, "index-pack", "--stdin")
			cmd.Stdin = r
			// Prevent hooks from triggering during replay
			cmd.Env = append(os.Environ(), "TOY_REPLAY=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				r.Close()
				return fmt.Errorf("seq %d index-pack: %w\n%s", seq, err, out)
			}
			r.Close()
		}

		for _, u := range e.Updates {
			err := applyUpdate(s, repoDir, seq, u)
			if err != nil {
				return err
			}
		}

		if err := ns.SetApplied(seq); err != nil {
			return err
		}
	}

	return nil
}

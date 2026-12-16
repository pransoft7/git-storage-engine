package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const oneUpdate = "0000000000000000000000000000000000000000 bbd828e01a500d406cd95e86e855bef0ee06e439 refs/heads/main\n"

// hookRun sets up one hook invocation: a temp data dir, a repo called "t", the given stdin, and a captured stderr.
type hookRun struct {
	t      *testing.T
	dir    string // TOYENGINE_DIR
	stdin  *os.File
	stderr *os.File
}

func newHookRun(t *testing.T, stdin string) *hookRun {
	t.Helper()
	h := &hookRun{t: t, dir: t.TempDir()}
	t.Setenv("TOYENGINE_DIR", h.dir)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "t.git"))
	t.Setenv("TOY_REPLAY", "")
	t.Setenv("ENGINE_STORE", "localdir") // tests of a missing setting unset it afterwards

	var err error
	if h.stdin, err = os.CreateTemp(t.TempDir(), "stdin"); err != nil {
		t.Fatal(err)
	}
	if _, err = h.stdin.WriteString(stdin); err != nil {
		t.Fatal(err)
	}
	if _, err = h.stdin.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if h.stderr, err = os.CreateTemp(t.TempDir(), "stderr"); err != nil {
		t.Fatal(err)
	}
	oldIn, oldErr := os.Stdin, os.Stderr
	os.Stdin, os.Stderr = h.stdin, h.stderr
	t.Cleanup(func() { os.Stdin, os.Stderr = oldIn, oldErr; h.stdin.Close(); h.stderr.Close() })
	return h
}

func (h *hookRun) read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func (h *hookRun) engineLog() string  { return h.read(filepath.Join(h.dir, "engine.log")) }
func (h *hookRun) stderrText() string { return h.read(h.stderr.Name()) }

// stdinConsumed reports how many bytes of stdin the hook has read.
func (h *hookRun) stdinConsumed() int64 {
	n, _ := h.stdin.Seek(0, io.SeekCurrent)
	return n
}

// pendingFiles lists the node's pending directory (empty if the hook staged nothing).
func (h *hookRun) pendingFiles() []os.DirEntry {
	entries, _ := os.ReadDir(filepath.Join(h.dir, "node", "t", "pending"))
	return entries
}

func failingKey() (string, error) { return "", errors.New("no /proc here") }

func fixedKey() (string, error) { return "1-1", nil }

// The key cannot be computed: pre-receive refuses, and only after reading everything Git wrote to stdin.
func TestHookPreReceiveRefusesWhenTheKeyFails(t *testing.T) {
	h := newHookRun(t, oneUpdate)
	if rc := runHook("pre-receive", nil, failingKey); rc != 1 {
		t.Fatalf("rc = %d; want 1 (refuse)", rc)
	}
	if got := h.stderrText(); !strings.Contains(got, "internal error") || !strings.Contains(got, "no /proc here") {
		t.Fatalf("stderr = %q; want the internal error with the reason", got)
	}
	if got := h.engineLog(); !strings.Contains(got, "pre-receive failed: pending key") {
		t.Fatalf("engine.log = %q; want the failure logged", got)
	}
	if n := h.stdinConsumed(); n != int64(len(oneUpdate)) {
		t.Fatalf("hook read %d of %d stdin bytes before refusing", n, len(oneUpdate))
	}
	if files := h.pendingFiles(); len(files) != 0 {
		t.Fatalf("staged %d pending files; want none", len(files))
	}
}

// The key cannot be computed: prepared must return an error so that Git aborts the transaction.
func TestHookPreparedFailsWhenTheKeyFails(t *testing.T) {
	h := newHookRun(t, oneUpdate)
	if rc := runHook("reference-transaction", []string{"prepared"}, failingKey); rc != 1 {
		t.Fatalf("rc = %d; want 1 (abort the transaction)", rc)
	}
	if got := h.stderrText(); !strings.Contains(got, "prepared failed") {
		t.Fatalf("stderr = %q; want 'prepared failed'", got)
	}
	if got := h.engineLog(); !strings.Contains(got, "PREPARED FAILED: pending key") {
		t.Fatalf("engine.log = %q; want the failure logged", got)
	}
}

// With no key, a hook must not fall back to the bare parent pid (the old key): a note left under that name
// must stay untouched. prepared would publish a draft found there, committed would record its slot.
func TestHookNeverFallsBackToTheBarePid(t *testing.T) {
	for _, c := range []struct {
		event string
		seq   int // 0 = unpublished draft (prepared would publish it); else a published slot (committed would mark it)
	}{{"prepared", 0}, {"committed", 7}} {
		h := newHookRun(t, oneUpdate)
		dir := filepath.Join(h.dir, "node", "t", "pending")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		note := filepath.Join(dir, strconv.Itoa(os.Getppid())+".json")
		draft := fmt.Sprintf(`{"key":"x","entry":{"seq":%d,"push_id":"stale-draft","updates":[{"ref":"refs/heads/stale","old":"%s","new":"bbd828e01a500d406cd95e86e855bef0ee06e439"}]}}`,
			c.seq, strings.Repeat("0", 40))
		if err := os.WriteFile(note, []byte(draft), 0o644); err != nil {
			t.Fatal(err)
		}

		runHook("reference-transaction", []string{c.event}, failingKey)

		if got, err := os.ReadFile(note); err != nil || string(got) != draft {
			t.Fatalf("%s: the note under the bare pid was consumed or changed (err %v)", c.event, err)
		}
		if entries, _ := os.ReadDir(filepath.Join(h.dir, "store", "t", "log")); len(entries) != 0 {
			t.Fatalf("%s: %d log entries were published; want none", c.event, len(entries))
		}
		if entries, _ := os.ReadDir(filepath.Join(h.dir, "node", "t", "committed")); len(entries) != 0 {
			t.Fatalf("%s: %d committed/ markers were written; want none", c.event, len(entries))
		}
	}
}

// Control: with a working key and nothing staged, prepared is ignored (rc 0). So the rc 1 above comes from the key failure.
func TestHookPreparedWithAWorkingKeyAndNothingStagedIsIgnored(t *testing.T) {
	h := newHookRun(t, oneUpdate)
	if rc := runHook("reference-transaction", []string{"prepared"}, fixedKey); rc != 0 {
		t.Fatalf("rc = %d; want 0", rc)
	}
	if got := h.engineLog(); !strings.Contains(got, "pending 1-1: nothing staged") {
		t.Fatalf("engine.log = %q; want the 'not ours' line for key 1-1", got)
	}
}

// Replay sets TOY_REPLAY=1: its hooks must return before any key is computed.
func TestHookReplayNeverComputesAKey(t *testing.T) {
	newHookRun(t, oneUpdate)
	t.Setenv("TOY_REPLAY", "1")
	mustNotBeCalled := func() (string, error) {
		t.Fatal("the pending key was computed during replay")
		return "", nil
	}
	for _, c := range []struct {
		name string
		args []string
	}{{"pre-receive", nil}, {"reference-transaction", []string{"prepared"}}} {
		if rc := runHook(c.name, c.args, mustNotBeCalled); rc != 0 {
			t.Fatalf("%s: rc = %d; want 0", c.name, rc)
		}
	}
}

// With no backend configured a hook refuses and creates nothing. The key works here, so the
// refusal can only come from the missing setting.
func TestHookRefusesWhenNoStoreIsConfigured(t *testing.T) {
	for _, mode := range []string{"unset", "empty"} {
		for _, c := range []struct {
			name string
			args []string
		}{{"pre-receive", nil}, {"reference-transaction", []string{"prepared"}}} {
			t.Run(mode+"/"+c.name, func(t *testing.T) {
				h := newHookRun(t, oneUpdate)
				if mode == "empty" {
					t.Setenv("ENGINE_STORE", "")
				} else {
					os.Unsetenv("ENGINE_STORE")
				}
				if rc := runHook(c.name, c.args, fixedKey); rc != 1 {
					t.Fatalf("rc = %d; want 1 (refuse)", rc)
				}
				if got := h.stderrText(); !strings.Contains(got, "ENGINE_STORE") {
					t.Fatalf("stderr = %q; want it to name ENGINE_STORE", got)
				}
				for _, sub := range []string{"store", "node"} {
					if _, err := os.Stat(filepath.Join(h.dir, sub)); err == nil {
						t.Fatalf("the refused hook created %s/ under the data dir", sub)
					}
				}
			})
		}
	}
}

// A pre-receive that refuses before parsing its input must still read everything Git wrote,
// so Git never writes into a closed pipe.
func TestHookPreReceiveReadsAllStdinWhenTheStoreFails(t *testing.T) {
	h := newHookRun(t, oneUpdate)
	t.Setenv("ENGINE_STORE", "")
	if rc := runHook("pre-receive", nil, fixedKey); rc != 1 {
		t.Fatalf("rc = %d; want 1 (refuse)", rc)
	}
	if n := h.stdinConsumed(); n != int64(len(oneUpdate)) {
		t.Fatalf("hook read %d of %d stdin bytes before refusing", n, len(oneUpdate))
	}
}

// Replay never needs a backend, so a missing setting must not stop it.
// This fails if the check ever moves above the TOY_REPLAY return.
func TestHookReplayIgnoresAMissingStore(t *testing.T) {
	newHookRun(t, oneUpdate)
	os.Unsetenv("ENGINE_STORE")
	t.Setenv("TOY_REPLAY", "1")
	for _, c := range []struct {
		name string
		args []string
	}{{"pre-receive", nil}, {"reference-transaction", []string{"prepared"}}} {
		if rc := runHook(c.name, c.args, fixedKey); rc != 0 {
			t.Fatalf("%s: rc = %d; want 0", c.name, rc)
		}
	}
}

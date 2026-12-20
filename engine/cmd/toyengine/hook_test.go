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
	t       *testing.T
	dir     string // TOYENGINE_DIR
	repoDir string // GIT_DIR: the repo's own directory, which holds its node state
	stdin   *os.File
	stderr  *os.File
}

func newHookRun(t *testing.T, stdin string) *hookRun {
	t.Helper()
	h := &hookRun{t: t, dir: t.TempDir()}
	h.repoDir = filepath.Join(t.TempDir(), "t.git")
	t.Setenv("TOYENGINE_DIR", h.dir)
	t.Setenv("GIT_DIR", h.repoDir)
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
	entries, _ := os.ReadDir(filepath.Join(h.repoDir, "toyengine", "pending"))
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

// committed cannot refuse (Git ignores its exit code), so a missing key can only be checked in the files:
// a note under the bare parent pid must stay untouched and no marker may be written.
// pre-receive and prepared are covered by the two ...WhenTheKeyFails tests above.
func TestHookNeverFallsBackToTheBarePid(t *testing.T) {
	h := newHookRun(t, "")
	dir := filepath.Join(h.repoDir, "toyengine", "pending")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, strconv.Itoa(os.Getppid())+".json")
	draft := fmt.Sprintf(`{"key":"x","entry":{"seq":7,"push_id":"stale-draft","updates":[{"ref":"refs/heads/stale","old":"%s","new":"bbd828e01a500d406cd95e86e855bef0ee06e439"}]}}`, strings.Repeat("0", 40))
	if err := os.WriteFile(note, []byte(draft), 0o644); err != nil {
		t.Fatal(err)
	}

	runHook("reference-transaction", []string{"committed"}, failingKey)

	if got, err := os.ReadFile(note); err != nil || string(got) != draft {
		t.Fatalf("the note under the bare pid was consumed or changed (err %v)", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(h.repoDir, "toyengine", "committed")); len(entries) != 0 {
		t.Fatalf("%d committed/ markers were written; want none", len(entries))
	}

	// Control: with a working key of the same name the hook does use the note. So the checks above
	// mean "refused to use the pid", not "looked in the wrong place".
	pidKey := func() (string, error) { return strconv.Itoa(os.Getppid()), nil }
	runHook("reference-transaction", []string{"committed"}, pidKey)

	if _, err := os.Stat(filepath.Join(h.repoDir, "toyengine", "committed", "7")); err != nil {
		t.Fatalf("control: marker 7 missing: %v", err)
	}
	if _, err := os.Stat(note); err == nil {
		t.Fatal("control: the note was not consumed")
	}
}

// pre-receive keeps its draft inside the repo's own directory.
func TestHookPreReceiveStagesInsideTheRepo(t *testing.T) {
	h := newHookRun(t, oneUpdate)
	if rc := runHook("pre-receive", nil, fixedKey); rc != 0 {
		t.Fatalf("rc = %d; want 0; stderr %q", rc, h.stderrText())
	}
	files := h.pendingFiles()
	if len(files) != 1 || files[0].Name() != "1-1.json" {
		t.Fatalf("pending files in <repo>/toyengine/pending = %v; want exactly 1-1.json", files)
	}
}

// committed records the slot as a marker inside the repo's own directory and drops the pending file there.
func TestHookCommittedRecordsInsideTheRepo(t *testing.T) {
	h := newHookRun(t, "")
	dir := filepath.Join(h.repoDir, "toyengine", "pending")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	draft := fmt.Sprintf(`{"key":"1-1","entry":{"seq":7,"push_id":"p","updates":[{"ref":"refs/heads/main","old":"%s","new":"bbd828e01a500d406cd95e86e855bef0ee06e439"}]}}`, strings.Repeat("0", 40))
	if err := os.WriteFile(filepath.Join(dir, "1-1.json"), []byte(draft), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runHook("reference-transaction", []string{"committed"}, fixedKey); rc != 0 {
		t.Fatalf("rc = %d; want 0", rc)
	}
	if _, err := os.Stat(filepath.Join(h.repoDir, "toyengine", "committed", "7")); err != nil {
		t.Fatalf("marker committed/7 missing inside the repo: %v (engine.log: %q)", err, h.engineLog())
	}
	if files := h.pendingFiles(); len(files) != 0 {
		t.Fatalf("pending file not removed: %v", files)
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
				for _, p := range []string{filepath.Join(h.dir, "store"), filepath.Join(h.repoDir, "toyengine")} {
					if _, err := os.Stat(p); err == nil {
						t.Fatalf("the refused hook created %s", p)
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

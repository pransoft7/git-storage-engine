package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

// ensureEnv gives the tests a repo root, an empty localdir data dir and a non-root user.
func ensureEnv(t *testing.T) (root string) {
	t.Helper()
	createEnv(t)
	root = t.TempDir()
	t.Setenv("GIT_PROJECT_ROOT", root)
	return root
}

// logWithEntries returns a log of n entries that each delete a ref that is not there (no pack needed).
func logWithEntries(t *testing.T, st store.Store, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		e := model.Entry{Seq: uint64(i), PushID: fmt.Sprint(i), Updates: []model.RefUpdate{
			{Ref: fmt.Sprintf("refs/heads/gone%d", i), Old: "a1b2c3d4", New: model.ZeroOID}}}
		if won, err := st.TryAppend(e); err != nil || !won {
			t.Fatal(won, err)
		}
	}
}

// names lists what is in dir, sorted.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func gitOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func TestEnsureLeavesAPresentRepoAloneAndAsksNoStore(t *testing.T) {
	root := ensureEnv(t)
	dir := filepath.Join(root, "demo.git")
	gitOut(t, "init", "-q", "--bare", dir)
	// Head fails, so any call to it would show up as an error.
	got, err := ensureRepo(failingHead{store.NewMemStore()}, dir)
	if err != nil || got != ensurePresent {
		t.Fatalf("ensureRepo = %v, %v; want ensurePresent, nil", got, err)
	}
	if want := []string{"demo.git"}; !reflect.DeepEqual(names(t, root), want) {
		t.Fatalf("root holds %v, want %v", names(t, root), want)
	}
}

func TestEnsureBuildsAMissingRepoWhoseLogExists(t *testing.T) {
	root := ensureEnv(t)
	dir := filepath.Join(root, "demo.git")
	// Pin two things the machine could otherwise hide. Git's own default branch is set to something else, so
	// that HEAD below proves the explicit --initial-branch. The system temp dir is made unusable: in production
	// it is another filesystem than the repo root, where renaming the built repo into place would fail.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "init.defaultBranch")
	t.Setenv("GIT_CONFIG_VALUE_0", "master")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))
	ms := store.NewMemStore()
	logWithEntries(t, ms, 2)

	got, err := ensureRepo(ms, dir)
	if err != nil || got != ensureBuilt {
		t.Fatalf("ensureRepo = %v, %v; want ensureBuilt, nil", got, err)
	}
	if out := gitOut(t, "--git-dir", dir, "rev-parse", "--is-bare-repository"); out != "true" {
		t.Fatalf("is-bare-repository = %q, want true", out)
	}
	if out := gitOut(t, "--git-dir", dir, "symbolic-ref", "HEAD"); out != "refs/heads/main" {
		t.Fatalf("HEAD = %q, want refs/heads/main", out)
	}
	if want := []string{"demo.git"}; !reflect.DeepEqual(names(t, root), want) {
		t.Fatalf("root holds %v, want only the repo (no temporary directory left)", names(t, root))
	}
	// Called again it is present, and does not rebuild.
	if got, err := ensureRepo(ms, dir); err != nil || got != ensurePresent {
		t.Fatalf("second call = %v, %v; want ensurePresent, nil", got, err)
	}
}

func TestEnsureWhenTheStoreFailsCreatesNothing(t *testing.T) {
	root := ensureEnv(t)
	got, err := ensureRepo(failingHead{store.NewMemStore()}, filepath.Join(root, "demo.git"))
	if !errors.Is(err, errBoom) {
		t.Fatalf("error %v; want it to wrap the store's error", err)
	}
	if got != 0 {
		t.Fatalf("result %v with an error; want the zero value, so a caller that forgets the error cannot read it as an answer", got)
	}
	if n := names(t, root); len(n) != 0 {
		t.Fatalf("root holds %v, want nothing", n)
	}
}

// git cannot run: the error is reported and the temporary directory does not stay behind.
func TestEnsureWhenGitInitFailsLeavesNoTemporaryDirectory(t *testing.T) {
	root := ensureEnv(t)
	ms := store.NewMemStore()
	logWithEntries(t, ms, 1)
	t.Setenv("PATH", "")
	got, err := ensureRepo(ms, filepath.Join(root, "demo.git"))
	if err == nil || got != 0 {
		t.Fatalf("ensureRepo = %v, %v; want the zero value and an error", got, err)
	}
	if n := names(t, root); len(n) != 0 {
		t.Fatalf("root holds %v, want nothing", n)
	}
}

// The path is a regular file: this is not "missing", it is a problem, and the file stays as it is.
func TestEnsureWhenThePathIsAFileIsAnError(t *testing.T) {
	root := ensureEnv(t)
	file := filepath.Join(root, "demo.git")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Head fails, so an error that is not the store's shows the path was judged first: a broken path
	// costs no store call and no git init.
	got, err := ensureRepo(failingHead{store.NewMemStore()}, file)
	if err == nil || got != 0 {
		t.Fatalf("ensureRepo = %v, %v; want the zero value and an error", got, err)
	}
	if errors.Is(err, errBoom) {
		t.Fatalf("error %q comes from the store: the broken path should be reported before the store is asked", err)
	}
	if want := []string{"demo.git"}; !reflect.DeepEqual(names(t, root), want) {
		t.Fatalf("root holds %v, want only the original file", names(t, root))
	}
}

// Many requests at once for the same new repo: all succeed, exactly one builds, nothing else is left.
func TestEnsureRaceHasOneBuilder(t *testing.T) {
	root := ensureEnv(t)
	dir := filepath.Join(root, "demo.git")
	ms := store.NewMemStore()
	logWithEntries(t, ms, 1)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		builtBy int
	)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := ensureRepo(ms, dir)
			if err != nil || (got != ensureBuilt && got != ensurePresent) {
				t.Errorf("ensureRepo = %v, %v", got, err)
				return
			}
			if got == ensureBuilt {
				mu.Lock()
				builtBy++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if builtBy != 1 {
		t.Fatalf("%d callers built the repo, want exactly 1", builtBy)
	}
	if want := []string{"demo.git"}; !reflect.DeepEqual(names(t, root), want) {
		t.Fatalf("root holds %v, want only the repo", names(t, root))
	}
	if out := gitOut(t, "--git-dir", dir, "rev-parse", "--is-bare-repository"); out != "true" {
		t.Fatalf("is-bare-repository = %q", out)
	}
}

// Under Apache the engine hooks are set through GIT_CONFIG_*, so they would fire during `git init`.
// ensureRepo must stop them (TOY_REPLAY=1), as replay does.
func TestEnsureDoesNotFireTheEngineHooks(t *testing.T) {
	root := ensureEnv(t)
	hooks := t.TempDir()
	mark := filepath.Join(t.TempDir(), "mark")
	script := "#!/bin/sh\n[ \"$TOY_REPLAY\" = 1 ] || touch \"$HOOK_MARK\"\n"
	for _, h := range []string{"pre-receive", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(hooks, h), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOOK_MARK", mark)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", hooks)

	// Proof that this git fires a hook during init at all. If it does not, the test has nothing to show.
	gitOut(t, "init", "-q", "--bare", "--initial-branch=main", filepath.Join(t.TempDir(), "probe.git"))
	if _, err := os.Stat(mark); err != nil {
		t.Skip("this git does not run hooks during git init")
	}
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}

	ms := store.NewMemStore()
	logWithEntries(t, ms, 1)
	if got, err := ensureRepo(ms, filepath.Join(root, "demo.git")); err != nil || got != ensureBuilt {
		t.Fatalf("ensureRepo = %v, %v", got, err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("an engine hook ran during the build")
	}
}

func TestEnsureUsage(t *testing.T) {
	ensureEnv(t)
	for _, args := range [][]string{nil, {"demo", "extra"}} {
		if rc := runEnsure(args); rc != 2 {
			t.Errorf("runEnsure(%v) = %d, want 2", args, rc)
		}
	}
}

func TestEnsureBadNameCreatesNothing(t *testing.T) {
	root := ensureEnv(t)
	for _, name := range []string{"", "../demo", "a/b", ".hidden", ".git"} {
		if rc := runEnsure([]string{name}); rc != 2 {
			t.Errorf("runEnsure(%q) = %d, want 2", name, rc)
		}
	}
	if n := names(t, root); len(n) != 0 {
		t.Fatalf("root holds %v, want nothing", n)
	}
}

func TestEnsureRefusesToRunAsRoot(t *testing.T) {
	root := ensureEnv(t)
	geteuid = func() int { return 0 }
	var rc int
	errText := captureStderr(t, func() { rc = runEnsure([]string{"demo"}) })
	if rc != 2 || !strings.Contains(errText, "ensure must not run as root") {
		t.Fatalf("rc=%d stderr=%q; want 2 and a message naming ensure", rc, errText)
	}
	if n := names(t, root); len(n) != 0 {
		t.Fatalf("root holds %v, want nothing", n)
	}
}

func TestEnsureNeedsTheRepoRootAndTheEngineStore(t *testing.T) {
	ensureEnv(t)
	t.Setenv("GIT_PROJECT_ROOT", "")
	if rc := runEnsure([]string{"demo"}); rc != 1 {
		t.Errorf("no root: got %d, want 1", rc)
	}
	t.Setenv("GIT_PROJECT_ROOT", t.TempDir())
	t.Setenv("ENGINE_STORE", "")
	if rc := runEnsure([]string{"demo"}); rc != 1 {
		t.Errorf("no store: got %d, want 1", rc)
	}
}

// The log has no entry (here: its directory exists and is empty): exit 3, nothing is built.
func TestEnsureCommandNotFoundExitsThree(t *testing.T) {
	root := ensureEnv(t)
	if err := os.MkdirAll(filepath.Join(dataDir(), "store", "ghost", "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	var rc int
	out := ""
	errText := captureStderr(t, func() { out = captureStdout(t, func() { rc = runEnsure([]string{"ghost"}) }) })
	if rc != 3 || out != "" || !strings.Contains(errText, `repo "ghost" not found`) {
		t.Fatalf("rc=%d stdout=%q stderr=%q; want 3, nothing on stdout, the reason on stderr", rc, out, errText)
	}
	if n := names(t, root); len(n) != 0 {
		t.Fatalf("root holds %v, want nothing", n)
	}
}

// ensure builds the directory, then sync catches it up: the two commands the gate will run in turn.
func TestEnsureCommandBuildsThenSyncCatchesUp(t *testing.T) {
	root := ensureEnv(t)
	logWithEntries(t, logOf(t, dataDir(), "demo"), 2)

	var rc int
	out := captureStdout(t, func() { rc = runEnsure([]string{"demo"}) })
	if rc != 0 || out != "built demo\n" {
		t.Fatalf("ensure: rc=%d out=%q; want 0 and \"built demo\\n\"", rc, out)
	}
	out = captureStdout(t, func() { rc = runSync([]string{"demo"}) })
	if rc != 0 || out != "synced demo through seq 2\n" {
		t.Fatalf("sync: rc=%d out=%q", rc, out)
	}
	out = captureStdout(t, func() { rc = runEnsure([]string{"demo"}) })
	if rc != 0 || out != "present demo\n" {
		t.Fatalf("ensure again: rc=%d out=%q; want 0 and \"present demo\\n\"", rc, out)
	}
	if want := []string{"demo.git"}; !reflect.DeepEqual(names(t, root), want) {
		t.Fatalf("root holds %v", names(t, root))
	}
}

// The repo's name is the argument without ONE trailing ".git", and its directory is <name>.git, as for sync, create
// and the hooks. The second case is the repo "a.git": dropping the suffix twice would split its log's name and its
// directory apart.
func TestEnsureCommandNamesTheRepoLikeSync(t *testing.T) {
	for _, tc := range []struct{ arg, name, dir string }{
		{"demo.git", "demo", "demo.git"},
		{"a.git.git", "a.git", "a.git.git"},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			root := ensureEnv(t)
			logWithEntries(t, logOf(t, dataDir(), tc.name), 1)
			var rc int
			out := captureStdout(t, func() { rc = runEnsure([]string{tc.arg}) })
			if rc != 0 || out != "built "+tc.name+"\n" {
				t.Fatalf("rc=%d out=%q; want 0 and %q (the name, not the argument)", rc, out, "built "+tc.name+"\n")
			}
			if want := []string{tc.dir}; !reflect.DeepEqual(names(t, root), want) {
				t.Fatalf("root holds %v, want %v", names(t, root), want)
			}
		})
	}
}

// ensureRepo fails (a regular file is where the repo directory should be): a failure, not "present" or "built".
func TestEnsureCommandWhenThePathIsAFileExitsOne(t *testing.T) {
	root := ensureEnv(t)
	logWithEntries(t, logOf(t, dataDir(), "demo"), 1)
	if err := os.WriteFile(filepath.Join(root, "demo.git"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var rc int
	out := ""
	errText := captureStderr(t, func() { out = captureStdout(t, func() { rc = runEnsure([]string{"demo"}) }) })
	if rc != 1 || out != "" || !strings.Contains(errText, "ensure failed") {
		t.Fatalf("rc=%d stdout=%q stderr=%q; want 1, nothing on stdout, \"ensure failed\" on stderr", rc, out, errText)
	}
}

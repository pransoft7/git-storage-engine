package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

func TestRepoDir(t *testing.T) {
	t.Setenv("GIT_PROJECT_ROOT", "/srv/git")
	for _, tc := range []struct{ name, want string }{
		{"demo2", "/srv/git/demo2.git"},
		{"my-repo_1", "/srv/git/my-repo_1.git"},
		{"demo2.git", "/srv/git/demo2.git"}, // the .git suffix is accepted and not doubled
	} {
		got, err := repoDir(tc.name)
		if err != nil || got != tc.want {
			t.Errorf("repoDir(%q) = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestRepoDirRejectsBadNames(t *testing.T) {
	t.Setenv("GIT_PROJECT_ROOT", "/srv/git")
	for _, name := range []string{"", "a/b", `a\b`, "/abs", "..", "../etc", ".hidden", ".git"} {
		if _, err := repoDir(name); !errors.Is(err, errBadName) {
			t.Errorf("repoDir(%q): want errBadName, got %v", name, err)
		}
	}
}

// A missing root is a configuration problem, not a bad name, so it must not look like one.
func TestRepoDirNeedsTheRoot(t *testing.T) {
	t.Setenv("GIT_PROJECT_ROOT", "")
	_, err := repoDir("demo2")
	if err == nil {
		t.Fatal("want an error when GIT_PROJECT_ROOT is empty")
	}
	if errors.Is(err, errBadName) {
		t.Fatalf("an empty root must not be reported as a bad name: %v", err)
	}
}

// captureStdout returns what fn wrote to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

// syncFixture sets up a bare repo <root>/<name>.git and a local log with n entries that delete a
// ref (no pack needed, so it only exercises the command). It also pretends to be a non-root user.
func syncFixture(t *testing.T, name string, n int) (root string) {
	t.Helper()
	emptyDataDir(t)
	root = t.TempDir()
	t.Setenv("GIT_PROJECT_ROOT", root)
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })

	if out, err := exec.Command("git", "init", "-q", "--bare", filepath.Join(root, name+".git")).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	st, err := store.NewLocalDirStore(filepath.Join(dataDir(), "store", name))
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		e := model.Entry{Seq: uint64(i), PushID: fmt.Sprint(i), Updates: []model.RefUpdate{
			{Ref: fmt.Sprintf("refs/heads/gone%d", i), Old: "a1b2c3d4", New: model.ZeroOID}}}
		if won, err := st.TryAppend(e); err != nil || !won {
			t.Fatal(won, err)
		}
	}
	return root
}

func markersOf(t *testing.T, root, name string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, name+".git", "toyengine", "committed"))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestSyncUsage(t *testing.T) {
	syncFixture(t, "demo", 0)
	for _, args := range [][]string{nil, {"demo", "extra"}} {
		if rc := runSync(args); rc != 2 {
			t.Errorf("runSync(%v) = %d, want 2", args, rc)
		}
	}
}

func TestSyncBadNameCreatesNothing(t *testing.T) {
	root := syncFixture(t, "demo", 0)
	if rc := runSync([]string{"../demo"}); rc != 2 {
		t.Fatalf("bad name: got %d, want 2", rc)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 1 {
		t.Fatalf("expected only demo.git under the root, got %d entries", len(entries))
	}
}

func TestSyncNeedsTheRepoRoot(t *testing.T) {
	syncFixture(t, "demo", 0)
	t.Setenv("GIT_PROJECT_ROOT", "")
	if rc := runSync([]string{"demo"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
}

func TestSyncUnknownRepoCreatesNothing(t *testing.T) {
	root := syncFixture(t, "demo", 0)
	if rc := runSync([]string{"ghost"}); rc != 3 {
		t.Fatalf("got %d, want 3", rc)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 1 {
		t.Fatalf("sync created something under the root: %d entries", len(entries))
	}
}

func TestSyncNeedsEngineStore(t *testing.T) {
	syncFixture(t, "demo", 1)
	t.Setenv("ENGINE_STORE", "")
	if rc := runSync([]string{"demo"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
}

func TestSyncRefusesToRunAsRoot(t *testing.T) {
	root := syncFixture(t, "demo", 1)
	geteuid = func() int { return 0 }
	if rc := runSync([]string{"demo"}); rc != 2 {
		t.Fatalf("got %d, want 2", rc)
	}
	if _, err := os.Stat(filepath.Join(root, "demo.git", "toyengine")); err == nil {
		t.Fatal("running as root created the state directory")
	}
}

func TestSyncCatchesUpAndIsRepeatable(t *testing.T) {
	root := syncFixture(t, "demo", 2)
	for run := 1; run <= 2; run++ {
		var rc int
		out := captureStdout(t, func() { rc = runSync([]string{"demo"}) })
		if rc != 0 || out != "synced demo through seq 2\n" {
			t.Fatalf("run %d: rc=%d out=%q", run, rc, out)
		}
		if got, want := markersOf(t, root, "demo"), []string{"1", "2"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d: markers %v, want %v", run, got, want)
		}
	}
}

// The repo name is the directory name without .git, so the log of "demo" is used for "demo.git" too.
func TestSyncAcceptsTheGitSuffix(t *testing.T) {
	root := syncFixture(t, "demo", 1)
	var rc int
	out := captureStdout(t, func() { rc = runSync([]string{"demo.git"}) })
	if rc != 0 || out != "synced demo through seq 1\n" {
		t.Fatalf("rc=%d out=%q", rc, out)
	}
	if got := markersOf(t, root, "demo"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Fatalf("markers %v", got)
	}
}

func TestSyncFailureLeavesNoMarker(t *testing.T) {
	root := syncFixture(t, "demo", 0)
	st, _ := store.NewLocalDirStore(filepath.Join(dataDir(), "store", "demo"))
	bad := model.Entry{Seq: 1, PushID: "1", Updates: []model.RefUpdate{
		{Ref: "refs/heads/x", Old: model.ZeroOID, New: strings.Repeat("1", 40)}}} // an object the repo does not have
	if won, err := st.TryAppend(bad); err != nil || !won {
		t.Fatal(won, err)
	}
	if rc := runSync([]string{"demo"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
	if got := markersOf(t, root, "demo"); len(got) != 0 {
		t.Fatalf("a failed sync left markers %v", got)
	}
}

// A path that cannot be read for a reason other than "does not exist" is a failure, not "not found".
func TestSyncUnreadableRepoPathIsAFailure(t *testing.T) {
	root := syncFixture(t, "demo", 0)
	if err := os.WriteFile(filepath.Join(root, "broken.git"), nil, 0o644); err != nil { // a file where the repo dir should be
		t.Fatal(err)
	}
	if rc := runSync([]string{"broken"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
}

// A repo whose log holds only an entry with no updates syncs to that entry and gains no refs.
func TestSyncRepoWithOnlyAnEmptyEntry(t *testing.T) {
	root := syncFixture(t, "demo", 0)
	st, err := store.NewLocalDirStore(filepath.Join(dataDir(), "store", "demo"))
	if err != nil {
		t.Fatal(err)
	}
	if won, err := st.TryAppend(model.Entry{Seq: 1, PushID: "create", Updates: []model.RefUpdate{}}); err != nil || !won {
		t.Fatal(won, err)
	}

	var rc int
	out := captureStdout(t, func() { rc = runSync([]string{"demo"}) })
	if rc != 0 || out != "synced demo through seq 1\n" {
		t.Fatalf("rc=%d out=%q", rc, out)
	}
	if got, want := markersOf(t, root, "demo"), []string{"1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("markers %v, want %v", got, want)
	}
	refs, err := exec.Command("git", "--git-dir", filepath.Join(root, "demo.git"), "for-each-ref").Output()
	if err != nil || len(refs) != 0 {
		t.Fatalf("refs %q, err %v; want none", refs, err)
	}
	out = captureStdout(t, func() { rc = runInspect("demo") })
	if rc != 0 || !strings.Contains(out, "head=1") {
		t.Fatalf("inspect rc=%d out=%q", rc, out)
	}
}

// parseRepoName is the one rule for a repo name, shared by sync and create. It needs no GIT_PROJECT_ROOT.
func TestRepoName(t *testing.T) {
	t.Setenv("GIT_PROJECT_ROOT", "")
	for _, tc := range []struct{ in, want string }{
		{"demo2", "demo2"},
		{"my-repo_1", "my-repo_1"},
		{"demo2.git", "demo2"}, // the .git suffix is accepted and dropped
		{"a.git.git", "a.git"}, // only one suffix is dropped, as in repoDir
	} {
		got, err := parseRepoName(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parseRepoName(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestRepoNameRejectsBadNames(t *testing.T) {
	for _, name := range []string{"", "a/b", `a\b`, "/abs", "..", "../etc", ".hidden", ".git"} {
		if got, err := parseRepoName(name); !errors.Is(err, errBadName) || got != "" {
			t.Errorf("parseRepoName(%q) = %q, %v; want \"\" and errBadName", name, got, err)
		}
	}
}

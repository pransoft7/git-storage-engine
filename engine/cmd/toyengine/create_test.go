package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

func TestCreateRepoClaimsSlotOne(t *testing.T) {
	ms := store.NewMemStore()
	created, err := createRepo(ms, "node-1")
	if err != nil || !created {
		t.Fatalf("createRepo = %v, %v; want true, nil", created, err)
	}
	if h, _ := ms.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1", h)
	}
	got, err := ms.ReadEntry(1)
	if err != nil {
		t.Fatal(err)
	}
	want := model.Entry{Seq: 1, PushID: "node-1", Updates: []model.RefUpdate{}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("slot 1 = %#v, want %#v (no pack, an empty non-nil Updates)", got, want)
	}
}

// An empty slice is written as [], a nil slice as null. Tools that read the log expect a list.
func TestCreateRepoWritesAnEmptyListNotNull(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocalDirStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if created, err := createRepo(st, "node-1"); err != nil || !created {
		t.Fatalf("createRepo = %v, %v", created, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "log", store.SlotName(1)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"updates":[]`) {
		t.Fatalf("slot 1 file is %s, want it to contain \"updates\":[]", raw)
	}
}

func TestCreateRepoTwiceSecondOneLoses(t *testing.T) {
	ms := store.NewMemStore()
	if created, err := createRepo(ms, "first"); err != nil || !created {
		t.Fatalf("first = %v, %v", created, err)
	}
	created, err := createRepo(ms, "second")
	if err != nil || created {
		t.Fatalf("second = %v, %v; want false, nil (already exists is not an error)", created, err)
	}
	if h, _ := ms.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1: the second call must not append", h)
	}
	if e, _ := ms.ReadEntry(1); e.PushID != "first" {
		t.Fatalf("slot 1 belongs to %q, want the first caller", e.PushID)
	}
}

func TestCreateRepoOnARepoThatHasPushes(t *testing.T) {
	ms := store.NewMemStore()
	for i := 1; i <= 2; i++ {
		e := model.Entry{Seq: uint64(i), PushID: fmt.Sprint("p", i), PackKey: "packs/x.pack",
			Updates: []model.RefUpdate{{Ref: "refs/heads/main", Old: model.ZeroOID, New: strings.Repeat("a", 40)}}}
		if won, err := ms.TryAppend(e); err != nil || !won {
			t.Fatal(won, err)
		}
	}
	created, err := createRepo(ms, "late")
	if err != nil || created {
		t.Fatalf("createRepo = %v, %v; want false, nil", created, err)
	}
	if h, _ := ms.Head(); h != 2 {
		t.Fatalf("Head = %d, want 2: the log must be untouched", h)
	}
}

func TestCreateRepoRefusesAnEmptyPushID(t *testing.T) {
	ms := store.NewMemStore()
	created, err := createRepo(ms, "")
	if err == nil || created {
		t.Fatalf("createRepo = %v, %v; want false and an error", created, err)
	}
	if h, _ := ms.Head(); h != 0 {
		t.Fatalf("Head = %d, want 0: nothing may be written", h)
	}
}

var errBoom = errors.New("boom")

// A store that fails every append, to see that createRepo reports the error and does not say "created".
type failingAppend struct{ store.Store }

func (failingAppend) TryAppend(model.Entry) (bool, error) { return false, errBoom }

// The caller needs the store's own error (an S3 status, "outcome unknown"), so it must be wrapped, not replaced.
func TestCreateRepoReportsAStoreError(t *testing.T) {
	created, err := createRepo(failingAppend{store.NewMemStore()}, "node-1")
	if err == nil || created {
		t.Fatalf("createRepo = %v, %v; want false and the store's error", created, err)
	}
	if !errors.Is(err, errBoom) {
		t.Fatalf("error %q does not wrap the store's error: the cause is lost", err)
	}
}

// A store whose Head fails but whose append works.
type failingHead struct{ store.Store }

func (failingHead) Head() (uint64, error) { return 0, errBoom }

// Winning slot 1 is the whole answer. A later failure of an unrelated call must not turn it into an error.
func TestCreateRepoDoesNotDependOnHead(t *testing.T) {
	ms := store.NewMemStore()
	created, err := createRepo(failingHead{ms}, "node-1")
	if err != nil || !created {
		t.Fatalf("createRepo = %v, %v; want true, nil", created, err)
	}
	if h, _ := ms.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1", h)
	}
}

// Many creates at once, as if run on several nodes: exactly one may report that it created the repo.
func TestCreateRepoRaceHasOneWinner(t *testing.T) {
	ms := store.NewMemStore()
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
	)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			created, err := createRepo(ms, fmt.Sprint("id-", i))
			if err != nil {
				t.Error(err)
				return
			}
			if created {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("%d callers reported created, want exactly 1", winners)
	}
	if h, _ := ms.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1", h)
	}
}

// createEnv gives runCreate an empty localdir data dir and a non-root user, and returns the data dir.
func createEnv(t *testing.T) string {
	t.Helper()
	dir := emptyDataDir(t)
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })
	return dir
}

// logOf opens the localdir log of repo name under the data dir.
func logOf(t *testing.T, dir, name string) store.Store {
	t.Helper()
	st, err := store.NewLocalDirStore(filepath.Join(dir, "store", name))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func TestCreateUsage(t *testing.T) {
	createEnv(t)
	for _, args := range [][]string{nil, {"demo", "extra"}} {
		if rc := runCreate(args); rc != 2 {
			t.Errorf("runCreate(%v) = %d, want 2", args, rc)
		}
	}
}

func TestCreateBadNameCreatesNothing(t *testing.T) {
	dir := createEnv(t)
	for _, name := range []string{"", "../demo", "a/b", ".hidden", ".git"} {
		if rc := runCreate([]string{name}); rc != 2 {
			t.Errorf("runCreate(%q) = %d, want 2", name, rc)
		}
	}
	assertNothingCreated(t, dir)
}

func TestCreateRefusesToRunAsRoot(t *testing.T) {
	dir := createEnv(t)
	geteuid = func() int { return 0 }
	var rc int
	errText := captureStderr(t, func() { rc = runCreate([]string{"demo"}) })
	if rc != 2 {
		t.Fatalf("got %d, want 2", rc)
	}
	if !strings.Contains(errText, "create must not run as root") {
		t.Fatalf("stderr %q; want it to name the create command", errText)
	}
	assertNothingCreated(t, dir)
}

func TestCreateNeedsEngineStore(t *testing.T) {
	createEnv(t)
	t.Setenv("ENGINE_STORE", "")
	if rc := runCreate([]string{"demo"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
}

// create only talks to the store, so it must not need the repo root that sync needs.
func TestCreateStartsTheLogAndNeedsNoRepoRoot(t *testing.T) {
	dir := createEnv(t)
	t.Setenv("GIT_PROJECT_ROOT", "")
	var rc int
	out := captureStdout(t, func() { rc = runCreate([]string{"demo"}) })
	if rc != 0 || out != "created demo\n" {
		t.Fatalf("rc=%d out=%q; want 0 and \"created demo\\n\"", rc, out)
	}
	st := logOf(t, dir, "demo")
	if h, _ := st.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1", h)
	}
	e, err := st.ReadEntry(1)
	if err != nil || e.PushID == "" || e.PackKey != "" || e.Updates == nil || len(e.Updates) != 0 {
		t.Fatalf("slot 1 = %#v, %v; want a push id, no pack, an empty list of updates", e, err)
	}
}

func TestCreateTwiceExitsThreeAndChangesNothing(t *testing.T) {
	dir := createEnv(t)
	if rc := runCreate([]string{"demo"}); rc != 0 {
		t.Fatalf("first create = %d, want 0", rc)
	}
	first, _ := logOf(t, dir, "demo").ReadEntry(1)

	var rc int
	var out string
	errText := captureStderr(t, func() { out = captureStdout(t, func() { rc = runCreate([]string{"demo"}) }) })
	if rc != 3 {
		t.Fatalf("second create = %d, want 3", rc)
	}
	if out != "" || !strings.Contains(errText, `repo "demo" already exists`) {
		t.Fatalf("stdout %q, stderr %q; want nothing on stdout and the reason on stderr", out, errText)
	}
	st := logOf(t, dir, "demo")
	if h, _ := st.Head(); h != 1 {
		t.Fatalf("Head = %d, want 1", h)
	}
	if got, _ := st.ReadEntry(1); got.PushID != first.PushID {
		t.Fatalf("slot 1 changed from %q to %q", first.PushID, got.PushID)
	}
}

// "demo.git" and "demo" are the same repo, as for sync and the hooks.
func TestCreateAcceptsTheGitSuffix(t *testing.T) {
	dir := createEnv(t)
	var rc int
	out := captureStdout(t, func() { rc = runCreate([]string{"demo.git"}) })
	if rc != 0 || out != "created demo\n" {
		t.Fatalf("create demo.git = %d, %q; want 0 and \"created demo\\n\" (the name, not the argument)", rc, out)
	}
	if h, _ := logOf(t, dir, "demo").Head(); h != 1 {
		t.Fatalf("the log of demo has Head %d, want 1", h)
	}
	if rc := runCreate([]string{"demo"}); rc != 3 {
		t.Fatalf("create demo after demo.git = %d, want 3", rc)
	}
}

func TestCreateOnARepoThatHasPushesExitsThree(t *testing.T) {
	dir := createEnv(t)
	push := model.Entry{Seq: 1, PushID: "p1", PackKey: "packs/x.pack",
		Updates: []model.RefUpdate{{Ref: "refs/heads/main", Old: model.ZeroOID, New: strings.Repeat("a", 40)}}}
	if won, err := logOf(t, dir, "demo").TryAppend(push); err != nil || !won {
		t.Fatal(won, err)
	}
	if rc := runCreate([]string{"demo"}); rc != 3 {
		t.Fatalf("got %d, want 3", rc)
	}
	if got, _ := logOf(t, dir, "demo").ReadEntry(1); !reflect.DeepEqual(got, push) {
		t.Fatalf("slot 1 changed to %#v", got)
	}
}

// The store cannot be opened (the data dir is a file): a failure, not "already exists".
func TestCreateStoreThatCannotOpenExitsOne(t *testing.T) {
	createEnv(t)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOYENGINE_DIR", notADir)
	if rc := runCreate([]string{"demo"}); rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
}

// The store is unreachable: a failure, it says so, it does not claim "created", and it tells the
// operator that running create again is safe.
func TestCreateStoreErrorExitsOne(t *testing.T) {
	createEnv(t)
	t.Setenv("ENGINE_STORE", "s3")
	t.Setenv("ENGINE_S3_ENDPOINT", "http://127.0.0.1:1")
	var rc int
	var out string
	errText := captureStderr(t, func() { out = captureStdout(t, func() { rc = runCreate([]string{"demo"}) }) })
	if rc != 1 {
		t.Fatalf("got %d, want 1", rc)
	}
	if strings.Contains(out, "created") || !strings.Contains(errText, "create failed") || !strings.Contains(errText, "again") {
		t.Fatalf("stdout %q, stderr %q", out, errText)
	}
}

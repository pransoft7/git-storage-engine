package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"toyengine/internal/store"
)

// fresh temp dir as TOYENGINE_DIR, with localdir as the backend.
// Tests that want another value, or none, set it afterwards.
func emptyDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TOYENGINE_DIR", dir)
	t.Setenv("ENGINE_STORE", "localdir")
	return dir
}

// read-only opens must not create anything
func assertNothingCreated(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("created %d entries under the data dir; want none", len(entries))
	}
}

// ENGINE_STORE has no default. Unset and empty must both fail in every opener, and the message
// must name the variable, the valid values and the likely cause (PassEnv).
func TestOpenStoreWithoutEngineStoreIsRefused(t *testing.T) {
	for _, mode := range []string{"unset", "empty"} {
		for name, open := range map[string]func(string) (store.Store, error){
			"openStore": openStore, "openStoreReadOnly": openStoreReadOnly,
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				dir := emptyDataDir(t)
				if mode == "empty" {
					t.Setenv("ENGINE_STORE", "")
				} else {
					os.Unsetenv("ENGINE_STORE") // t.Setenv in emptyDataDir restores it afterwards
				}
				st, err := open("demo")
				if err == nil {
					t.Fatalf("want an error, got store %T", st)
				}
				for _, want := range []string{"ENGINE_STORE", "localdir", "s3", "PassEnv"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("err = %q; want it to mention %q", err, want)
					}
				}
				if st != nil {
					t.Fatalf("returned a non-nil store with an error (typed-nil trap): %T", st)
				}
				assertNothingCreated(t, dir)
			})
		}
	}
}

func TestOpenStoreExplicitLocalDir(t *testing.T) {
	emptyDataDir(t)
	t.Setenv("ENGINE_STORE", "localdir")
	st, err := openStore("demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st.(*store.LocalDirStore); !ok {
		t.Fatalf("backend is %T, want *store.LocalDirStore", st)
	}
}

func TestOpenStoreUnknownKindFailsAndCreatesNothing(t *testing.T) {
	dir := emptyDataDir(t)
	t.Setenv("ENGINE_STORE", "bogus")
	for name, open := range map[string]func(string) (store.Store, error){
		"openStore": openStore, "openStoreReadOnly": openStoreReadOnly,
	} {
		st, err := open("demo")
		if err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Fatalf("%s: want an error naming the bad ENGINE_STORE value, got store=%v err=%v", name, st, err)
		}
		if st != nil {
			t.Fatalf("%s: returned a non-nil store with an error (typed-nil trap): %T", name, st)
		}
	}
	assertNothingCreated(t, dir)
}

// answers everything with an empty list page and remembers the last request, to see which
// bucket and repo prefix a store really talks to
func recordingS3(t *testing.T) (url string, lastRequest func() string) {
	t.Helper()
	var mu sync.Mutex
	var last string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Method + " " + r.URL.RequestURI()
		mu.Unlock()
		w.Write([]byte(`<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string { mu.Lock(); defer mu.Unlock(); return last }
}

func TestOpenStoreS3TalksToTheEndpointBucketAndRepo(t *testing.T) {
	dir := emptyDataDir(t)
	endpoint, lastRequest := recordingS3(t)
	t.Setenv("ENGINE_STORE", "s3")
	t.Setenv("ENGINE_S3_ENDPOINT", endpoint+"/") // a trailing slash must not matter
	for name, open := range map[string]func(string) (store.Store, error){
		"openStore": openStore, "openStoreReadOnly": openStoreReadOnly,
	} {
		st, err := open("demo")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := st.(*store.S3Store); !ok {
			t.Fatalf("%s: backend is %T, want *store.S3Store", name, st)
		}
		if head, err := st.Head(); err != nil || head != 0 {
			t.Fatalf("%s: Head() = %d, %v; want 0, nil", name, head, err)
		}
		if got, want := lastRequest(), "GET /toyengine?list-type=2&prefix=demo%2Flog%2F"; got != want {
			t.Fatalf("%s: the store sent %q; want %q (bucket toyengine, repo demo)", name, got, want)
		}
	}
	assertNothingCreated(t, dir) // the s3 backend never touches the local data dir
}

func TestOpenStoreS3WithoutAnEndpointFailsAndCreatesNothing(t *testing.T) {
	dir := emptyDataDir(t)
	t.Setenv("ENGINE_STORE", "s3")
	t.Setenv("ENGINE_S3_ENDPOINT", "") // unset and empty are the same mistake
	for name, open := range map[string]func(string) (store.Store, error){
		"openStore": openStore, "openStoreReadOnly": openStoreReadOnly,
	} {
		st, err := open("demo")
		if err == nil || !strings.Contains(err.Error(), "ENGINE_S3_ENDPOINT") {
			t.Fatalf("%s: want an error naming ENGINE_S3_ENDPOINT, got store=%v err=%v", name, st, err)
		}
		if st != nil {
			t.Fatalf("%s: returned a non-nil store with an error (typed-nil trap): %T", name, st)
		}
	}
	assertNothingCreated(t, dir)
}

func TestOpenStoreUnknownKindListsTheSupportedOnes(t *testing.T) {
	emptyDataDir(t)
	t.Setenv("ENGINE_STORE", "bogus")
	_, err := openStore("demo")
	if err == nil || !strings.Contains(err.Error(), "localdir") || !strings.Contains(err.Error(), "s3") {
		t.Fatalf("err = %v; want it to list localdir and s3", err)
	}
}

func TestOpenStoreReadOnlyDoesNotCreateAndNamesTheRepo(t *testing.T) {
	dir := emptyDataDir(t)
	st, err := openStoreReadOnly("ghost")
	if err == nil || !strings.Contains(err.Error(), "no log for repo") || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("want a 'no log for repo \"ghost\"' error, got store=%v err=%v", st, err)
	}
	assertNothingCreated(t, dir)
}

func TestOpenStoreReadOnlyOpensAnExistingStore(t *testing.T) {
	emptyDataDir(t)
	if _, err := openStore("demo"); err != nil { // the writer side creates the directories
		t.Fatal(err)
	}
	st, err := openStoreReadOnly("demo")
	if err != nil {
		t.Fatal(err)
	}
	if head, err := st.Head(); err != nil || head != 0 {
		t.Fatalf("Head() = %d, %v; want 0, nil", head, err)
	}
}

// used to create root owned store dirs for a mistyped repo name and report "replayed through seq 0".
// has to fail like inspect does
func TestReplayOfUnknownRepoFailsAndCreatesNothing(t *testing.T) {
	dir := emptyDataDir(t)
	into := t.TempDir()
	if err := os.WriteFile(filepath.Join(into, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runReplay([]string{"ghost", "--into", into}); rc == 0 {
		t.Fatal("replay of a repo with no log should fail")
	}
	assertNothingCreated(t, dir)
}

// answers every request with status (and an S3 error body when it is not 2xx) and remembers the last one
func answeringS3(t *testing.T, status int) (url string, lastRequest func() string) {
	t.Helper()
	var mu sync.Mutex
	var last string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		last = r.Method + " " + r.URL.RequestURI()
		mu.Unlock()
		w.WriteHeader(status)
		if status >= 300 {
			w.Write([]byte("<Error><Code>Whatever</Code></Error>"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() string { mu.Lock(); defer mu.Unlock(); return last }
}

func TestInitStoreWithoutEngineStoreIsRefused(t *testing.T) {
	dir := emptyDataDir(t)
	os.Unsetenv("ENGINE_STORE")
	if rc := runInitStore(); rc == 0 {
		t.Fatal("want a refusal when ENGINE_STORE is unset")
	}
	assertNothingCreated(t, dir)
}

// start.sh runs init-store as root, so with localdir it must not create anything (root owned dirs break pushes)
func TestInitStoreLocalDirDoesNothing(t *testing.T) {
	dir := emptyDataDir(t)
	if rc := runInitStore(); rc != 0 {
		t.Fatalf("rc = %d; want 0", rc)
	}
	assertNothingCreated(t, dir)
}

func TestInitStoreS3NeedsAnEndpoint(t *testing.T) {
	dir := emptyDataDir(t)
	t.Setenv("ENGINE_STORE", "s3")
	t.Setenv("ENGINE_S3_ENDPOINT", "")
	if rc := runInitStore(); rc == 0 {
		t.Fatal("want a refusal without ENGINE_S3_ENDPOINT")
	}
	assertNothingCreated(t, dir)
}

// a new bucket (200) and one that already exists (409) both succeed, with one PUT /toyengine and nothing local
func TestInitStoreS3ProvisionsTheBucket(t *testing.T) {
	for name, status := range map[string]int{"new bucket": http.StatusOK, "already exists": http.StatusConflict} {
		t.Run(name, func(t *testing.T) {
			dir := emptyDataDir(t)
			endpoint, lastRequest := answeringS3(t, status)
			t.Setenv("ENGINE_STORE", "s3")
			t.Setenv("ENGINE_S3_ENDPOINT", endpoint)
			if rc := runInitStore(); rc != 0 {
				t.Fatalf("rc = %d; want 0", rc)
			}
			if got, want := lastRequest(), "PUT /toyengine"; got != want {
				t.Fatalf("the server saw %q; want %q", got, want)
			}
			assertNothingCreated(t, dir)
		})
	}
}

func TestInitStoreS3FailsLoudly(t *testing.T) {
	forbidden, _ := answeringS3(t, http.StatusForbidden)
	for name, endpoint := range map[string]string{"403": forbidden, "nothing listening": "http://127.0.0.1:1"} {
		t.Run(name, func(t *testing.T) {
			dir := emptyDataDir(t)
			t.Setenv("ENGINE_STORE", "s3")
			t.Setenv("ENGINE_S3_ENDPOINT", endpoint)
			if rc := runInitStore(); rc == 0 {
				t.Fatal("want a failure exit code")
			}
			assertNothingCreated(t, dir)
		})
	}
}

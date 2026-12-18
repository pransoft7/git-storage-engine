package store_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"toyengine/internal/store"
)

var _ store.Store = (*store.S3Store)(nil)

// every call is another node on the same data
func newS3(f *fakeS3, repo string) *store.S3Store {
	s := store.NewS3Store(f.URL(), testBucket, repo)
	s.Timeout = 2 * time.Second
	return s
}

// runs against the fake, always
func TestS3StoreContractFake(t *testing.T) {
	runContract(t, func(t *testing.T) func() store.Store {
		f := newFakeS3(t) // fresh server (empty data) per test
		return func() store.Store { return newS3(f, "repo") }
	})
}

var realRepoN atomic.Int64

// same contract on real SeaweedFS (ENGINE_S3_ENDPOINT=http://localhost:8333), skipped if unset.
// each test gets its own repo prefix in toyengine-test, nothing is cleaned up afterwards
func TestS3StoreContract(t *testing.T) {
	endpoint := os.Getenv("ENGINE_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("ENGINE_S3_ENDPOINT is not set; start SeaweedFS (engine/scripts/seaweed-smoke.py --keep) to run the contract against it")
	}
	req, _ := http.NewRequest(http.MethodPut, endpoint+"/"+testBucket, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("cannot reach %s: %v", endpoint, err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusConflict { // 409: bucket already there
		t.Fatalf("creating bucket %s: HTTP %d", testBucket, resp.StatusCode)
	}

	stamp := time.Now().UnixNano()
	runContract(t, func(t *testing.T) func() store.Store {
		repo := fmt.Sprintf("contract-%d-%d", stamp, realRepoN.Add(1))
		return func() store.Store { return store.NewS3Store(endpoint, testBucket, repo) }
	})
}

// server that accepts If-None-Match but ignores it (Garage): the winner count has to catch that
func TestS3ContractCountsWinnersOnANonEnforcingServer(t *testing.T) {
	f := newFakeS3(t)
	f.setEnforce(false)
	const racers = 20
	r := raceForSlot(func() store.Store { return newS3(f, "repo") }, 1, racers)
	if len(r.errs) != 0 || len(r.winners) != racers {
		t.Fatalf("%d winners, %d losers, %d errors; want all %d racers reported as winners by the broken server",
			len(r.winners), r.losers, len(r.errs), racers)
	}
}

// timeout, dropped connection or 5xx: no idea if the write landed. S3Store reads the slot back and
// compares PushIDs (mine = won, theirs = lost, empty = retry, unreadable = error)

func TestS3TryAppendWonButConnectionDropped(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.dropAfterStoring(1) // write lands, reply never arrives
	mine := entry(1, "mine")

	won, err := s.TryAppend(mine)
	if err != nil || !won {
		t.Fatalf("TryAppend = %v, %v; want true, nil (the read-back finds my entry)", won, err)
	}
	if got, err := s.ReadEntry(1); err != nil || !reflect.DeepEqual(got, mine) {
		t.Fatalf("slot 1 = %+v, %v; want my entry", got, err)
	}
	if n := f.putCount(); n != 1 {
		t.Fatalf("%d PUTs; want 1 (the read-back settled it, no second write)", n)
	}
}

func TestS3TryAppendWonButResponseTimedOut(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	s.Timeout = 150 * time.Millisecond
	f.stallAfterStoring(1) // write lands, server sits on the reply
	mine := entry(1, "mine")

	start := time.Now()
	won, err := s.TryAppend(mine)
	if err != nil || !won {
		t.Fatalf("TryAppend = %v, %v; want true, nil", won, err)
	}
	if took := time.Since(start); took < s.Timeout || took > 3*time.Second {
		t.Fatalf("took %v; want it to wait for the timeout (%v) and then settle quickly", took, s.Timeout)
	}
	if n := f.putCount(); n != 1 {
		t.Fatalf("%d PUTs; want 1", n)
	}
}

func TestS3TryAppendServerErrorNothingStoredIsRetried(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.failPuts(1, http.StatusServiceUnavailable, nil)
	mine := entry(1, "mine")

	won, err := s.TryAppend(mine)
	if err != nil || !won {
		t.Fatalf("TryAppend = %v, %v; want true, nil after one retry", won, err)
	}
	if n := f.putCount(); n != 2 {
		t.Fatalf("%d PUTs; want 2 (the failed one and the retry)", n)
	}
	if got, _ := s.ReadEntry(1); !reflect.DeepEqual(got, mine) {
		t.Fatalf("slot 1 = %+v; want my entry", got)
	}
}

// my PUT gets a 500 but another node took the slot meanwhile, read-back shows their PushID
func TestS3TryAppendServerErrorAndSomeoneElseWon(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	rival := entry(1, "rival")
	f.failPuts(1, http.StatusInternalServerError, func() { f.putEntry("r", rival) })

	won, err := s.TryAppend(entry(1, "mine"))
	if err != nil || won {
		t.Fatalf("TryAppend = %v, %v; want false, nil (the slot holds the rival's entry)", won, err)
	}
	if got, _ := s.ReadEntry(1); got.PushID != "rival" {
		t.Fatalf("slot 1 = %+v; want the rival's entry untouched", got)
	}
	if n := f.putCount(); n != 1 {
		t.Fatalf("%d PUTs; want 1 (no retry once the slot is known to be taken)", n)
	}
}

// first PUT answers 503 but is still in flight. Read-back sees an empty slot, then the PUT lands,
// then my retry gets 412. The slot is mine so that is a win.
func TestS3TryAppendLateWriteOfMineLandsBeforeTheRetry(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	mine := entry(1, "mine")
	f.failPuts(1, http.StatusServiceUnavailable, nil)
	f.afterNextGet(func() { f.putEntry("r", mine) })

	won, err := s.TryAppend(mine)
	if err != nil || !won {
		t.Fatalf("TryAppend = %v, %v; want true, nil (the 412 is my own entry)", won, err)
	}
	if n := f.putCount(); n != 2 {
		t.Fatalf("%d PUTs; want 2 (the failed first one and the retry that got 412)", n)
	}
}

// same timing but the slot is a rival's, still a loss
func TestS3TryAppendLateWriteOfARivalIsALoss(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.failPuts(1, http.StatusServiceUnavailable, nil)
	f.afterNextGet(func() { f.putEntry("r", entry(1, "rival")) })

	won, err := s.TryAppend(entry(1, "mine"))
	if err != nil || won {
		t.Fatalf("TryAppend = %v, %v; want false, nil", won, err)
	}
}

// 412 on the first try needs no read-back, nothing of ours can be in that slot
func TestS3TryAppendPlainLossCostsNoReadBack(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.putEntry("r", entry(1, "rival"))

	won, err := s.TryAppend(entry(1, "mine"))
	if err != nil || won {
		t.Fatalf("TryAppend = %v, %v; want false, nil", won, err)
	}
	if n := f.getCount(); n != 0 {
		t.Fatalf("%d GETs; want 0", n)
	}
}

func TestS3TryAppendGivesUpAfterBoundedRetries(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	s.Retries = 2
	f.failPuts(100, http.StatusInternalServerError, nil) // every write fails and nothing lands

	won, err := s.TryAppend(entry(1, "mine"))
	if err == nil || won {
		t.Fatalf("TryAppend = %v, %v; want false and an error", won, err)
	}
	if n := f.putCount(); n != 1+s.Retries {
		t.Fatalf("%d PUTs; want %d (the first try plus Retries)", n, 1+s.Retries)
	}
	if h, _ := s.Head(); h != 0 {
		t.Fatalf("Head = %d; nothing should have landed", h)
	}
}

// write may have landed and the read-back fails too: unknown, so error, never a guess
func TestS3TryAppendReadBackFailsToo(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.dropAfterStoring(1)
	f.failGets(100, http.StatusInternalServerError)

	won, err := s.TryAppend(entry(1, "mine"))
	if err == nil || won {
		t.Fatalf("TryAppend = %v, %v; want false and an error", won, err)
	}
	if f.getCount() < 1 {
		t.Fatal("the read-back never happened")
	}
}

func TestS3EveryCallHasATimeout(t *testing.T) {
	calls := map[string]func(s *store.S3Store) error{
		"Head":      func(s *store.S3Store) error { _, err := s.Head(); return err },
		"ReadEntry": func(s *store.S3Store) error { _, err := s.ReadEntry(1); return err },
		"GetBlob": func(s *store.S3Store) error {
			rc, err := s.GetBlob("packs/x.pack")
			if err == nil {
				rc.Close()
			}
			return err
		},
		"PutBlob": func(s *store.S3Store) error { return s.PutBlob("packs/x.pack", bytes.NewReader([]byte("x"))) },
		"TryAppend": func(s *store.S3Store) error {
			won, err := s.TryAppend(entry(1, "mine"))
			if won {
				return errors.New("reported a win against a server that never answers")
			}
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			f := newFakeS3(t)
			f.stallEverything()
			s := newS3(f, "r")
			s.Timeout = 100 * time.Millisecond

			start := time.Now()
			err := call(s)
			took := time.Since(start)
			if err == nil {
				t.Fatal("want an error from a server that never answers, got nil")
			}
			if took < s.Timeout/2 || took > 3*time.Second {
				t.Fatalf("returned after %v (%v); want it to wait for about the timeout (%v), not hang", took, err, s.Timeout)
			}
		})
	}
}

func TestS3HeadFollowsPaginationAndIgnoresJunk(t *testing.T) {
	f := newFakeS3(t)
	f.setPageSize(2)
	for seq := uint64(1); seq <= 5; seq++ {
		f.putEntry("r1", entry(seq, fmt.Sprint("p", seq)))
	}
	for _, junk := range []string{"notes.txt", ".tmp-123", "1.json", "0000000x.json", "00000000.json"} {
		f.putObject(testBucket+"/r1/log/"+junk, []byte("junk"))
	}
	f.putEntry("r10", entry(9, "other")) // "r1" must not match the prefix "r10"
	f.putEntry("r2", entry(9, "other"))

	h, err := newS3(f, "r1").Head()
	if err != nil || h != 5 {
		t.Fatalf("Head = %d, %v; want 5", h, err)
	}
	if n := f.listCount(); n < 3 {
		t.Fatalf("%d list requests; want at least 3 (page size 2, 5+ slot keys): pagination not followed", n)
	}
}

func TestS3ReposAreIsolated(t *testing.T) {
	f := newFakeS3(t)
	a, b := newS3(f, "a"), newS3(f, "b")
	if won, err := a.TryAppend(entry(1, "pa")); err != nil || !won {
		t.Fatalf("a.TryAppend = %v, %v", won, err)
	}
	if err := a.PutBlob("packs/x.pack", bytes.NewReader([]byte("blob of a"))); err != nil {
		t.Fatal(err)
	}
	if h, _ := b.Head(); h != 0 {
		t.Fatalf("b.Head = %d; want 0 (a's log is not b's)", h)
	}
	if _, err := b.ReadEntry(1); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("b.ReadEntry(1) err = %v; want fs.ErrNotExist", err)
	}
	if _, err := b.GetBlob("packs/x.pack"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("b.GetBlob err = %v; want fs.ErrNotExist", err)
	}
	if _, ok := f.object(testBucket + "/a/log/" + store.SlotName(1)); !ok {
		t.Fatal("a's entry is not at <bucket>/a/log/00000001.json")
	}
	if _, ok := f.object(testBucket + "/a/packs/x.pack"); !ok {
		t.Fatal("a's blob is not at <bucket>/a/packs/x.pack")
	}
}

// a retry must send the whole blob again, not what is left of the reader
func TestS3PutBlobRetriesWithTheWholeBody(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	content := bytes.Repeat([]byte("pack bytes "), 20000) // about 220 KB
	path := filepath.Join(t.TempDir(), "x.pack")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path) // callers pass an *os.File
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	f.failPuts(1, http.StatusInternalServerError, nil)

	if err := s.PutBlob("packs/x.pack", file); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	got, ok := f.object(testBucket + "/r/packs/x.pack")
	if !ok || !bytes.Equal(got, content) {
		t.Fatalf("stored %d bytes (found=%v); want all %d bytes", len(got), ok, len(content))
	}
	if n := f.putCount(); n != 2 {
		t.Fatalf("%d PUTs; want 2 (the failed one and the retry)", n)
	}
}

// readerOnly hides Seek and ReadAt (like a pipe), so S3Store can't rewind it and has to buffer
type readerOnly struct{ r io.Reader }

func (r readerOnly) Read(p []byte) (int, error) { return r.r.Read(p) }

func TestS3PutBlobFromAPlainStreamRetriesWithTheWholeBody(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	content := bytes.Repeat([]byte("stream bytes "), 20000)
	f.failPuts(1, http.StatusInternalServerError, nil)

	if err := s.PutBlob("packs/y.pack", readerOnly{bytes.NewReader(content)}); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	got, ok := f.object(testBucket + "/r/packs/y.pack")
	if !ok || !bytes.Equal(got, content) {
		t.Fatalf("stored %d bytes (found=%v); want all %d bytes", len(got), ok, len(content))
	}
	if n := f.putCount(); n != 2 {
		t.Fatalf("%d PUTs; want 2", n)
	}
}

// has Seek and ReadAt so the fast path gets tried, but Seek always fails (a pipe wrapped in an *os.File).
// has to fall back to buffering and still send everything
type seekFails struct{ *bytes.Reader }

func (seekFails) Seek(int64, int) (int64, error) { return 0, errors.New("illegal seek") }

func TestS3PutBlobFallsBackWhenSeekFails(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	content := bytes.Repeat([]byte("pipe bytes "), 1000)
	f.failPuts(1, http.StatusInternalServerError, nil)

	if err := s.PutBlob("packs/p.pack", seekFails{bytes.NewReader(content)}); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if got, ok := f.object(testBucket + "/r/packs/p.pack"); !ok || !bytes.Equal(got, content) {
		t.Fatalf("stored %d bytes (found=%v); want all %d bytes", len(got), ok, len(content))
	}
}

// knows where it is but can't find its end, so no size: must buffer
type noEnd struct{ *bytes.Reader }

func (r noEnd) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return 0, errors.New("cannot find the end")
	}
	return r.Reader.Seek(off, whence)
}

func TestS3PutBlobFallsBackWhenTheEndCannotBeFound(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	content := bytes.Repeat([]byte("no end "), 1000)

	if err := s.PutBlob("packs/e.pack", noEnd{bytes.NewReader(content)}); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if got, ok := f.object(testBucket + "/r/packs/e.pack"); !ok || !bytes.Equal(got, content) {
		t.Fatalf("stored %d bytes (found=%v); want all %d bytes", len(got), ok, len(content))
	}
}

// can seek to the end but not back. Falling back to ReadAll would read from the end and upload an
// empty blob as the pack, so the only safe answer is an error
type noWayBack struct{ *bytes.Reader }

func (r noWayBack) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekStart {
		return 0, errors.New("cannot seek back")
	}
	return r.Reader.Seek(off, whence)
}

func TestS3PutBlobRefusesAReaderItCannotPutBack(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")

	err := s.PutBlob("packs/n.pack", noWayBack{bytes.NewReader([]byte("the real pack"))})
	if err == nil {
		t.Fatal("PutBlob = nil; want an error (it must not upload what is left after the position was lost)")
	}
	if _, ok := f.object(testBucket + "/r/packs/n.pack"); ok {
		t.Fatal("something was stored although the body could not be read from its start")
	}
}

// body = everything from the reader's current position (like io.Copy), bytes already read are not sent
func TestS3PutBlobSendsFromTheReadersCurrentPosition(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	rd := bytes.NewReader([]byte("HEADER|payload"))
	rd.Seek(7, io.SeekStart) // the caller consumed "HEADER|"
	f.failPuts(1, http.StatusInternalServerError, nil)

	if err := s.PutBlob("packs/c.pack", rd); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if got, _ := f.object(testBucket + "/r/packs/c.pack"); string(got) != "payload" {
		t.Fatalf("stored %q; want %q on the first try and on the retry", got, "payload")
	}
}

// an empty blob is valid, sent with an explicit zero length, not chunked
func TestS3PutBlobEmpty(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	if err := s.PutBlob("packs/empty.pack", bytes.NewReader(nil)); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if got, ok := f.object(testBucket + "/r/packs/empty.pack"); !ok || len(got) != 0 {
		t.Fatalf("stored %d bytes (found=%v); want an empty object", len(got), ok)
	}
}

// SeaweedFS answers 403 for a write to a missing bucket. Definite refusal: no retry, no read-back, and
// the error has to point at the bucket since S3Store never creates it
func TestS3WriteToAMissingBucketExplainsItself(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r")
	f.failPuts(10, http.StatusForbidden, nil)

	err := s.PutBlob("packs/x.pack", bytes.NewReader([]byte("x")))
	if err == nil || !strings.Contains(err.Error(), `bucket "`+testBucket+`"`) || !strings.Contains(err.Error(), "never creates") ||
		!strings.Contains(err.Error(), "init-store") {
		t.Fatalf("PutBlob err = %v; want it to name the bucket, say S3Store never creates it and point at init-store", err)
	}
	won, err := s.TryAppend(entry(1, "mine"))
	if err == nil || won || !strings.Contains(err.Error(), "403") {
		t.Fatalf("TryAppend = %v, %v; want false and the 403", won, err)
	}
	if n := f.putCount(); n != 2 {
		t.Fatalf("%d PUTs; want 2 (one each: a 403 is definite, so no retries)", n)
	}
}

// a missing bucket must not look like an empty log, or a node could start a fresh history in the
// wrong place. Only NoSuchKey is fs.ErrNotExist
func TestS3MissingBucketIsAnErrorNotAnEmptyLog(t *testing.T) {
	f := newFakeS3(t)
	f.missingBucket()
	s := newS3(f, "r")

	if h, err := s.Head(); err == nil {
		t.Fatalf("Head = %d, nil; want an error", h)
	}
	if _, err := s.ReadEntry(1); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadEntry err = %v; want an error that is not fs.ErrNotExist", err)
	}
	if _, err := s.GetBlob("packs/x.pack"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("GetBlob err = %v; want an error that is not fs.ErrNotExist", err)
	}
	if err := s.PutBlob("packs/x.pack", bytes.NewReader([]byte("x"))); err == nil || !strings.Contains(err.Error(), "never creates") {
		t.Fatalf("PutBlob err = %v; want the bucket hint", err)
	}
	if won, err := s.TryAppend(entry(1, "mine")); err == nil || won {
		t.Fatalf("TryAppend = %v, %v; want false and an error", won, err)
	}
}

// provisioning: the first call creates the bucket, later calls find it there (409) and are fine
func TestS3EnsureBucketCreatesThenFindsIt(t *testing.T) {
	f := newFakeS3(t)
	s := newS3(f, "r1")
	for i := 1; i <= 2; i++ {
		if err := s.EnsureBucket(); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if n := f.bucketPutCount(); n != 2 {
		t.Fatalf("%d bucket creates reached the server; want 2", n)
	}
	if n := f.putCount() + f.getCount() + f.listCount(); n != 0 {
		t.Fatalf("EnsureBucket also sent %d object requests; want none", n)
	}
}

// anything but created or already there is an error that says what the server answered
func TestS3EnsureBucketReportsRealFailures(t *testing.T) {
	f := newFakeS3(t)
	f.missingBucket() // answers 403 to every PUT
	err := newS3(f, "r1").EnsureBucket()
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), testBucket) {
		t.Fatalf("err = %v; want the bucket name and the 403", err)
	}
}

// the real server's address, or skip. These tests use bucket names nobody else uses.
func realEndpoint(t *testing.T) string {
	t.Helper()
	endpoint := os.Getenv("ENGINE_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("ENGINE_S3_ENDPOINT is not set; point it at a running SeaweedFS to run this")
	}
	return endpoint
}

// SeaweedFS answers 403 to a write and NoSuchBucket to a read when the bucket is missing.
// The error must point at init-store and a read must not look like an empty log
func TestS3RealServerMissingBucketIsLoud(t *testing.T) {
	endpoint := realEndpoint(t)
	s := store.NewS3Store(endpoint, fmt.Sprintf("toyengine-nobucket-%d", time.Now().UnixNano()), "r")

	err := s.PutBlob("packs/x.pack", bytes.NewReader([]byte("x")))
	if err == nil || !strings.Contains(err.Error(), "init-store") {
		t.Fatalf("PutBlob err = %v; want a hint that points at init-store", err)
	}
	if h, err := s.Head(); err == nil {
		t.Fatalf("Head = %d, nil; a missing bucket must be an error, not an empty log", h)
	}
	if _, err := s.ReadEntry(1); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadEntry err = %v; want an error that is not fs.ErrNotExist", err)
	}
}

// SeaweedFS answers 409 to a second create. EnsureBucket takes that as success.
func TestS3RealServerEnsureBucketTwice(t *testing.T) {
	endpoint := realEndpoint(t)
	bucket := fmt.Sprintf("toyengine-ensure-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		req, _ := http.NewRequest(http.MethodDelete, endpoint+"/"+bucket, nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	})
	s := store.NewS3Store(endpoint, bucket, "r")
	for i := 1; i <= 2; i++ {
		if err := s.EnsureBucket(); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if h, err := s.Head(); err != nil || h != 0 {
		t.Fatalf("Head after EnsureBucket = %d, %v; want 0, nil (the bucket exists and is empty)", h, err)
	}
}

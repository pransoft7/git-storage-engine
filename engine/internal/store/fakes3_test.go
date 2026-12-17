package store_test

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

// every s3 test uses this, so nothing touches the production bucket
const testBucket = "toyengine-test"

// in-memory S3 (PUT/GET object, PUT bucket, ListObjectsV2) that tests can make misbehave. Real
// SeaweedFS can't be told to lose a reply after storing a write, which is what the read-back is for.
type fakeS3 struct {
	srv  *httptest.Server
	done chan struct{} // closed at cleanup to release stalled handlers

	mu             sync.Mutex
	objects        map[string][]byte // "<bucket>/<key>"
	enforce        bool              // false = accept If-None-Match and overwrite anyway, like Garage
	pageSize       int               // cap on keys per list page (0 = no cap)
	putFaults      []putFault        // consumed one per PUT, in order
	getFaults      int               // the next n object GETs answer getFaultStatus
	getFaultStatus int
	afterGet       func() // runs once, after the next GET looked the key up and before it answers
	stallAll       bool
	noBucket       bool            // behave like SeaweedFS when the bucket is missing (measured on 4.50)
	buckets        map[string]bool // buckets created through PUT /<bucket>, a second create answers 409 like SeaweedFS
	bucketPuts     int             // bucket creates that reached the handler
	puts, gets     int             // requests that reached the handler
	lists          int
}

type faultKind int

const (
	failNothingStored faultKind = iota // answer with status, nothing stored
	dropAfterStore                     // stored, then connection closed with no reply
	stallAfterStore                    // stored, then no reply until the client gives up
)

type putFault struct {
	kind   faultKind
	status int
	before func() // runs just before the reply, lets a test slip a rival's entry in
}

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}, buckets: map[string]bool{}, enforce: true, done: make(chan struct{})}
	f.srv = httptest.NewServer(f)
	t.Cleanup(func() {
		close(f.done)
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

func (f *fakeS3) URL() string { return f.srv.URL }

func (f *fakeS3) setEnforce(on bool) { f.mu.Lock(); f.enforce = on; f.mu.Unlock() }
func (f *fakeS3) setPageSize(n int)  { f.mu.Lock(); f.pageSize = n; f.mu.Unlock() }
func (f *fakeS3) stallEverything()   { f.mu.Lock(); f.stallAll = true; f.mu.Unlock() }

// writes get 403 AccessDenied, reads and lists 404 NoSuchBucket, like real SeaweedFS
func (f *fakeS3) missingBucket() { f.mu.Lock(); f.noBucket = true; f.mu.Unlock() }

func (f *fakeS3) addPutFaults(n int, ft putFault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.putFaults = append(f.putFaults, ft)
	}
}

// next n PUTs answer status and store nothing; before (optional) runs first
func (f *fakeS3) failPuts(n, status int, before func()) {
	f.addPutFaults(n, putFault{kind: failNothingStored, status: status, before: before})
}
func (f *fakeS3) dropAfterStoring(n int)  { f.addPutFaults(n, putFault{kind: dropAfterStore}) }
func (f *fakeS3) stallAfterStoring(n int) { f.addPutFaults(n, putFault{kind: stallAfterStore}) }

// next n object GETs answer status
func (f *fakeS3) failGets(n, status int) {
	f.mu.Lock()
	f.getFaults, f.getFaultStatus = n, status
	f.mu.Unlock()
}

// the next object GET answers from what it saw, then runs fn: a write landing just after that read,
// like a PUT still in flight when its client gave up
func (f *fakeS3) afterNextGet(fn func()) { f.mu.Lock(); f.afterGet = fn; f.mu.Unlock() }

func (f *fakeS3) putCount() int  { f.mu.Lock(); defer f.mu.Unlock(); return f.puts }
func (f *fakeS3) getCount() int  { f.mu.Lock(); defer f.mu.Unlock(); return f.gets }
func (f *fakeS3) listCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.lists }
func (f *fakeS3) bucketPutCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bucketPuts
}

func (f *fakeS3) object(name string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[name]
	return b, ok
}

func (f *fakeS3) putObject(name string, body []byte) {
	f.mu.Lock()
	f.objects[name] = body
	f.mu.Unlock()
}

// writes an entry straight in, as if another node won that slot
func (f *fakeS3) putEntry(repo string, e model.Entry) {
	b, _ := json.Marshal(e)
	f.putObject(testBucket+"/"+repo+"/log/"+store.SlotName(e.Seq), b)
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stallAll
	f.mu.Unlock()
	if stall {
		f.hang(r)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	f.mu.Lock()
	noBucket := f.noBucket
	f.mu.Unlock()
	switch {
	case noBucket && r.Method == http.MethodPut:
		io.Copy(io.Discard, r.Body)
		s3Error(w, http.StatusForbidden, "AccessDenied")
	case noBucket:
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
	case r.Method == http.MethodPut && key == "": // create bucket
		f.mu.Lock()
		exists := f.buckets[bucket]
		f.buckets[bucket] = true
		f.bucketPuts++
		f.mu.Unlock()
		if exists {
			s3Error(w, http.StatusConflict, "BucketAlreadyOwnedByYou")
			return
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut:
		f.put(w, r, bucket+"/"+key)
	case r.Method == http.MethodGet && key == "":
		f.list(w, r, bucket)
	case r.Method == http.MethodGet:
		f.get(w, r, bucket+"/"+key)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

// hold the request open until the client times out or the test ends
func (f *fakeS3) hang(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-f.done:
	}
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code></Error>`, code)
}

func (f *fakeS3) put(w http.ResponseWriter, r *http.Request, name string) {
	if r.ContentLength < 0 { // chunked upload: real S3 insists on a known length
		s3Error(w, http.StatusLengthRequired, "MissingContentLength")
		return
	}
	body, _ := io.ReadAll(r.Body) // always consume the body, as a real server would

	f.mu.Lock()
	f.puts++
	var fault *putFault
	if len(f.putFaults) > 0 {
		fault, f.putFaults = &f.putFaults[0], f.putFaults[1:]
	}
	if fault != nil && fault.kind == failNothingStored {
		f.mu.Unlock()
		if fault.before != nil {
			fault.before()
		}
		s3Error(w, fault.status, "InternalError")
		return
	}
	if _, exists := f.objects[name]; exists && f.enforce && r.Header.Get("If-None-Match") == "*" {
		f.mu.Unlock()
		s3Error(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	f.objects[name] = body
	f.mu.Unlock()

	if fault == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if fault.before != nil {
		fault.before()
	}
	switch fault.kind {
	case dropAfterStore:
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
	case stallAfterStore:
		f.hang(r)
	}
}

func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, name string) {
	f.mu.Lock()
	f.gets++
	if f.getFaults > 0 {
		f.getFaults--
		status := f.getFaultStatus
		f.mu.Unlock()
		s3Error(w, status, "InternalError")
		return
	}
	b, ok := f.objects[name]
	hook := f.afterGet
	f.afterGet = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if !ok {
		s3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Write(b)
}

// ListObjectsV2: sorted keys, a page is at most max-keys (or pageSize), the continuation token is
// the last key returned
func (f *fakeS3) list(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := bucket + "/" + q.Get("prefix")
	after := ""
	if tok := q.Get("continuation-token"); tok != "" {
		after = bucket + "/" + tok
	}
	limit := 1000
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n > 0 {
		limit = n
	}

	f.mu.Lock()
	f.lists++
	if f.pageSize > 0 && f.pageSize < limit {
		limit = f.pageSize
	}
	var names []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			names = append(names, k)
		}
	}
	f.mu.Unlock()

	sort.Strings(names)
	more := len(names) > limit
	if more {
		names = names[:limit]
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", more)
	if more {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", html.EscapeString(strings.TrimPrefix(names[len(names)-1], bucket+"/")))
	}
	for _, k := range names {
		fmt.Fprintf(&b, "<Contents><Key>%s</Key></Contents>", html.EscapeString(strings.TrimPrefix(k, bucket+"/")))
	}
	b.WriteString("</ListBucketResult>")
	w.Write([]byte(b.String()))
}

// n PUTs (with or without If-None-Match) to one key at the same instant, each on its own connection.
// returns how many got each status
func racePuts(t *testing.T, url string, n int, ifNoneMatch bool) map[int]int {
	t.Helper()
	var (
		mu     sync.Mutex
		counts = map[int]int{}
		wg     sync.WaitGroup
		start  = make(chan struct{})
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			client := &http.Client{Transport: &http.Transport{}} // its own connection
			defer client.CloseIdleConnections()
			req, _ := http.NewRequest(http.MethodPut, url, strings.NewReader(fmt.Sprintf("racer-%d", i)))
			if ifNoneMatch {
				req.Header.Set("If-None-Match", "*")
			}
			<-start
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("racer %d: %v", i, err)
				return
			}
			resp.Body.Close()
			mu.Lock()
			counts[resp.StatusCode]++
			mu.Unlock()
		}(i)
	}
	close(start)
	wg.Wait()
	return counts
}

func TestFakeS3EnforcesIfNoneMatch(t *testing.T) {
	f := newFakeS3(t)
	got := racePuts(t, f.URL()+"/b/k", 20, true)
	if got[200] != 1 || got[412] != 19 {
		t.Fatalf("20 conditional PUTs: %v; want exactly one 200 and nineteen 412", got)
	}
	// control: without the header a PUT overwrites, so the 412s above come from the header
	if got := racePuts(t, f.URL()+"/b/k", 3, false); got[200] != 3 {
		t.Fatalf("3 unconditional PUTs: %v; want three 200", got)
	}
}

// the "don't enforce" switch has to really let everyone win, or the winner-count test proves nothing
func TestFakeS3CanBeToldNotToEnforce(t *testing.T) {
	f := newFakeS3(t)
	f.setEnforce(false)
	if got := racePuts(t, f.URL()+"/b/k", 20, true); got[200] != 20 {
		t.Fatalf("20 conditional PUTs on a non-enforcing fake: %v; want twenty 200", got)
	}
}

// read side of the fake over plain HTTP, so a bug here isn't blamed on S3Store
func TestFakeS3ReadSide(t *testing.T) {
	f := newFakeS3(t)
	do := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, f.URL()+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := do("PUT", "/b", ""); code != 200 {
		t.Fatalf("create bucket: %d", code)
	}
	for _, k := range []string{"r/log/00000001.json", "r/log/00000002.json", "r/log/00000003.json", "other/x"} {
		do("PUT", "/b/"+k, "body of "+k)
	}
	if code, body := do("GET", "/b/r/log/00000002.json", ""); code != 200 || body != "body of r/log/00000002.json" {
		t.Fatalf("GET = %d %q", code, body)
	}
	if code, body := do("GET", "/b/r/log/00000009.json", ""); code != 404 || !strings.Contains(body, "NoSuchKey") {
		t.Fatalf("GET of a missing key = %d %q; want 404 NoSuchKey", code, body)
	}
	code, page1 := do("GET", "/b?list-type=2&prefix=r/log/&max-keys=2", "")
	if code != 200 || !strings.Contains(page1, "<IsTruncated>true</IsTruncated>") ||
		!strings.Contains(page1, "<NextContinuationToken>r/log/00000002.json</NextContinuationToken>") ||
		strings.Contains(page1, "00000003") || strings.Contains(page1, "other/x") {
		t.Fatalf("page 1 = %d %s", code, page1)
	}
	_, page2 := do("GET", "/b?list-type=2&prefix=r/log/&max-keys=2&continuation-token=r/log/00000002.json", "")
	if !strings.Contains(page2, "<IsTruncated>false</IsTruncated>") || !strings.Contains(page2, "<Key>r/log/00000003.json</Key>") ||
		strings.Contains(page2, "NextContinuationToken") {
		t.Fatalf("page 2 = %s", page2)
	}
}

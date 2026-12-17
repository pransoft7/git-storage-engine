package store

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"toyengine/internal/model"
)

// S3Store struct - one per repo. Keys are <repo>/packs/<sha>.pack and
// <repo>/log/<slot>.json in a single bucket. All repos share one bucket.
// Requests are unsigned since authentication is not set up for this toy project.
// The buckets are not created by the requests, needs to be provisioned.
// SeaweedFS returns 403 for a write to a missing bucket.

// TODO: Data model is inefficient, needs to be refactored later to decouple repo from the store.
type S3Store struct {
	Timeout                time.Duration // per HTTP call, also covers reading a streamed body. must be > 0
	Retries                int
	endpoint, bucket, repo string
	client                 *http.Client
}

// endpoint looks like http://localhost:8333
func NewS3Store(endpoint, bucket, repo string) *S3Store {
	return &S3Store{
		Timeout: 10 * time.Second, Retries: 3,
		endpoint: strings.TrimRight(endpoint, "/"), bucket: bucket, repo: repo,
		client: &http.Client{},
	}
}

const retryPause = 50 * time.Millisecond

// PutBlob uploads the body of a given io.Reader.
// Timeouts, connection errors and 5xx are retried with the whole body again.
// Blobs are content addressed so writing one twice is harmless.
func (s *S3Store) PutBlob(key string, r io.Reader) error {
	body, size, err := rewindable(r)
	if err != nil {
		return fmt.Errorf("s3 PutBlob %s: reading the body: %w", key, err)
	}
	for attempt := 0; ; attempt++ {
		status, err := s.put(key, body(), size, nil)
		if err == nil {
			return nil
		}
		if !unsure(status) || attempt >= s.Retries {
			return err
		}
		time.Sleep(retryPause)
	}
}

// Rewindable gives a fresh reader over the whole body (from r's current position) on every call, plus
// the size, so a retry re-sends everything. Seekable readers (files) stream from disk, the rest get buffered.
func rewindable(r io.Reader) (body func() io.Reader, size int64, err error) {
	if ra, ok := r.(io.ReaderAt); ok {
		if sk, ok := r.(io.Seeker); ok {
			// Get the current position of cursor (start position)
			start, err1 := sk.Seek(0, io.SeekCurrent)
			if err1 == nil {
				end, err2 := sk.Seek(0, io.SeekEnd)
				// Once we got start and end positions, put the cursor back at start
				if _, err3 := sk.Seek(start, io.SeekStart); err3 != nil {
					return nil, 0, fmt.Errorf("cannot restore the reader's position: %w", err3)
				}
				if err2 == nil {
					// SectionReader: own position, reads via ReadAt, no Close(), so the transport
					// won't close the file after the first attempt
					return func() io.Reader { return io.NewSectionReader(ra, start, end-start) }, end - start, nil
				}
			}
		}
	}
	data, err := io.ReadAll(r)
	return func() io.Reader { return bytes.NewReader(data) }, int64(len(data)), err
}

// GetBlob streams the blob, closing it ends the timeout. Missing key is fs.ErrNotExist
func (s *S3Store) GetBlob(key string) (io.ReadCloser, error) { return s.get(key) }

func logKey(seq uint64) string { return "log/" + SlotName(seq) }

// ReadEntry: a missing slot is fs.ErrNotExist
func (s *S3Store) ReadEntry(seq uint64) (model.Entry, error) {
	rc, err := s.get(logKey(seq))
	if err != nil {
		return model.Entry{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		return model.Entry{}, fmt.Errorf("s3 GET %s: %w", logKey(seq), err)
	}
	var e model.Entry
	if err := json.Unmarshal(b, &e); err != nil {
		return model.Entry{}, fmt.Errorf("s3 slot %d is not a valid entry: %w", seq, err)
	}
	return e, nil
}

// Head lists <repo>/log/ page by page and returns the highest valid slot number.
// O(n) in the log length, accepted for a toy.
// Limitation: We can start from last known head in the git node so that only newer slots are fetched.
func (s *S3Store) Head() (uint64, error) {
	prefix := s.repo + "/log/"
	var head uint64
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		status, rc, err := s.send(http.MethodGet, s.bucketURL()+"?"+q.Encode(), nil, 0, nil)
		if err != nil {
			return 0, fmt.Errorf("s3 list %s: %w", prefix, err)
		}
		b, readErr := io.ReadAll(rc)
		rc.Close()
		if status != http.StatusOK {
			return 0, s.statusError("list", prefix, status, bytes.NewReader(b))
		}
		if readErr != nil {
			return 0, fmt.Errorf("s3 list %s: %w", prefix, readErr)
		}
		var page struct {
			IsTruncated           bool
			NextContinuationToken string
			Contents              []struct{ Key string }
		}
		if err := xml.Unmarshal(b, &page); err != nil {
			return 0, fmt.Errorf("s3 list %s: unreadable answer: %w", prefix, err)
		}
		for _, c := range page.Contents {
			if seq, ok := ParseSlotName(strings.TrimPrefix(c.Key, prefix)); ok && seq > head {
				head = seq
			}
		}
		if !page.IsTruncated {
			return head, nil
		}
		if page.NextContinuationToken == "" {
			return 0, fmt.Errorf("s3 list %s: truncated answer without a continuation token", prefix)
		}
		token = page.NextContinuationToken
	}
}

// TryAppend claims slot e.Seq with PUT If-None-Match: *. 200 is a win, 412 means the slot is taken.
// On a timeout, connection error or 5xx we can't tell if it landed, so read the slot back and compare
// PushIDs: ours = won, someone else's = lost, empty = not landed (yet), retry up to Retries times.
// A 412 on a retry gets the same read-back, an earlier attempt may have landed late. If the
// read-back fails too the outcome is unknown, so (false, err) and the push aborts.
func (s *S3Store) TryAppend(e model.Entry) (bool, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return false, err
	}
	hdr := http.Header{"If-None-Match": {"*"}}
	var lastErr error
	for attempt := 0; attempt <= s.Retries; attempt++ {
		if attempt > 0 {
			time.Sleep(retryPause)
		}
		status, err := s.put(logKey(e.Seq), bytes.NewReader(b), int64(len(b)), hdr)
		switch {
		case err == nil:
			return true, nil
		case status == http.StatusPreconditionFailed && lastErr == nil:
			return false, nil // first try, so the slot was already taken
		case status == http.StatusPreconditionFailed:
			// an earlier attempt of ours may have landed after its read-back, so whose entry is it?
			got, rerr := s.ReadEntry(e.Seq)
			if rerr != nil {
				return false, fmt.Errorf("slot %d: taken, but by whom is unknown (read-back: %w)", e.Seq, rerr)
			}
			return got.PushID == e.PushID, nil
		case !unsure(status):
			return false, err // definite no (403, 404...), nothing to resolve
		}
		lastErr = err

		got, rerr := s.ReadEntry(e.Seq)
		switch {
		case rerr == nil:
			return got.PushID == e.PushID, nil
		case errors.Is(rerr, fs.ErrNotExist):
			continue // not landed (yet), try again
		default:
			return false, fmt.Errorf("slot %d: outcome unknown (put: %v; read-back: %v)", e.Seq, err, rerr)
		}
	}
	return false, fmt.Errorf("slot %d: %d attempts failed without landing: %w", e.Seq, s.Retries+1, lastErr)
}

// a failed PUT that may still have been applied: no answer at all (status 0) or a 5xx
func unsure(status int) bool { return status == 0 || status >= 500 }

func (s *S3Store) bucketURL() string { return s.endpoint + "/" + url.PathEscape(s.bucket) }

// EnsureBucket creates the bucket for provisioning. A bucket that already exists is fine and returns 409.
// Nothing else in S3Store calls it - missing bucket still fails loudly
func (s *S3Store) EnsureBucket() error {
	status, rc, err := s.send(http.MethodPut, s.bucketURL(), nil, 0, nil)
	if err != nil {
		return fmt.Errorf("s3 create bucket %q: %w", s.bucket, err)
	}
	defer rc.Close()
	if status/100 == 2 || status == http.StatusConflict {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(rc, 4096))
	var e struct{ Code string }
	xml.Unmarshal(b, &e)
	return fmt.Errorf("s3 create bucket %q: HTTP %d %s", s.bucket, status, e.Code)
}

// objectURL of key (relative to the repo) in the bucket
func (s *S3Store) objectURL(key string) string {
	segs := strings.Split(s.repo+"/"+key, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	return s.bucketURL() + "/" + strings.Join(segs, "/")
}

// ends the timeout on Close, a streamed body is read under it
type releaseOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r releaseOnClose) Close() error { err := r.ReadCloser.Close(); r.cancel(); return err }

// send does one HTTP call under s.Timeout. Caller must Close the body.
func (s *S3Store) send(method, target string, body io.Reader, size int64, header http.Header) (int, io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		cancel()
		return 0, nil, err
	}
	if body != nil {
		req.ContentLength = size // declared length, so never chunked (real S3 refuses chunked)
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	maps.Copy(req.Header, header)
	resp, err := s.client.Do(req)
	if err != nil {
		cancel()
		return 0, nil, err
	}
	return resp.StatusCode, releaseOnClose{resp.Body, cancel}, nil
}

// put does one PUT. status is 0 if there was no answer, err is nil only for a 2xx
func (s *S3Store) put(key string, body io.Reader, size int64, header http.Header) (int, error) {
	status, rc, err := s.send(http.MethodPut, s.objectURL(key), body, size, header)
	if err != nil {
		return 0, fmt.Errorf("s3 PUT %s: %w", key, err)
	}
	defer rc.Close()
	if status/100 == 2 {
		return status, nil
	}
	return status, s.statusError("PUT", key, status, rc)
}

// get does a GET, caller owns the body on success. Missing key is fs.ErrNotExist
func (s *S3Store) get(key string) (io.ReadCloser, error) {
	status, rc, err := s.send(http.MethodGet, s.objectURL(key), nil, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("s3 GET %s: %w", key, err)
	}
	if status == http.StatusOK {
		return rc, nil
	}
	defer rc.Close()
	serr := s.statusError("GET", key, status, rc)
	if status == http.StatusNotFound && serr.code != "NoSuchBucket" {
		return nil, fmt.Errorf("s3 GET %s: %w", key, fs.ErrNotExist)
	}
	return nil, serr
}

// a non-2xx answer with S3's <Error><Code>
type s3Error struct {
	msg  string
	code string
}

func (e *s3Error) Error() string { return e.msg }

// statusError builds the error from S3's <Error><Code> and hints at the bucket when that may be the
// problem (SeaweedFS answers 403 AccessDenied for a write to a missing bucket)
func (s *S3Store) statusError(op, key string, status int, body io.Reader) *s3Error {
	b, _ := io.ReadAll(io.LimitReader(body, 4096)) // error bodies are small, don't read more off the network
	var e struct{ Code string }
	xml.Unmarshal(b, &e)
	msg := fmt.Sprintf("s3 %s %s: HTTP %d %s", op, key, status, e.Code)
	if status == http.StatusForbidden || e.Code == "NoSuchBucket" {
		msg += fmt.Sprintf(" (does bucket %q exist? S3Store never creates it on its own, run: toyengine init-store)", s.bucket)
	}
	return &s3Error{msg: strings.TrimSpace(msg), code: e.Code}
}

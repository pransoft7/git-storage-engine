package store_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

func entry(seq uint64, id string) model.Entry {
	return model.Entry{
		Seq:     seq,
		PushID:  id,
		PackKey: "packs/x.pack",
		Updates: []model.RefUpdate{{Ref: "refs/heads/main", Old: model.ZeroOID, New: strings.Repeat("a", 40)}},
	}
}

// raceResult is what raceForSlot observed.
type raceResult struct {
	winners []string // PushIDs whose TryAppend reported (true, nil)
	losers  int      // callers that got a clean (false, nil)
	errs    []error
}

// raceForSlot makes n nodes (each with its own handle from open) call TryAppend for slot seq at
// the same instant, and counts how many report a win. Counting is the point: a store can accept a
// conditional write and not enforce it, and then several callers win.
func raceForSlot(open func() store.Store, seq uint64, n int) raceResult {
	handles := make([]store.Store, n)
	for i := range handles {
		handles[i] = open() // here, not in the goroutines: open may call t.Fatal, which needs the test goroutine
	}
	var (
		r            raceResult
		mu           sync.Mutex
		ready, alive sync.WaitGroup
		start        = make(chan struct{})
	)
	for i, h := range handles {
		ready.Add(1)
		alive.Add(1)
		go func(id string, h store.Store) {
			defer alive.Done()
			ready.Done()
			<-start // everyone waits at the line, then they all go at once
			won, err := h.TryAppend(entry(seq, id))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				r.errs = append(r.errs, err)
			case won:
				r.winners = append(r.winners, id)
			default:
				r.losers++
			}
		}(fmt.Sprintf("racer-%d", i), h)
	}
	ready.Wait()
	close(start)
	alive.Wait()
	return r
}

// checkDenseAndUnique fails unless slots 1..n exist, each holds its own Seq, and no PushID repeats.
func checkDenseAndUnique(t *testing.T, s store.Store, n int) {
	t.Helper()
	if h, _ := s.Head(); h != uint64(n) {
		t.Fatalf("Head = %d; want %d", h, n)
	}
	seen := map[string]bool{}
	for seq := uint64(1); seq <= uint64(n); seq++ {
		e, err := s.ReadEntry(seq)
		if err != nil {
			t.Fatalf("ReadEntry(%d): %v", seq, err)
		}
		if e.Seq != seq {
			t.Fatalf("slot %d holds entry with Seq %d", seq, e.Seq)
		}
		if seen[e.PushID] {
			t.Fatalf("push %s appears twice", e.PushID)
		}
		seen[e.PushID] = true
	}
}

// runContract is the behavioural spec of store.Store
//
// newBackend runs once per test and creates that test's own empty, shared data (temp directory,
// key prefix in a bucket). the open func it returns gives a new handle onto that data on every
// call. Two handles are two nodes sharing one log. A backend whose state lives inside the object
// (MemStore) returns that same object each time.
func runContract(t *testing.T, newBackend func(t *testing.T) (open func() store.Store)) {
	t.Run("HeadEmpty", func(t *testing.T) {
		s := newBackend(t)()
		if h, err := s.Head(); err != nil || h != 0 {
			t.Fatalf("Head = %d, %v; want 0, nil", h, err)
		}
	})

	t.Run("AppendRoundTrip", func(t *testing.T) {
		s := newBackend(t)()
		e := entry(1, "p1")
		won, err := s.TryAppend(e)
		if err != nil || !won {
			t.Fatalf("TryAppend = %v, %v; want true, nil", won, err)
		}
		if h, _ := s.Head(); h != 1 {
			t.Fatalf("Head = %d; want 1", h)
		}
		got, err := s.ReadEntry(1)
		if err != nil || !reflect.DeepEqual(got, e) {
			t.Fatalf("ReadEntry = %+v, %v; want %+v", got, err, e)
		}
	})

	t.Run("FirstWriterWins", func(t *testing.T) {
		s := newBackend(t)()
		first, second := entry(1, "first"), entry(1, "second")
		if won, err := s.TryAppend(first); err != nil || !won {
			t.Fatalf("first: %v, %v", won, err)
		}
		won, err := s.TryAppend(second)
		if err != nil || won {
			t.Fatalf("second: won=%v err=%v; want false, nil", won, err)
		}
		got, _ := s.ReadEntry(1)
		if got.PushID != "first" {
			t.Fatalf("slot was overwritten: %+v", got)
		}
	})

	t.Run("ReadMissingEntry", func(t *testing.T) {
		s := newBackend(t)()
		if _, err := s.ReadEntry(1); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v; want fs.ErrNotExist", err)
		}
	})

	t.Run("BlobRoundTripAndIdempotent", func(t *testing.T) {
		s := newBackend(t)()
		for i := 0; i < 2; i++ {
			if err := s.PutBlob("packs/abc.pack", strings.NewReader("hello pack")); err != nil {
				t.Fatalf("PutBlob #%d: %v", i, err)
			}
		}
		rc, err := s.GetBlob("packs/abc.pack")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		if b, _ := io.ReadAll(rc); !bytes.Equal(b, []byte("hello pack")) {
			t.Fatalf("got %q", b)
		}
	})

	t.Run("MissingBlob", func(t *testing.T) {
		s := newBackend(t)()
		if _, err := s.GetBlob("packs/nope.pack"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v; want fs.ErrNotExist", err)
		}
	})

	t.Run("ConcurrentAppendIsDenseAndUnique", func(t *testing.T) {
		s := newBackend(t)()
		const n = 50
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for {
					h, err := s.Head()
					if err != nil {
						t.Errorf("Head: %v", err)
						return
					}
					won, err := s.TryAppend(entry(h+1, fmt.Sprintf("push-%d", i)))
					if err != nil {
						t.Errorf("TryAppend(%d): %v", h+1, err)
						return
					}
					if won {
						return
					}
				}
			}(i)
		}
		wg.Wait()
		checkDenseAndUnique(t, s, n)
	})

	// Two independent handles on one backend model two nodes sharing one log: the log must stay
	// dense and every entry unique (this is what the S3 bucket will be under M2c).
	t.Run("TwoNodesRaceOnTheLog", func(t *testing.T) {
		open := newBackend(t)
		const n = 20
		nodes := make([]store.Store, n)
		for i := range nodes {
			nodes[i] = open()
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, s := range nodes {
			wg.Add(1)
			go func(i int, s store.Store) {
				defer wg.Done()
				<-start
				for {
					h, err := s.Head()
					if err != nil {
						t.Errorf("node %d Head: %v", i, err)
						return
					}
					won, err := s.TryAppend(entry(h+1, fmt.Sprintf("node-%d", i)))
					if err != nil {
						t.Errorf("node %d TryAppend(%d): %v", i, h+1, err)
						return
					}
					if won {
						return
					}
				}
			}(i, s)
		}
		close(start)
		wg.Wait()
		checkDenseAndUnique(t, open(), n)
	})

	// Counts winners of one slot under real concurrency, over several fresh slots (one lucky
	// round proves little). Exactly one (true, nil), the rest (false, nil), and the slot holds
	// the winner's entry.
	t.Run("SameSlotHasOneWinner", func(t *testing.T) {
		open := newBackend(t)
		const racers, rounds = 20, 5
		for seq := uint64(1); seq <= rounds; seq++ {
			r := raceForSlot(open, seq, racers)
			if len(r.errs) > 0 {
				t.Fatalf("slot %d: %d TryAppend errors, first: %v", seq, len(r.errs), r.errs[0])
			}
			if len(r.winners) != 1 || r.losers != racers-1 {
				t.Fatalf("slot %d: %d callers reported a win %v and %d a clean loss; want exactly 1 and %d",
					seq, len(r.winners), r.winners, r.losers, racers-1)
			}
			got, err := open().ReadEntry(seq)
			if err != nil || got.PushID != r.winners[0] {
				t.Fatalf("slot %d holds %+v (err %v); want the winner's entry %q", seq, got, err, r.winners[0])
			}
		}
	})

	// An entry with no ref updates and no pack is a legal log entry: it counts for Head, reads back
	// as written, and a second claim on the same slot loses cleanly.
	t.Run("EntryWithNoUpdates", func(t *testing.T) {
		for name, updates := range map[string][]model.RefUpdate{"nil": nil, "empty": {}} {
			t.Run(name, func(t *testing.T) {
				s := newBackend(t)()
				e := model.Entry{Seq: 1, PushID: "create-1", Updates: updates}
				if won, err := s.TryAppend(e); err != nil || !won {
					t.Fatalf("TryAppend = %v, %v; want true, nil", won, err)
				}
				if h, err := s.Head(); err != nil || h != 1 {
					t.Fatalf("Head = %d, %v; want 1, nil", h, err)
				}
				got, err := s.ReadEntry(1)
				if err != nil || !reflect.DeepEqual(got, e) {
					t.Fatalf("ReadEntry = %+v, %v; want %+v", got, err, e)
				}
				if won, err := s.TryAppend(model.Entry{Seq: 1, PushID: "create-2", Updates: updates}); err != nil || won {
					t.Fatalf("second claim of slot 1 = %v, %v; want false, nil", won, err)
				}
			})
		}
	})
}

func TestMemStoreContract(t *testing.T) {
	runContract(t, func(t *testing.T) func() store.Store {
		m := store.NewMemStore() // its state lives inside the object, so every handle is that object
		return func() store.Store { return m }
	})
}

func TestLocalDirStoreContract(t *testing.T) {
	runContract(t, func(t *testing.T) func() store.Store {
		root := t.TempDir()
		return func() store.Store {
			s, err := store.NewLocalDirStore(root) // a new object on the same directory = another node
			if err != nil {
				t.Fatal(err)
			}
			return s
		}
	})
}

// alwaysWinsStore is a deliberately broken store: it tells every TryAppend caller it won, the way a
// store that accepts If-None-Match without enforcing it would.
type alwaysWinsStore struct{ *store.MemStore }

func (s alwaysWinsStore) TryAppend(e model.Entry) (bool, error) {
	_, err := s.MemStore.TryAppend(e)
	return err == nil, err
}

// The winner count is only worth something if it can fail: against a store where everyone claims
// to win it must see every racer as a winner.
func TestCountingCatchesAStoreThatDoesNotEnforceTheCAS(t *testing.T) {
	broken := alwaysWinsStore{store.NewMemStore()}
	const racers = 20
	r := raceForSlot(func() store.Store { return broken }, 1, racers)
	if len(r.errs) != 0 || len(r.winners) != racers || r.losers != 0 {
		t.Fatalf("counted %d winners, %d losers, %d errors; want %d winners, 0 losers, 0 errors",
			len(r.winners), r.losers, len(r.errs), racers)
	}
}

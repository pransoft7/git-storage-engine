package replay_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/node"
	"toyengine/internal/replay"
	"toyengine/internal/store"
)

// git runs a git command, returns trimmed stdout, and fatals on error.
func git(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// bareRepo returns the path to a new empty bare git repo.
func bareRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, "init", "-q", "--bare", dir)
	return dir
}

// commitPack creates a working repo with one empty commit, packs it by cloning bare,
// stores the pack in ms under its content key, and returns (packKey, commitSHA, refName).
func commitPack(t *testing.T, ms *store.MemStore, msg string) (packKey, commitSHA, refName string) {
	t.Helper()
	work := t.TempDir()
	git(t, "init", "-q", work)
	git(t, "-C", work, "config", "user.email", "t@t.com")
	git(t, "-C", work, "config", "user.name", "T")
	if err := os.WriteFile(filepath.Join(work, "README"), []byte(msg), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, "-C", work, "add", "README")
	git(t, "-C", work, "commit", "-m", msg)
	commitSHA = git(t, "-C", work, "rev-parse", "HEAD")
	refName = "refs/heads/" + git(t, "-C", work, "rev-parse", "--abbrev-ref", "HEAD")

	bare := t.TempDir()
	git(t, "clone", "--no-local", "--bare", "-q", work, bare)

	packs, err := filepath.Glob(filepath.Join(bare, "objects", "pack", "*.pack"))
	if err != nil || len(packs) == 0 {
		t.Fatal("no pack in bare clone")
	}
	data, err := os.ReadFile(packs[0])
	if err != nil {
		t.Fatal(err)
	}
	// The filename is pack-<sha>.pack; the sha is the content key.
	base := filepath.Base(packs[0])
	sha := strings.TrimSuffix(strings.TrimPrefix(base, "pack-"), ".pack")
	packKey = model.PackKey(sha)
	if err := ms.PutBlob(packKey, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return packKey, commitSHA, refName
}

// refValue returns the current value of ref in a bare repo, or "" if absent.
func refValue(t *testing.T, repoDir, ref string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", repoDir, "rev-parse", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// mustAppend adds an entry to ms; fatals if the slot is already taken.
func mustAppend(t *testing.T, ms *store.MemStore, e model.Entry) {
	t.Helper()
	ok, err := ms.TryAppend(e)
	if err != nil || !ok {
		t.Fatalf("TryAppend seq=%d: ok=%v err=%v", e.Seq, ok, err)
	}
}

// openNodeState opens (or creates) the replay node state inside the target repo.
func openNodeState(t *testing.T, repoDir string) *node.State {
	t.Helper()
	ns, err := node.Open(filepath.Join(repoDir, "toyengine"))
	if err != nil {
		t.Fatal(err)
	}
	return ns
}

// TestApplyEmptyLog: no log entries → Apply returns nil, Applied stays 0.
func TestApplyEmptyLog(t *testing.T) {
	ms := store.NewMemStore()
	target := bareRepo(t)
	ns := openNodeState(t, target)

	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if w, _ := ns.Applied(); w != 0 {
		t.Fatalf("want Applied=0, got %d", w)
	}
}

// TestApplyWithPack: one entry carrying a pack and a ref creation.
func TestApplyWithPack(t *testing.T) {
	ms := store.NewMemStore()
	packKey, commitSHA, refName := commitPack(t, ms, "init")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey,
		Updates: []model.RefUpdate{{Ref: refName, Old: model.ZeroOID, New: commitSHA}},
	})

	target := bareRepo(t)
	ns := openNodeState(t, target)

	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if got := refValue(t, target, refName); got != commitSHA {
		t.Fatalf("%s: want %s, got %q", refName, commitSHA, got)
	}
	if w, _ := ns.Applied(); w != 1 {
		t.Fatalf("want Applied=1, got %d", w)
	}
}

// TestApplyDelete: create a ref then delete it; the ref must be absent afterward.
func TestApplyDelete(t *testing.T) {
	ms := store.NewMemStore()
	packKey, commitSHA, refName := commitPack(t, ms, "init")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey,
		Updates: []model.RefUpdate{{Ref: refName, Old: model.ZeroOID, New: commitSHA}},
	})
	mustAppend(t, ms, model.Entry{
		Seq: 2, PushID: "2",
		Updates: []model.RefUpdate{{Ref: refName, Old: commitSHA, New: model.ZeroOID}},
	})

	target := bareRepo(t)
	ns := openNodeState(t, target)

	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if got := refValue(t, target, refName); got != "" {
		t.Fatalf("ref should be gone, got %s", got)
	}
	if w, _ := ns.Applied(); w != 2 {
		t.Fatalf("want Applied=2, got %d", w)
	}
}

// TestApplyIdempotent: running Apply twice produces the same result without error.
func TestApplyIdempotent(t *testing.T) {
	ms := store.NewMemStore()
	packKey, commitSHA, refName := commitPack(t, ms, "init")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey,
		Updates: []model.RefUpdate{{Ref: refName, Old: model.ZeroOID, New: commitSHA}},
	})

	target := bareRepo(t)
	ns := openNodeState(t, target)

	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if got := refValue(t, target, refName); got != commitSHA {
		t.Fatalf("%s: want %s, got %q", refName, commitSHA, got)
	}
	if w, _ := ns.Applied(); w != 1 {
		t.Fatalf("want Applied=1, got %d", w)
	}
}

// TestApplyResumes: entry 1 is already applied (watermark=1); Apply must process
// only entry 2, leaving entry 1's ref unchanged and entry 2's ref present.
func TestApplyResumes(t *testing.T) {
	ms := store.NewMemStore()
	// Two independent commits, stored under different ref names.
	packKey1, sha1, _ := commitPack(t, ms, "first")
	packKey2, sha2, _ := commitPack(t, ms, "second")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey1,
		Updates: []model.RefUpdate{{Ref: "refs/heads/alpha", Old: model.ZeroOID, New: sha1}},
	})
	mustAppend(t, ms, model.Entry{
		Seq: 2, PushID: "2", PackKey: packKey2,
		Updates: []model.RefUpdate{{Ref: "refs/heads/beta", Old: model.ZeroOID, New: sha2}},
	})

	target := bareRepo(t)
	ns := openNodeState(t, target)

	// Simulate entry 1 already applied: import its pack and move the ref manually.
	r, err := ms.GetBlob(packKey1)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "--git-dir", target, "index-pack", "--stdin")
	cmd.Stdin = r
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("index-pack: %v\n%s", err, out)
	}
	r.Close()
	git(t, "--git-dir", target, "update-ref", "refs/heads/alpha", sha1)
	if err := ns.SetApplied(1); err != nil {
		t.Fatal(err)
	}

	// Apply: only entry 2 should be processed.
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if got := refValue(t, target, "refs/heads/alpha"); got != sha1 {
		t.Fatalf("refs/heads/alpha: want %s, got %q (should be unchanged)", sha1, got)
	}
	if got := refValue(t, target, "refs/heads/beta"); got != sha2 {
		t.Fatalf("refs/heads/beta: want %s, got %q", sha2, got)
	}
	if w, _ := ns.Applied(); w != 2 {
		t.Fatalf("want Applied=2, got %d", w)
	}
}

// TestApplyLockedRefFailsCleanly: another process holds the ref lock (a push between prepared
// and committed). Apply must fail without a marker or a ref change, and the next run must converge.
func TestApplyLockedRefFailsCleanly(t *testing.T) {
	ms := store.NewMemStore()
	packKey, sha, refName := commitPack(t, ms, "init")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey,
		Updates: []model.RefUpdate{{Ref: refName, Old: model.ZeroOID, New: sha}},
	})
	target := bareRepo(t)
	ns := openNodeState(t, target)

	lock := filepath.Join(target, refName+".lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err == nil {
		t.Fatal("Apply succeeded while the ref lock was held")
	}
	if got := refValue(t, target, refName); got != "" {
		t.Fatalf("%s moved to %s despite the lock", refName, got)
	}
	if w, _ := ns.Applied(); w != 0 {
		t.Fatalf("want Applied=0 after the failed run, got %d", w)
	}

	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatalf("Apply after the lock was released: %v", err)
	}
	if got := refValue(t, target, refName); got != sha {
		t.Fatalf("%s: want %s, got %q", refName, sha, got)
	}
	if w, _ := ns.Applied(); w != 1 {
		t.Fatalf("want Applied=1, got %d", w)
	}
}

// failAtStore fails ReadEntry for one slot, which stands in for a replay process that dies there.
type failAtStore struct {
	store.Store
	seq uint64
}

func (f failAtStore) ReadEntry(seq uint64) (model.Entry, error) {
	if seq == f.seq {
		return model.Entry{}, errors.New("simulated crash")
	}
	return f.Store.ReadEntry(seq)
}

// TestApplyAfterCrashWithHole: the repo already has the effect of entries 1-6 but the marker for 5
// is missing (a hole). Replay re-applies 5 and 6, and dies before it re-applies 6. A restart must
// still end with the ref at entry 6's value, not stay at entry 5's value behind a watermark of 6.
func TestApplyAfterCrashWithHole(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ref5, ref6 string
	}{
		{"entries 5 and 6 on the same ref", "refs/heads/main", "refs/heads/main"},
		{"entries 5 and 6 on different refs", "refs/heads/x5", "refs/heads/x6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := store.NewMemStore()
			refs := []string{"refs/heads/b1", "refs/heads/b2", "refs/heads/b3", "refs/heads/b4", tc.ref5, tc.ref6}
			var shas []string
			for i, ref := range refs {
				packKey, sha, _ := commitPack(t, ms, fmt.Sprintf("entry %d", i+1))
				shas = append(shas, sha)
				mustAppend(t, ms, model.Entry{
					Seq: uint64(i + 1), PushID: fmt.Sprint(i + 1), PackKey: packKey,
					Updates: []model.RefUpdate{{Ref: ref, Old: model.ZeroOID, New: sha}},
				})
			}
			target := bareRepo(t)
			ns := openNodeState(t, target)
			if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
				t.Fatal(err)
			}
			// Markers are now 1-6. Drop 5 to make the hole: 1 2 3 4 6.
			if err := os.Remove(filepath.Join(target, "toyengine", "committed", "5")); err != nil {
				t.Fatal(err)
			}

			if err := replay.Apply(failAtStore{ms, 6}, target, ns, replay.Opts{}); err == nil {
				t.Fatal("expected the simulated crash")
			}
			if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
				t.Fatalf("restart: %v", err)
			}
			if got := refValue(t, target, tc.ref6); got != shas[5] {
				t.Fatalf("%s after restart: want entry 6's %s, got %q", tc.ref6, shas[5], got)
			}
		})
	}
}

// headHook runs a callback the first time Head is called, so a test can change the node state at
// a chosen point inside Apply.
type headHook struct {
	store.Store
	once func()
}

func (h *headHook) Head() (uint64, error) {
	if h.once != nil {
		f := h.once
		h.once = nil
		f()
	}
	return h.Store.Head()
}

// TestApplyMarkerWrittenWhileSyncing: the markers have a hole (1 2 3 4 6) because entry 5 is in
// flight on this node. While Apply runs, that push finishes and its hook writes marker 5. Apply then
// dies before it re-applies entry 6. After a restart the ref must still end at entry 6's value.
func TestApplyMarkerWrittenWhileSyncing(t *testing.T) {
	ms := store.NewMemStore()
	refs := []string{"refs/heads/b1", "refs/heads/b2", "refs/heads/b3", "refs/heads/b4", "refs/heads/main", "refs/heads/main"}
	var shas []string
	for i, ref := range refs {
		packKey, sha, _ := commitPack(t, ms, fmt.Sprintf("entry %d", i+1))
		shas = append(shas, sha)
		mustAppend(t, ms, model.Entry{
			Seq: uint64(i + 1), PushID: fmt.Sprint(i + 1), PackKey: packKey,
			Updates: []model.RefUpdate{{Ref: ref, Old: model.ZeroOID, New: sha}},
		})
	}
	target := bareRepo(t)
	ns := openNodeState(t, target)
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(target, "toyengine", "committed", "5")); err != nil {
		t.Fatal(err)
	}

	livePush := &headHook{Store: failAtStore{ms, 6}, once: func() {
		if err := ns.SetApplied(5); err != nil {
			t.Error(err)
		}
	}}
	// This run may succeed or hit the simulated crash, depending on where Apply starts.
	_ = replay.Apply(livePush, target, ns, replay.Opts{})
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if got := refValue(t, target, "refs/heads/main"); got != shas[5] {
		t.Fatalf("refs/heads/main after restart: want entry 6's %s, got %q", shas[5], got)
	}
}

// TestApplyFailsWhenNodeStateIsUnreadable: if the markers cannot be read, Apply must say so, even
// when the log has nothing to apply.
func TestApplyFailsWhenNodeStateIsUnreadable(t *testing.T) {
	target := bareRepo(t)
	ns := openNodeState(t, target)
	committed := filepath.Join(target, "toyengine", "committed")
	if err := os.Remove(committed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(committed, nil, 0o644); err != nil { // a file where the directory should be
		t.Fatal(err)
	}
	if err := replay.Apply(store.NewMemStore(), target, ns, replay.Opts{}); err == nil {
		t.Fatal("Apply returned nil although the markers are unreadable")
	}
}

// TestApplyErrorsWhenMarkersAreAheadOfTheLog: the repo claims entries the log does not have, for
// example the log was wiped but the repo kept its markers. Apply must say so, not report success.
func TestApplyErrorsWhenMarkersAreAheadOfTheLog(t *testing.T) {
	ms := store.NewMemStore()
	packKey, sha, refName := commitPack(t, ms, "init")
	mustAppend(t, ms, model.Entry{
		Seq: 1, PushID: "1", PackKey: packKey,
		Updates: []model.RefUpdate{{Ref: refName, Old: model.ZeroOID, New: sha}},
	})
	target := bareRepo(t)
	ns := openNodeState(t, target)
	for seq := uint64(1); seq <= 3; seq++ {
		if err := ns.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := replay.Apply(ms, target, ns, replay.Opts{}); err == nil {
		t.Fatal("Apply returned nil although the markers (3) are ahead of the log head (1)")
	}
}

// An entry with no pack and no updates is applied by recording it and nothing else.
func TestApplyEmptyEntryOnly(t *testing.T) {
	ms := store.NewMemStore()
	mustAppend(t, ms, model.Entry{Seq: 1, PushID: "create", Updates: []model.RefUpdate{}})
	target := bareRepo(t)
	ns := openNodeState(t, target)

	for run := 1; run <= 2; run++ {
		if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if w, _ := ns.Applied(); w != 1 {
			t.Fatalf("run %d: Applied = %d, want 1", run, w)
		}
		if refs := git(t, "--git-dir", target, "for-each-ref"); refs != "" {
			t.Fatalf("run %d: refs %q, want none", run, refs)
		}
	}
}

// A log of [empty entry, push] replays to the push's ref, and so does a node whose live push
// landed first, leaving a marker for entry 2 but none for entry 1.
func TestApplyEmptyEntryThenPush(t *testing.T) {
	for _, tc := range []struct {
		name       string
		liveMarker bool
	}{
		{"replayed from scratch", false},
		{"live push committed first (marker 2, no marker 1)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := store.NewMemStore()
			mustAppend(t, ms, model.Entry{Seq: 1, PushID: "create", Updates: []model.RefUpdate{}})
			packKey, sha, ref := commitPack(t, ms, "first push")
			mustAppend(t, ms, model.Entry{
				Seq: 2, PushID: "p1", PackKey: packKey,
				Updates: []model.RefUpdate{{Ref: ref, Old: model.ZeroOID, New: sha}},
			})
			target := bareRepo(t)
			ns := openNodeState(t, target)
			if tc.liveMarker {
				if err := ns.SetApplied(2); err != nil {
					t.Fatal(err)
				}
			}
			if err := replay.Apply(ms, target, ns, replay.Opts{}); err != nil {
				t.Fatal(err)
			}
			if got := refValue(t, target, ref); got != sha {
				t.Fatalf("%s = %q, want %s", ref, got, sha)
			}
			if w, _ := ns.Applied(); w != 2 {
				t.Fatalf("Applied = %d, want 2", w)
			}
		})
	}
}

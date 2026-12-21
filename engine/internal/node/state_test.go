package node_test

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"toyengine/internal/model"
	"toyengine/internal/node"
)

func TestPendingRoundTrip(t *testing.T) {
	s, err := node.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p, err := s.LoadPending("1"); err != nil || p != nil {
		t.Fatalf("want nil,nil got %v,%v", p, err)
	}
	in := node.Pending{Key: "1", Entry: model.Entry{PushID: "x", PackKey: "packs/a.pack",
		Updates: []model.RefUpdate{{Ref: "refs/heads/main", Old: model.ZeroOID, New: "n"}}}}
	if err := s.SavePending(in); err != nil {
		t.Fatal(err)
	}
	out, err := s.LoadPending("1")
	if err != nil || out == nil {
		t.Fatal(out, err)
	}
	if !reflect.DeepEqual(out.Entry, in.Entry) {
		t.Fatalf("got %+v want %+v", out.Entry, in.Entry)
	}
	if err := s.DeletePending("1"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePending("1"); err != nil {
		t.Fatalf("second delete should be fine: %v", err)
	}
	if p, _ := s.LoadPending("1"); p != nil {
		t.Fatal("still there")
	}
}

func TestApplied(t *testing.T) {
	s, _ := node.Open(t.TempDir())
	if n, err := s.Applied(); err != nil || n != 0 {
		t.Fatalf("got %d,%v", n, err)
	}
	for seq := uint64(1); seq <= 7; seq++ {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Applied(); err != nil || n != 7 {
		t.Fatalf("got %d,%v", n, err)
	}
}

// TestAppliedGap: if seq 3 is missing, Applied() must stop at 2 even though 4 is committed.
func TestAppliedGap(t *testing.T) {
	s, _ := node.Open(t.TempDir())
	for _, seq := range []uint64{1, 2, 4} {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Applied(); err != nil || n != 2 {
		t.Fatalf("want 2, got %d,%v", n, err)
	}
}

// TestAppliedFillsGap: once the missing seq is committed, Applied() advances past the gap.
func TestAppliedFillsGap(t *testing.T) {
	s, _ := node.Open(t.TempDir())
	for _, seq := range []uint64{1, 2, 4} {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetApplied(3); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Applied(); err != nil || n != 4 {
		t.Fatalf("want 4, got %d,%v", n, err)
	}
}

// TestAppliedOutOfOrder: commits arriving out of log order still produce the correct watermark.
func TestAppliedOutOfOrder(t *testing.T) {
	s, _ := node.Open(t.TempDir())
	for _, seq := range []uint64{4, 3, 1, 2} {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Applied(); err != nil || n != 4 {
		t.Fatalf("want 4, got %d,%v", n, err)
	}
}

// TestSetAppliedIdempotent: calling SetApplied with the same seq twice must not error.
func TestSetAppliedIdempotent(t *testing.T) {
	s, _ := node.Open(t.TempDir())
	for seq := uint64(1); seq <= 3; seq++ {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetApplied(3); err != nil {
		t.Fatalf("second SetApplied(3) should be fine: %v", err)
	}
	if n, err := s.Applied(); err != nil || n != 3 {
		t.Fatalf("want 3, got %d,%v", n, err)
	}
}

// A repo's state lives inside the repo directory, so it is deleted and copied together with the repo.
func TestOpenRepoKeepsStateInsideTheRepoDir(t *testing.T) {
	repo := t.TempDir()
	s, err := node.OpenRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"pending", "committed"} {
		if fi, err := os.Stat(filepath.Join(repo, "toyengine", sub)); err != nil || !fi.IsDir() {
			t.Fatalf("want directory %s/toyengine/%s: %v", repo, sub, err)
		}
	}
	if err := s.SetApplied(1); err != nil {
		t.Fatal(err)
	}
	// A second handle, and the plain Open used by replay on the same path, see the same marker.
	s2, err := node.OpenRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	s3, err := node.Open(filepath.Join(repo, "toyengine"))
	if err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]*node.State{"second OpenRepo": s2, "Open on <repo>/toyengine": s3} {
		if w, _ := h.Applied(); w != 1 {
			t.Fatalf("%s: Applied = %d; want 1", name, w)
		}
	}
}

// markerNames lists the files in <dir>/committed, sorted by name.
func markerNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "committed"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func TestTrimMarkersAboveGap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		markers   []uint64
		want      []string
		watermark uint64
	}{
		{"no markers", nil, nil, 0},
		{"no gap", []uint64{1, 2, 3}, []string{"1", "2", "3"}, 3},
		{"one gap", []uint64{1, 2, 3, 4, 6}, []string{"1", "2", "3", "4"}, 4},
		{"several gaps", []uint64{1, 2, 5, 6, 9}, []string{"1", "2"}, 2},
		{"gap at the start", []uint64{2, 3}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, _ := node.Open(dir)
			for _, seq := range tc.markers {
				if err := s.SetApplied(seq); err != nil {
					t.Fatal(err)
				}
			}
			for call := 1; call <= 2; call++ { // the second call must change nothing
				w, err := s.TrimMarkersAboveGap()
				if err != nil {
					t.Fatal(err)
				}
				if w != tc.watermark {
					t.Fatalf("returned watermark on call %d: want %d, got %d", call, tc.watermark, w)
				}
				if got := markerNames(t, dir); !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("markers after trim call %d: want %v, got %v", call, tc.want, got)
				}
			}
			if w, err := s.Applied(); err != nil || w != tc.watermark {
				t.Fatalf("watermark: want %d, got %d,%v", tc.watermark, w, err)
			}
		})
	}
}

// Files in committed/ that are not marker numbers are not ours to delete.
func TestTrimMarkersAboveGapKeepsOtherFiles(t *testing.T) {
	dir := t.TempDir()
	s, _ := node.Open(dir)
	for _, seq := range []uint64{1, 3} {
		if err := s.SetApplied(seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "committed", ".tmp-x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := s.TrimMarkersAboveGap()
	if err != nil || w != 1 {
		t.Fatalf("want watermark 1, got %d,%v", w, err)
	}
	if got, want := markerNames(t, dir), []string{".tmp-x", "1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("want %v, got %v", want, got)
	}
}

func TestTrimMarkersAboveGapWithoutCommittedDir(t *testing.T) {
	dir := t.TempDir()
	s, _ := node.Open(dir)
	if err := os.RemoveAll(filepath.Join(dir, "committed")); err != nil {
		t.Fatal(err)
	}
	if w, err := s.TrimMarkersAboveGap(); err != nil || w != 0 {
		t.Fatalf("want watermark 0 and no error, got %d,%v", w, err)
	}
}

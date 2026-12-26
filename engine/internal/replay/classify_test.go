package replay

import (
	"testing"

	"toyengine/internal/model"
)

// TestClassify walks the three questions in order: does the ref already have the new value, is it
// at the old value, or is it anywhere else.
func TestClassify(t *testing.T) {
	zero := model.ZeroOID
	for _, tc := range []struct {
		name          string
		cur, old, new string
		want          string
	}{
		{"the ref already has the new value", "B", "A", "B", actionSkip},
		{"the ref is at the old value", "A", "A", "B", actionWrite},
		{"the ref is somewhere else", "C", "A", "B", actionOther},
		{"an update that changes nothing, and the ref is there", "A", "A", "A", actionSkip},
		{"an update that changes nothing, and the ref is elsewhere", "C", "A", "A", actionOther},
		{"a create, and the ref is absent", zero, zero, "B", actionWrite},
		{"a create, and the ref already has the value", "B", zero, "B", actionSkip},
		{"a delete, and the ref is at the old value", "A", "A", zero, actionWrite},
		{"a delete, and the ref is already absent", zero, "A", zero, actionSkip},
		{"a delete, and the ref is somewhere else", "C", "A", zero, actionOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.cur, tc.old, tc.new); got != tc.want {
				t.Fatalf("classify(cur=%s, old=%s, new=%s) = %q, want %q", tc.cur, tc.old, tc.new, got, tc.want)
			}
		})
	}
}

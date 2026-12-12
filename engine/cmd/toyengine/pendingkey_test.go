package main

import (
	"errors"
	"testing"
)

// Fields 3..21 of /proc/<pid>/stat (state ... itrealvalue): 19 fields that pendingKey must skip.
const statFields3to21 = "S 1 746 746 0 -1 4194560 120 0 0 0 1 2 0 0 20 0 1 0"

// statLine builds a stat line: pid, (name), fields 3..21, the start time (field 22), then a few more fields.
func statLine(pid, name, start string) string {
	return pid + " (" + name + ") " + statFields3to21 + " " + start + " 12345678 4096 18446744073709551615\n"
}

// readerOf returns a reader that serves one fixed file.
func readerOf(content string) func(string) ([]byte, error) {
	return func(string) ([]byte, error) { return []byte(content), nil }
}

func TestPendingKeyNormalLine(t *testing.T) {
	var gotPath string
	read := func(path string) ([]byte, error) {
		gotPath = path
		return []byte(statLine("746", "git-receive-pac", "89535022")), nil
	}
	got, err := pendingKey(746, read)
	if err != nil {
		t.Fatal(err)
	}
	if want := "746-89535022"; got != want {
		t.Fatalf("got %q; want %q", got, want)
	}
	if want := "/proc/746/stat"; gotPath != want {
		t.Fatalf("read %q; want %q", gotPath, want)
	}
}

// The process name is free text: spaces and ')' inside it must not shift the fields.
func TestPendingKeyNameWithSpacesAndParens(t *testing.T) {
	for _, name := range []string{"git receive-pack", "a) S 1 (b"} {
		got, err := pendingKey(746, readerOf(statLine("746", name, "89535022")))
		if err != nil {
			t.Fatalf("name %q: %v", name, err)
		}
		if want := "746-89535022"; got != want {
			t.Fatalf("name %q: got %q; want %q", name, got, want)
		}
	}
}

func TestPendingKeyBadInput(t *testing.T) {
	cases := map[string]string{
		"no ')' at all":          "746 git S 1 746 746 0 -1 4194560 120 0 0 0 1 2 0 0 20 0 1 0 89535022 1\n",
		"short line":             "746 (git) S 1 746 746 0 -1\n",
		"ends right after ')'":   "746 (git)",                           // no trailing newline: slicing past the end would panic
		"one field too short":    "746 (git) " + statFields3to21 + "\n", // ends at field 21, start time missing
		"non-numeric start time": statLine("746", "git", "89x35022"),
		"plus sign start time":   statLine("746", "git", "+5"),
	}
	for label, content := range cases {
		got, err := pendingKey(746, readerOf(content))
		if err == nil {
			t.Errorf("%s: want an error, got key %q", label, got)
		}
		if got != "" {
			t.Errorf("%s: on error the key must be empty, got %q", label, got)
		}
	}
}

func TestPendingKeyReaderError(t *testing.T) {
	boom := errors.New("no such process")
	got, err := pendingKey(746, func(string) ([]byte, error) { return nil, boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v; want it to wrap %v", err, boom)
	}
	if got != "" {
		t.Fatalf("on error the key must be empty, got %q", got)
	}
}

// Every hook of one push reads the same process, so it gets the same key. A recycled pid has a
// different start time and must get a different key.
func TestPendingKeyFollowsStartTime(t *testing.T) {
	a1, errA1 := pendingKey(746, readerOf(statLine("746", "git", "89535022")))
	a2, errA2 := pendingKey(746, readerOf(statLine("746", "git", "89535022")))
	b, errB := pendingKey(746, readerOf(statLine("746", "git", "89535023")))
	if errA1 != nil || errA2 != nil || errB != nil {
		t.Fatal(errA1, errA2, errB)
	}
	if a1 != a2 {
		t.Fatalf("same input gave %q and %q", a1, a2)
	}
	if a1 == b {
		t.Fatalf("different start times gave the same key %q", a1)
	}
}

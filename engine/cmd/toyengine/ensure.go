package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"toyengine/internal/store"
)

// ensureResult says what ensureRepo found or did. The zero value is not a valid answer.
type ensureResult int

const (
	ensurePresent  ensureResult = iota + 1 // the directory was already there
	ensureBuilt                            // this call built it, from a log that exists
	ensureNotFound                         // no directory and no log entry: there is no such repo
)

// ensureRepo makes sure the bare repo directory dir exists, building it when its log (st) has an entry.
// dir is <GIT_PROJECT_ROOT>/<name>.git. It builds an empty bare repo and nothing more: it never creates a
// repo that is not in the log, and it does not replay (sync does).
func ensureRepo(st store.Store, dir string) (ensureResult, error) {
	// Check if the repo is present in the current node
	_, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err == nil {
		return ensurePresent, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("filesystem error: %w", err)
	}

	// Check if the repo is present in the store
	head, err := st.Head()
	if err != nil {
		return 0, fmt.Errorf("read log head: %w", err)
	}
	if head == 0 {
		return ensureNotFound, nil
	}

	// Create temp dir for the new repo in same folder
	name := strings.TrimSuffix(filepath.Base(dir), ".git")
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "."+name+"tmp-")
	if err != nil {
		return 0, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	os.Chmod(tmp, 0o755)

	// Build the bare repo
	cmd := exec.Command("git", "init", "-q", "--bare", "--initial-branch=main", tmp)
	cmd.Env = append(os.Environ(), "TOY_REPLAY=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("git init: %w\n%s", err, out)
	}

	err = os.Rename(tmp, dir)
	if err == nil {
		return ensureBuilt, nil
	}
	// The rename failed. If dir/HEAD exists now, another request would have built the repo first
	// The deferred RemoveAll above deletes my temporary directory in both cases.
	if _, statErr := os.Stat(filepath.Join(dir, "HEAD")); statErr == nil {
		return ensurePresent, nil
	}
	return 0, fmt.Errorf("rename temp dir into place: %w", err)
}

// runEnsure is the command: toyengine ensure <repo>. It builds this node's empty directory for a repo that
// has a log (never creates a repo not in log). The gate runs it before sync.
// Exit codes: 0 present or built, 1 failed, 2 bad usage, bad name or run as root, 3 not found.
func runEnsure(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: toyengine ensure <repo>")
		return 2
	}
	// Like sync, run it as www-data: as root the new directory would belong to root and the hooks could not write to it.
	if geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "toyengine: ensure must not run as root (docker compose exec -u www-data)")
		return 2
	}
	name, err := parseRepoName(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine:", err)
		return 2
	}
	// repoDir gets the raw argument, not name, so the .git suffix is dropped exactly once, as in sync.
	dir, err := repoDir(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: ensure failed:", err)
		return 1
	}
	st, err := openStoreReadOnly(name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: ensure failed:", err)
		return 1
	}

	result, err := ensureRepo(st, dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: ensure failed:", err)
		return 1
	}
	switch result {
	case ensureNotFound:
		fmt.Fprintf(os.Stderr, "toyengine: repo %q not found (it has no log entry)\n", name)
		return 3
	case ensureBuilt:
		fmt.Printf("built %s\n", name)
		return 0
	case ensurePresent:
		fmt.Printf("present %s\n", name)
		return 0
	}
	fmt.Fprintf(os.Stderr, "toyengine: ensure failed: unexpected result %d\n", result)
	return 1
}

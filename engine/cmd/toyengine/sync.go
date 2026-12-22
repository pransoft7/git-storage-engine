package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"toyengine/internal/node"
	"toyengine/internal/replay"
)

var errBadName = errors.New("invalid repo name")

// parseRepoName turns a repo name given on the command line into the repo's name: it rejects an
// empty name, a name with "/" or "\", and a leading ".", and drops a trailing ".git".
// The name is the log's prefix in the store, so every command must apply this same rule.
func parseRepoName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("%w: %q", errBadName, name)
	}
	return strings.TrimSuffix(name, ".git"), nil
}

// repoDir returns the path of the bare repo called name: <GIT_PROJECT_ROOT>/<name>.git.
// It fails when GIT_PROJECT_ROOT is unset or empty, or when name is not a plain repo name.
// It does not check that the directory exists.
func repoDir(name string) (string, error) {
	projRoot := os.Getenv("GIT_PROJECT_ROOT")
	if projRoot == "" {
		return "", errors.New("GIT_PROJECT_ROOT is unset or empty")
	}
	name, err := parseRepoName(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(projRoot, name+".git"), nil
}

// geteuid is a variable so tests can pretend to be root or not.
var geteuid = os.Geteuid

// runSync catches the live repo <GIT_PROJECT_ROOT>/<repo>.git up to the head of its log.
// Exit codes: 0 done, 1 sync failed, 2 bad usage, bad name or run as root, 3 repo not found.
func runSync(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: toyengine sync <repo>")
		return 2
	}
	// As root, sync would create state directories the hooks (www-data) cannot write to.
	if geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "toyengine: sync must not run as root (docker compose exec -u www-data)")
		return 2
	}
	dir, err := repoDir(args[0])
	if errors.Is(err, errBadName) {
		fmt.Fprintln(os.Stderr, "toyengine:", err)
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}
	// The repo name is the directory name without .git, the same rule the hooks use.
	name := strings.TrimSuffix(filepath.Base(dir), ".git")

	_, err = os.Stat(filepath.Join(dir, "HEAD"))
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "toyengine: repo %q not found under %s\n", name, filepath.Dir(dir))
		return 3
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}

	st, err := openStoreReadOnly(name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}
	ns, err := node.OpenRepo(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}
	if err := replay.Apply(st, dir, ns, replay.Opts{}); err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}
	w, err := ns.Applied()
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: sync failed:", err)
		return 1
	}
	fmt.Printf("synced %s through seq %d\n", name, w)
	return 0
}

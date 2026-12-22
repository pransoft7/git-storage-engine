package main

import (
	"errors"
	"fmt"
	"os"

	"toyengine/internal/model"
	"toyengine/internal/store"
)

// createRepo claims slot 1 of st's log for a new, empty repo.
// It returns created=true when this call wrote slot 1, and created=false (with a nil error) when the
// log was already started, whether by an earlier create or by a push.
func createRepo(st store.Store, pushID string) (created bool, err error) {
	if pushID == "" {
		return false, errors.New("empty pushID")
	}

	firstEntry := model.Entry{
		Seq:     1,
		PushID:  pushID,
		Updates: make([]model.RefUpdate, 0),
	}

	entryAdded, err := st.TryAppend(firstEntry)
	if err != nil {
		return false, fmt.Errorf("claim slot 1: %w", err)
	}
	if !entryAdded {
		return false, nil
	}

	return true, nil
}

// runCreate is the command: toyengine create <repo>. It starts the log of a new, empty repo and only
// talks to the store, so it is run once, on any node, never per node.
// Exit codes: 0 created, 1 failed, 2 bad usage, bad name or run as root, 3 the repo already exists.
func runCreate(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: toyengine create <repo>")
		return 2
	}
	// Like every engine command, run it as www-data: with the localdir backend, root would create
	// store directories the hooks cannot write to.
	if geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "toyengine: create must not run as root (docker compose exec -u www-data)")
		return 2
	}
	name, err := parseRepoName(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine:", err)
		return 2
	}

	st, err := openStore(name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: create failed:", err)
		return 1
	}
	created, err := createRepo(st, newPushID())
	if err != nil {
		fmt.Fprintln(os.Stderr, "toyengine: create failed:", err)
		fmt.Fprintln(os.Stderr, "toyengine: the outcome may be unknown. Run create again: it says \"already exists\" if the repo was created.")
		return 1
	}
	if !created {
		fmt.Fprintf(os.Stderr, "toyengine: repo %q already exists\n", name)
		return 3
	}
	fmt.Printf("created %s\n", name)
	return 0
}

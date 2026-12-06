package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

var (
	t0       = time.Date(2026, 11, 2, 17, 15, 30, 0, time.UTC)
	idShape  = regexp.MustCompile(`^[A-Za-z0-9._-]+-\d{8}T\d{6}Z-[0-9a-f]{16}$`)
	oneRand  = [8]byte{0x9f, 0x3a, 0x1c, 0x27, 0xb0, 0xde, 0x4a, 0x55}
	zeroRand = [8]byte{}
)

func TestMakePushIDShape(t *testing.T) {
	got := makePushID("git-1", t0, oneRand)
	if want := "git-1-20261102T171530Z-9f3a1c27b0de4a55"; got != want {
		t.Fatalf("got %q; want %q", got, want)
	}
	if !idShape.MatchString(got) {
		t.Fatalf("%q does not match %s", got, idShape)
	}
}

// same node, same instant, still all different
func TestNewPushIDIsUniqueEvenWithinOneSecond(t *testing.T) {
	t.Setenv("ENGINE_NODE_ID", "git-1")
	seen := map[string]bool{}
	for i := 0; i < 10000; i++ {
		id := newPushID()
		if !idShape.MatchString(id) {
			t.Fatalf("id %q has the wrong shape", id)
		}
		if seen[id] {
			t.Fatalf("id %q was generated twice", id)
		}
		seen[id] = true
	}
}

func TestMakePushIDDifferentNodesDiffer(t *testing.T) {
	a := makePushID("git-1", t0, zeroRand)
	b := makePushID("git-2", t0, zeroRand)
	if a == b || !strings.HasPrefix(a, "git-1-") || !strings.HasPrefix(b, "git-2-") {
		t.Fatalf("ids %q and %q should differ in their node prefix", a, b)
	}
}

// ids end up in file names and log lines, so odd characters in the node name get replaced
func TestMakePushIDSanitizesTheNodeName(t *testing.T) {
	for _, node := range []string{"my host/../x", "ünï", "a b\tc\n", "", "///"} {
		id := makePushID(node, t0, oneRand)
		if !idShape.MatchString(id) {
			t.Errorf("node %q gave %q, which does not match %s", node, id, idShape)
		}
		if strings.Contains(id, "/") || strings.Contains(id, " ") {
			t.Errorf("node %q gave %q with a forbidden character", node, id)
		}
	}
}

func TestNodeIDEnvOverridesHostname(t *testing.T) {
	t.Setenv("ENGINE_NODE_ID", "git-7")
	if got := nodeID(); got != "git-7" {
		t.Fatalf("nodeID = %q; want git-7", got)
	}
}

func TestNodeIDDefaultsToHostname(t *testing.T) {
	t.Setenv("ENGINE_NODE_ID", "")
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Skip("no hostname on this machine")
	}
	if got := nodeID(); got != host {
		t.Fatalf("nodeID = %q; want the hostname %q", got, host)
	}
}

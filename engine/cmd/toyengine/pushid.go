package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"
)

// node part of the push id: ENGINE_NODE_ID or the hostname
func nodeID() string {
	if id := os.Getenv("ENGINE_NODE_ID"); id != "" {
		return id
	}
	host, _ := os.Hostname()
	return host
}

// unique id for a log entry, across nodes and restarts
func newPushID() string {
	var r [8]byte
	rand.Read(r[:]) // Go 1.24+: never returns an error
	return makePushID(nodeID(), time.Now(), r)
}

// <node>-<UTC time>-<16 hex>. The time is just for reading, the random part makes it unique.
// Anything outside A-Za-z0-9._- in node becomes "-".
func makePushID(node string, now time.Time, random [8]byte) string {
	node = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			return r
		}
		return '-'
	}, node)
	if node == "" {
		node = "node"
	}
	return fmt.Sprintf("%s-%s-%s", node, now.UTC().Format("20060102T150405Z"), hex.EncodeToString(random[:]))
}

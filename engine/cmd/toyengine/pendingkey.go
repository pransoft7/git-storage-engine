package main

import (
	"fmt"
	"os"
	"strings"
)

// Get the start time of the parent process from /proc/ppid/stat
// The 22nd index of the contents of this file contains the start time according to man proc. Also the 2nd index - name can contain space in between but ends with a closing paranthesis which is used as identifier to jump to 3rd index and fetch 19th from it.
func pendingKey(ppid int, read func(string) ([]byte, error)) (string, error) {
	path := fmt.Sprintf("/proc/%d/stat", ppid)

	data, err := read(path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}

	text := string(data)
	index := strings.LastIndex(text, ")") + 1
	if index == 0 {
		return "", fmt.Errorf("%s: no ')' in stat line", path)
	}
	wordlist := strings.Fields(text[index:])
	if len(wordlist) < 20 {
		return "", fmt.Errorf("%s: only %d fields after the name, need at least 20", path, len(wordlist))
	}

	start := wordlist[19]
	for _, c := range start {
		if c < '0' || c > '9' {
			return "", fmt.Errorf("%s: start time %q is not a number", path, start)
		}
	}

	return fmt.Sprintf("%d-%s", ppid, start), nil
}

func parentPendingKey() (string, error) {
	return pendingKey(os.Getppid(), os.ReadFile)
}

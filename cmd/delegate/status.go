package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/afplana/delegate/internal/fan"
	"github.com/afplana/delegate/internal/history"
)

// runIDSuffix is the tail of a group dir name: the first run's id. Ids from
// before 32-bit suffixes have 4 hex chars; new ones have 8.
var runIDSuffix = regexp.MustCompile(`^\d{8}-\d{6}-(?:[0-9a-f]{4}|[0-9a-f]{8})$`)

// runStatus implements `delegate status <run-id|group>`: print a stored
// result on one line.
func runStatus(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: delegate status <run-id|group>")
		return 2
	}
	id := args[0]
	state, err := stateDir()
	if err != nil {
		fmt.Fprintf(stderr, "delegate: %v\n", err)
		return 1
	}
	if history.ValidRunID(id) {
		if data, err := os.ReadFile(filepath.Join(state, "runs", id, "result.json")); err == nil { //nolint:gosec // G703: id is checked by history.ValidRunID above
			fmt.Fprintln(stdout, strings.TrimSpace(string(data)))
			return 0
		}
	}
	if fan.ValidGroup(id) {
		if path, ok := newestGroupFile(filepath.Join(state, "groups"), id); ok {
			if data, err := os.ReadFile(path); err == nil {
				fmt.Fprintln(stdout, strings.TrimSpace(string(data)))
				return 0
			}
		}
	}
	fmt.Fprintf(stderr, "delegate: no run or group %q\n", id)
	return 1
}

// newestGroupFile finds the group.json of the newest fan of group. Dir names
// are <group>-<run id>, and run ids sort by time.
func newestGroupFile(groupsDir, group string) (string, bool) {
	entries, err := os.ReadDir(groupsDir)
	if err != nil {
		return "", false
	}
	var ids []string
	for _, e := range entries {
		if id, ok := strings.CutPrefix(e.Name(), group+"-"); ok && runIDSuffix.MatchString(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", false
	}
	return filepath.Join(groupsDir, group+"-"+slices.Max(ids), groupFileName), true
}

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// hostJournalGuardEnv marks a test process whose PATH already starts with the
// recording journalctl, so the child processes these tests start (the test
// binary run again as the CLI) record into the same file and do not put a
// second stand-in in front of it.
const hostJournalGuardEnv = "GPUWORKS_TEST_JOURNALCTL_RECORD"

// guardHostJournal keeps this package's tests off the test machine's
// journal. The entry point builds a real node's agent, which follows the
// journal with journalctl once a server has registered it and saves a
// position file into its state directory as it stops; the guard that reads
// agent constructions (internal/agent/app, hermetic_agents_test.go) leaves
// the entry point out. So the tests run with a journalctl first on PATH
// that only records how it was called, and the package fails when it was
// called at all: a test that lets run register sets
// GPUWORKS_FAKE_RUNTIME_RECORD, which makes it a process-test agent that
// follows nothing.
//
// The returned function reports the calls and turns a passing exit code
// into a failing one. A test that replaces PATH altogether is outside the
// stand-in, and with it outside any journalctl it did not put there itself.
// standInLeadsPath reports whether record is the record of a stand-in that
// is first on PATH. The variable alone is not taken for it: exported by a
// shell or a CI job, it would switch the guard off without a word.
func standInLeadsPath(record string) bool {
	if record == "" {
		return false
	}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if len(dirs) == 0 || dirs[0] != filepath.Dir(record) {
		return false
	}
	_, err := os.Stat(filepath.Join(dirs[0], "journalctl"))
	return err == nil
}

func guardHostJournal() (check func(code int) int, err error) {
	if standInLeadsPath(os.Getenv(hostJournalGuardEnv)) {
		return func(code int) int { return code }, nil
	}
	dir, err := os.MkdirTemp("", "gpuworks-agent-journalctl-")
	if err != nil {
		return nil, err
	}
	record := filepath.Join(dir, "calls")
	// The record's path is written into the script: a child started with a
	// filtered environment still records.
	script := "#!/bin/sh\necho \"journalctl $* (pid $$, parent $PPID, in $PWD)\" >> '" + record + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		return nil, err
	}
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH")); err != nil {
		return nil, err
	}
	if err := os.Setenv(hostJournalGuardEnv, record); err != nil {
		return nil, err
	}
	return func(code int) int {
		defer os.RemoveAll(dir)
		calls, err := os.ReadFile(record)
		if os.IsNotExist(err) {
			return code
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "host journal guard: read %s: %v\n", record, err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "FAIL: a test of cmd/gpuworks-agent started the node log follower of a real node (%d journalctl call(s)):\n%s"+
			"A test that lets run register with a server must set GPUWORKS_FAKE_RUNTIME_RECORD for that agent, so it follows no journal.\n",
			strings.Count(string(calls), "\n"), calls)
		if code == 0 {
			return 1
		}
		return code
	}, nil
}

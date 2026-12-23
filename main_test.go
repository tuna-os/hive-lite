package main

import (
	"os"
	"strconv"
	"testing"
)

// TestMain turns off fsync for the suite's throwaway databases and git
// repositories. Each SQLite commit and each pack git writes was otherwise
// flushed to disk, and on a busy CI node those flushes took most of the
// suite's time (25+ minutes under -race, 2026-12-21).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == netnsListenCmd { // a private run starts its own binary
		main()
		return
	}
	storePragmas += "&_pragma=synchronous(OFF)"
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	os.Setenv("GIT_CONFIG_KEY_"+strconv.Itoa(n), "core.fsync")
	os.Setenv("GIT_CONFIG_VALUE_"+strconv.Itoa(n), "none")
	os.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(n+1))
	os.Exit(m.Run())
}

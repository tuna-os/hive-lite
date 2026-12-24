package main

import (
	"os"
	"strconv"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == netnsListenCmd {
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

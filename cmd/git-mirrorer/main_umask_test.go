package main

import (
	"os"
	"testing"

	"github.com/zekihan/git-mirrorer/internal/testutil"
)

func TestMain(m *testing.M) {
	if os.Getenv("MIRROR_CLI_HELPER") == "1" {
		// The helper process must inherit the caller's umask to exercise mainWithSignals.
		os.Exit(m.Run())
	}
	testutil.Main(m)
}

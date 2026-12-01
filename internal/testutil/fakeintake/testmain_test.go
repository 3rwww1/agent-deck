package fakeintake_test

import (
	"os"
	"testing"

	"github.com/asheshgoplani/agent-deck/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(runTestMain(m))
}

// os.Exit skips defers, so the cleanups run in here.
func runTestMain(m *testing.M) int {
	testutil.PinGoCaches()
	cleanupHome := testutil.IsolateHome()
	defer cleanupHome()
	cleanupTmux := testutil.IsolateTmuxSocket()
	defer cleanupTmux()
	os.Unsetenv("AGENTDECK_INSTANCE_ID")
	return m.Run()
}

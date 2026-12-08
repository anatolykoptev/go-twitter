package twitter

import (
	"fmt"
	"os"
	"testing"

	"github.com/anatolykoptev/go-twitter/internal/queryid"
)

// TestMain keeps the process-wide queryId refresher OFF for the whole test
// binary: most tests build authenticated clients whose first request would
// otherwise start a background refresh against the real x.com. The refresh's
// own tests install an enabled refresher with useQIDRefresher.
//
// It also points HOME at a throwaway directory for the whole run so tests that
// build a FileSessionStore never write session files into the developer's real
// ~/.go-twitter (Closes #206).
func TestMain(m *testing.M) {
	processQIDPtr.Store(newQIDRefresher(queryid.Config{Disabled: true}))
	dir, err := os.MkdirTemp("", "go-twitter-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create throwaway home: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("HOME", dir)
	rc := m.Run()
	os.RemoveAll(dir) // os.Exit skips defers
	os.Exit(rc)
}

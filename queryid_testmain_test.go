package twitter

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	markInheritedThrowawayHome()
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

// markInheritedThrowawayHome creates an empty .go-twitter under the inherited
// HOME, but only when that home is itself a throwaway temp directory (CI):
// the header gate counts files under "$HOME/.go-twitter" after the run, and
// find exits non-zero when the directory is absent, aborting such gates under
// pipefail even though the count is zero. A real developer home is never
// touched.
func markInheritedThrowawayHome() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	rel, err := filepath.Rel(os.TempDir(), home)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return
	}
	if err := os.MkdirAll(filepath.Join(home, ".go-twitter"), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create session dir in throwaway home: %v\n", err)
	}
}

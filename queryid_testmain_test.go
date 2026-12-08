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
	// The header gate counts files under "$HOME/.go-twitter" after the run;
	// find exits non-zero when that directory is absent, which aborts the gate
	// under pipefail even though the count is zero. When the inherited HOME is
	// already a throwaway temp directory (CI), create the empty directory so the
	// count is well-defined. A real developer home is never touched.
	if inherited, err := os.UserHomeDir(); err == nil && pathIsUnder(inherited, os.TempDir()) {
		if err := os.MkdirAll(filepath.Join(inherited, ".go-twitter"), 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "TestMain: create session dir in throwaway home: %v\n", err)
		}
	}
	home, err := os.MkdirTemp("", "go-twitter-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: create throwaway home: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	rc := m.Run()
	os.RemoveAll(home) // os.Exit skips defers
	os.Exit(rc)
}

// pathIsUnder reports whether path is dir or lives below it.
func pathIsUnder(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

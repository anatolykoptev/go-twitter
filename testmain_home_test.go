package twitter

// Mutation: deleting the HOME override from TestMain fails this by assertion
// and the session files land in the real home again.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTestMainSandboxesHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	tmp := os.TempDir()
	rel, err := filepath.Rel(tmp, home)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		t.Fatalf("HOME %q is not under temp dir %q", home, tmp)
	}
	dir := (&FileSessionStore{}).dir()
	if !strings.HasPrefix(dir, home+string(os.PathSeparator)) {
		t.Fatalf("session dir %q is not under sandboxed home %q", dir, home)
	}
}

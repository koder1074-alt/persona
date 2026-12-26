package herdr

import (
	"slices"
	"testing"
)

// The herdr server's login shell starts from the system's directories with the tool directories after them, and
// still nothing of the node's own PATH.
func TestHerdrServerEnvHasToolDirs(t *testing.T) {
	environ := []string{"HOME=/Users/me", "PATH=/Users/me/.persona/bin:/usr/bin"}
	got := ServerEnv(environ, "/bin/zsh", []string{"/opt/tools/bin", "/Users/me/.local/share/mise/shims"})
	if !slices.Contains(got, "PATH=/usr/bin:/bin:/usr/sbin:/sbin:/opt/tools/bin:/Users/me/.local/share/mise/shims") {
		t.Fatalf("env %q", got)
	}
}

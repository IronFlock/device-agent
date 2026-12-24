//go:build !windows

package system

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Reading a named pipe nobody writes to never returns, and the zone is read
// while an app starts.
func TestTimeZoneDoesNotWaitForAPipe(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	pipe := filepath.Join(root, "etc", "timezone")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Fatal(err)
	}

	zone := make(chan string, 1)
	go func() { zone <- timeZoneBelow(root) }()
	select {
	case got := <-zone:
		if got != "" {
			t.Errorf("got %q from a pipe", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pipe was read")
	}
}

func TestTimeZoneIgnoresAnOversizedFile(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Trimmed as a whole this is a valid name; only a bounded read refuses it.
	content := strings.Repeat("\n", 1<<16) + "Europe/Berlin\n"
	if err := os.WriteFile(filepath.Join(root, "etc", "timezone"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := timeZoneBelow(root); got != "" {
		t.Errorf("got %q", got)
	}
}

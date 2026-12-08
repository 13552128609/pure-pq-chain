package node

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// shortDir returns a temp dir whose socket paths stay under the 100-byte limit.
func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("", "ipc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestClearStaleSocket(t *testing.T) {
	d := shortDir(t)

	// Missing path: nothing to do.
	if err := clearStaleSocket(filepath.Join(d, "none.ipc")); err != nil {
		t.Fatal(err)
	}

	// A regular file is never deleted.
	file := filepath.Join(d, "file.ipc")
	os.WriteFile(file, []byte("keep me"), 0o600)
	if err := clearStaleSocket(file); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("regular file: %v", err)
	}
	if b, _ := os.ReadFile(file); string(b) != "keep me" {
		t.Fatal("regular file was modified or deleted")
	}

	// A directory is never deleted either.
	dir := filepath.Join(d, "dir.ipc")
	os.Mkdir(dir, 0o700)
	if err := clearStaleSocket(dir); err == nil {
		t.Fatal("directory accepted")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("directory was deleted")
	}

	// A live socket is in use.
	live := filepath.Join(d, "live.ipc")
	ln, err := net.Listen("unix", live)
	if err != nil {
		t.Fatal(err)
	}
	if err := clearStaleSocket(live); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("live socket: %v", err)
	}

	// A stale socket (listener gone, file left behind) is removed.
	stale := filepath.Join(d, "stale.ipc")
	sl, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	sl.(*net.UnixListener).SetUnlinkOnClose(false)
	sl.Close()
	if err := clearStaleSocket(stale); err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("stale socket not removed")
	}
	ln.Close()
}

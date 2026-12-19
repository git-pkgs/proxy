//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package cli

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// bindSocket listens on the Unix socket at path, first removing a socket file
// left there by a process that has exited.
func bindSocket(path string) (net.Listener, error) {
	// Serialize the stale socket check and bind across simultaneous starts.
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if !errors.Is(err, syscall.EADDRINUSE) {
		return ln, err
	}
	old, statErr := os.Lstat(path)
	if statErr != nil || old.Mode()&os.ModeSocket == 0 {
		return nil, err
	}
	conn, dialErr := net.DialTimeout("unix", path, time.Second)
	if dialErr == nil {
		_ = conn.Close()
		return nil, err
	}
	if !errors.Is(dialErr, syscall.ECONNREFUSED) {
		return nil, err
	}
	current, statErr := os.Lstat(path)
	if statErr != nil || !os.SameFile(old, current) {
		return nil, err
	}
	if err := os.Remove(path); err != nil {
		return nil, err
	}
	return net.Listen("unix", path)
}

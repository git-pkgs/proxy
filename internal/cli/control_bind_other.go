//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package cli

import "net"

func bindControl(path string) (net.Listener, error) { return net.Listen("unix", path) }

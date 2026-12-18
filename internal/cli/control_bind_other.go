//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package cli

import "net"

func bindSocket(path string) (net.Listener, error) { return net.Listen("unix", path) }

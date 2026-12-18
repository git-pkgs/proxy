package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// DefaultBaseURL is the base_url used when none is configured.
const DefaultBaseURL = "http://localhost:8080"

// defaultListenMode lets the proxy's group connect to its listen socket, so a
// reverse proxy running as another user can be let in through the group.
const defaultListenMode os.FileMode = 0o660

// UnixSocket returns the socket path when listen names a Unix socket, written
// as "unix:/path/to/proxy.sock".
func (c *Config) UnixSocket() (string, bool) {
	return strings.CutPrefix(c.Listen, "unix:")
}

// ListenAddress returns where the proxy listens, as status output shows it:
// the socket path for a Unix socket, otherwise the listen address.
func (c *Config) ListenAddress() string {
	if path, ok := c.UnixSocket(); ok {
		return path
	}
	return c.Listen
}

// SocketMode returns the permissions for the listen socket: listen_mode, or
// 0660 when it is unset.
func (c *Config) SocketMode() os.FileMode {
	mode, err := parseListenMode(c.ListenMode)
	if err != nil {
		return defaultListenMode
	}
	return mode
}

func parseListenMode(value string) (os.FileMode, error) {
	if value == "" {
		return defaultListenMode, nil
	}
	mode, err := strconv.ParseUint(value, 8, 32)
	if err != nil || mode > 0o777 {
		return 0, fmt.Errorf("invalid listen_mode %q: must be octal permissions such as 0660", value)
	}
	return os.FileMode(mode), nil
}

func (c *Config) validateListen() error {
	if c.Listen == "" {
		return errors.New("listen address is required")
	}
	if _, err := parseListenMode(c.ListenMode); err != nil {
		return err
	}
	path, ok := c.UnixSocket()
	if !ok {
		return nil
	}
	if path == "" || strings.HasPrefix(path, "@") {
		return fmt.Errorf("invalid listen %q: a Unix socket needs a filesystem path, such as unix:/run/proxy/proxy.sock", c.Listen)
	}
	if c.BaseURL == DefaultBaseURL {
		return fmt.Errorf("base_url must be changed from the default %s when listening on a Unix socket: set it to the URL clients reach the proxy at", DefaultBaseURL)
	}
	return nil
}

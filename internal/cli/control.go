package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/server"
)

const controlTimeout = 2 * time.Minute

type controlReply struct {
	Message string
	Error   string
}

func controlFlag(cmd *cobra.Command, path *string) {
	cmd.Flags().StringVar(path, "control-socket", os.Getenv("PROXY_CONTROL_SOCKET"), "Unix socket for local configuration commands (PROXY_CONTROL_SOCKET)")
}

func newControlCmd(name, short string) *cobra.Command {
	var path string
	cmd := &cobra.Command{Use: name, Short: short, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if path == "" {
				return errors.New("set --control-socket or PROXY_CONTROL_SOCKET to the socket used by serve")
			}
			conn, err := net.DialTimeout("unix", path, controlTimeout)
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if err := conn.SetDeadline(time.Now().Add(controlTimeout)); err != nil {
				return err
			}
			if err := json.NewEncoder(conn).Encode(name); err != nil {
				return err
			}
			if name == "quit" {
				if err := conn.SetReadDeadline(time.Time{}); err != nil {
					return err
				}
			}
			var reply controlReply
			if err := json.NewDecoder(conn).Decode(&reply); err != nil {
				return fmt.Errorf("no confirmation from proxy: %w", err)
			}
			if reply.Error != "" {
				return errors.New(reply.Error)
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), reply.Message)
			return err
		},
	}
	controlFlag(cmd, &path)
	return cmd
}

func listenControl(path string) (net.Listener, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("control sockets require Unix")
	}
	if strings.HasPrefix(path, "@") {
		return nil, errors.New("control socket requires a filesystem path")
	}
	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("use a private directory (mode 0700) for %s", path)
	}
	const socketMode = 0o600
	return listenUnix(path, socketMode)
}

// listenUnix binds the Unix socket at path and sets its permissions to mode.
func listenUnix(path string, mode os.FileMode) (net.Listener, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("listening on a Unix socket requires Unix")
	}
	ln, err := bindSocket(path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

type configControl struct {
	mu      sync.Mutex
	opts    *serveOptions
	active  config.Config
	srv     *server.Server
	logger  *slog.Logger
	started time.Time
	quit    chan net.Conn
	stopped chan struct{}
}

func (c *configControl) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				c.logger.Error("control socket", "error", err)
			}
			return
		}
		go c.handle(conn)
	}
}

func (c *configControl) handle(conn net.Conn) {
	const maxRequest = 128
	deadline := time.Now().Add(controlTimeout)
	if err := conn.SetDeadline(deadline); err != nil {
		_ = conn.Close()
		return
	}
	var action string
	if err := json.NewDecoder(io.LimitReader(conn, maxRequest)).Decode(&action); err != nil {
		_ = conn.Close()
		return
	}
	if action == "quit" && c.srv.Ready() {
		if err := conn.SetWriteDeadline(time.Time{}); err != nil {
			_ = conn.Close()
			return
		}
		select {
		case c.quit <- conn:
			return
		case <-c.stopped:
			_ = conn.Close()
			return
		}
	}
	if action == "sighup" {
		_ = conn.Close()
		return
	}
	c.reply(conn, c.run(action, deadline))
}

func (c *configControl) reply(conn net.Conn, reply controlReply) {
	defer func() { _ = conn.Close() }()
	if err := json.NewEncoder(conn).Encode(reply); err != nil {
		c.logger.Warn("sending control reply", "error", err)
	}
}

func (c *configControl) run(action string, deadline time.Time) controlReply {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return controlReply{Error: "control request expired"}
	}
	select {
	case <-c.stopped:
		return controlReply{Error: "proxy shutting down"}
	default:
	}
	if !c.srv.Ready() {
		return controlReply{Error: "proxy still starting"}
	}
	switch action {
	case "status":
		return controlReply{Message: fmt.Sprintf("Running (PID %d)\nListen: %s\nUptime: %s\nDenylist entries: %d\nCooldown exemptions: %d\n",
			os.Getpid(), c.active.ListenAddress(), time.Since(c.started).Truncate(time.Second),
			len(c.active.Denylist.Packages), len(c.active.Cooldown.Exempt))}
	case "reopen":
		if err := c.srv.ReopenAccessLog(); err != nil {
			return controlReply{Error: err.Error()}
		}
		return controlReply{Message: "Reopened access log.\n"}
	case "diff", "reload", "sighup":
		return c.reload(action)
	default:
		return controlReply{Error: "unknown control command"}
	}
}

func (c *configControl) reload(action string) controlReply {
	next, err := loadServeConfig(c.opts, true)
	if action == "diff" && err != nil {
		return controlReply{Error: err.Error()}
	}
	if action == "diff" {
		return controlReply{Message: configDiff(c.active, *next, false)}
	}
	if err == nil {
		err = c.srv.Reload(next)
	}
	if err != nil {
		c.logger.Error("denylist reload rejected, keeping the current denylist", "error", err)
		return controlReply{Error: "configuration rejected, current settings unchanged: " + err.Error()}
	}
	var message string
	if action != "sighup" {
		message = configDiff(c.active, *next, true)
	}
	c.active.Upstream.Auth, _ = c.active.Upstream.RotatedAuth(next.Upstream.Auth)
	c.active.Denylist = next.Denylist
	c.active.Cooldown = c.active.Cooldown.Reload(next.Cooldown)
	c.logger.Info("reloaded denylist", "entries", len(next.Denylist.Packages), "cooldown_exempt", len(next.Cooldown.Exempt))
	return controlReply{Message: message}
}

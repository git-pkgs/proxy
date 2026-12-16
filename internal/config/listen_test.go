package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateListen(t *testing.T) {
	tests := []struct {
		name    string
		listen  string
		mode    string
		baseURL string
		wantErr string
	}{
		{name: "tcp", listen: ":8080"},
		{name: "tcp keeps default base_url", listen: "127.0.0.1:9000", baseURL: DefaultBaseURL},
		{name: "unix", listen: "unix:/run/proxy/proxy.sock"},
		{name: "unix relative", listen: "unix:proxy.sock"},
		{name: "unix mode", listen: "unix:/run/proxy/proxy.sock", mode: "0666"},
		{name: "mode without leading zero", listen: "unix:/run/proxy/proxy.sock", mode: "600"},
		{name: "empty", listen: "", wantErr: "listen address is required"},
		{name: "unix without path", listen: "unix:", wantErr: "filesystem path"},
		{name: "abstract socket", listen: "unix:@proxy", wantErr: "filesystem path"},
		{name: "unix default base_url", listen: "unix:/run/proxy/proxy.sock", baseURL: DefaultBaseURL, wantErr: "base_url is required when listening on a Unix socket"},
		{name: "mode not octal", listen: "unix:/run/proxy/proxy.sock", mode: "0990", wantErr: "invalid listen_mode"},
		{name: "mode with special bits", listen: "unix:/run/proxy/proxy.sock", mode: "01777", wantErr: "invalid listen_mode"},
		{name: "mode not a number", listen: "unix:/run/proxy/proxy.sock", mode: "rw", wantErr: "invalid listen_mode"},
		{name: "mode checked for tcp", listen: ":8080", mode: "rw", wantErr: "invalid listen_mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Listen = tt.listen
			cfg.ListenMode = tt.mode
			cfg.BaseURL = "https://proxy.example.com"
			if tt.baseURL != "" {
				cfg.BaseURL = tt.baseURL
			}
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestListenAddressAndSocketMode(t *testing.T) {
	cfg := Default()
	if got := cfg.ListenAddress(); got != ":8080" {
		t.Errorf("ListenAddress() = %q, want :8080", got)
	}
	if path, ok := cfg.UnixSocket(); ok {
		t.Errorf("UnixSocket() = %q, true for a TCP address", path)
	}
	if got := cfg.SocketMode(); got != 0o660 {
		t.Errorf("SocketMode() = %o, want 660", got)
	}

	cfg.Listen = "unix:/run/proxy/proxy.sock"
	cfg.ListenMode = "0600"
	if got := cfg.ListenAddress(); got != "/run/proxy/proxy.sock" {
		t.Errorf("ListenAddress() = %q, want the socket path", got)
	}
	if path, ok := cfg.UnixSocket(); !ok || path != "/run/proxy/proxy.sock" {
		t.Errorf("UnixSocket() = %q, %v", path, ok)
	}
	if got := cfg.SocketMode(); got != 0o600 {
		t.Errorf("SocketMode() = %o, want 600", got)
	}
}

func TestLoadListenMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// An unquoted YAML 0640 must keep its octal digits.
	body := "listen: unix:/run/proxy/proxy.sock\nlisten_mode: 0640\nbase_url: https://proxy.example.com\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.SocketMode(); got != 0o640 {
		t.Errorf("SocketMode() = %o, want 640", got)
	}

	t.Setenv("PROXY_LISTEN_MODE", "0666")
	cfg.LoadFromEnv()
	if got := cfg.SocketMode(); got != 0o666 {
		t.Errorf("SocketMode() after PROXY_LISTEN_MODE = %o, want 666", got)
	}
}

func TestListenModeWarnsForTCP(t *testing.T) {
	cfg := Default()
	cfg.ListenMode = "0660"
	warnings := cfg.Warnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "listen_mode") {
		t.Fatalf("Warnings() = %q, want one about listen_mode", warnings)
	}
	cfg.Listen = "unix:/run/proxy/proxy.sock"
	if warnings := cfg.Warnings(); len(warnings) != 0 {
		t.Fatalf("Warnings() = %q for a Unix socket", warnings)
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRepositories(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "config.yaml")
	data := `upstream:
  repositories:
    corp:
      cargo: https://cargo.example.com/index
      cargo_download: https://cargo.example.com/crates
      pypi: https://pypi.example.com
      pypi_download: https://files.example.com
    mirror_2:
      pypi: https://pypi-mirror.example.com
      pypi_download: https://pypi-mirror.example.com
`
	if err := os.WriteFile(filename, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(filename)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	corp := cfg.Upstream.Repositories["corp"]
	if corp["cargo"] != "https://cargo.example.com/index" || corp["pypi_download"] != "https://files.example.com" {
		t.Fatalf("corp = %v", corp)
	}
	if len(cfg.Upstream.Repositories["mirror_2"]) != 2 {
		t.Fatalf("mirror_2 = %v", cfg.Upstream.Repositories["mirror_2"])
	}
}

func TestLoadRejectsInvalidRepositories(t *testing.T) {
	const cargo = "cargo: https://c.example.com, cargo_download: https://d.example.com"
	for _, tc := range []struct{ name, repository, want string }{
		{"path", `"a/b": {` + cargo + `}`, "upstream.repositories name"},
		{"uppercase", `Corp: {` + cargo + `}`, "upstream.repositories name"},
		{"empty name", `"": {` + cargo + `}`, "upstream.repositories name"},
		{"no upstreams", `corp: {}`, "names no upstream"},
		{"unsupported ecosystem", `corp: {npm: https://npm.example.com}`, "upstream.repositories.corp.npm"},
		{"relative URL", `corp: {cargo: /index, cargo_download: https://d.example.com}`, "upstream.repositories.corp.cargo"},
		{"index without download", `corp: {pypi: https://p.example.com}`, "set both pypi and pypi_download"},
		{"download without index", `corp: {cargo_download: https://d.example.com}`, "set both cargo and cargo_download"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(filename, []byte("upstream:\n  repositories:\n    "+tc.repository+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(filename)
			if err == nil {
				err = cfg.Validate()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want %q", err, tc.want)
			}
		})
	}
}

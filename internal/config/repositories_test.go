package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	if corp.URLs["cargo"] != "https://cargo.example.com/index" || corp.URLs["pypi_download"] != "https://files.example.com" {
		t.Fatalf("corp = %v", corp)
	}
	if len(cfg.Upstream.Repositories["mirror_2"].URLs) != 2 {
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

func loadRepositoriesConfig(t *testing.T, name, data string) (*Config, error) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(filename, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(filename)
	if err != nil {
		return nil, err
	}
	return cfg, cfg.Validate()
}

// The keys of an entry stand in for the entry's name in the named maps,
// which their ecosystems keep serving from.
func TestRepositoriesStandInForNamedMaps(t *testing.T) {
	const yamlConfig = `git: {offline: true}
upstream:
  repositories:
    alpine: {apk: https://apk.example.com/alpine}
    grails: {maven: https://repo.grails.org/grails/restricted}
    security: {debian: https://security.debian.org/debian-security}
    charts: {helm: https://charts.example.com}
    archlinux: {arch: https://arch.example.com}
    freebsd: {freebsd: https://pkg.example.com}
    ghcr:
      oci: https://ghcr.io
      oci_mirrors: [ghcr.io]
    github:
      generic: https://github.com
      generic_paths: ["*/*/releases/**"]
      generic_artifacts: ["(?P<name>tool)/(?P<version>[^/]+)/(?P<file>[^/]+)"]
      git: {url: https://github.com, repos: [git-pkgs/*]}
    gitlab: {git: https://gitlab.com}
`
	const jsonConfig = `{"git": {"offline": true}, "upstream": {"repositories": {
  "alpine": {"apk": "https://apk.example.com/alpine"},
  "grails": {"maven": "https://repo.grails.org/grails/restricted"},
  "security": {"debian": "https://security.debian.org/debian-security"},
  "charts": {"helm": "https://charts.example.com"},
  "archlinux": {"arch": "https://arch.example.com"},
  "freebsd": {"freebsd": "https://pkg.example.com"},
  "ghcr": {"oci": "https://ghcr.io", "oci_mirrors": ["ghcr.io"]},
  "github": {"generic": "https://github.com", "generic_paths": ["*/*/releases/**"],
    "generic_artifacts": ["(?P<name>tool)/(?P<version>[^/]+)/(?P<file>[^/]+)"],
    "git": {"url": "https://github.com", "repos": ["git-pkgs/*"]}},
  "gitlab": {"git": "https://gitlab.com"}
}}}`
	for _, tc := range []struct{ name, data string }{{"config.yaml", yamlConfig}, {"config.json", jsonConfig}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadRepositoriesConfig(t, tc.name, tc.data)
			if err != nil {
				t.Fatal(err)
			}
			// A second Validate, as a reload does, finds the entries it added.
			if err := cfg.Validate(); err != nil {
				t.Fatalf("second Validate: %v", err)
			}
			u := cfg.Upstream
			for field, got := range map[string]string{
				"apk":                 u.APK["alpine"],
				"maven_repositories":  u.MavenRepositories["grails"],
				"debian_repositories": u.DebianRepositories["security"],
				"helm":                u.Helm["charts"],
				"arch":                u.Arch["archlinux"],
				"freebsd":             u.FreeBSD["freebsd"],
				"oci":                 u.OCI["ghcr"],
				"generic":             u.Generic["github"],
				"git github":          u.Git["github"].URL,
				"git gitlab":          u.Git["gitlab"].URL,
			} {
				if got == "" {
					t.Errorf("upstream.%s doesn't hold the entry", field)
				}
			}
			if !slices.Equal(u.OCIMirrors["ghcr"], []string{"ghcr.io"}) || !slices.Equal(u.GenericPaths["github"], []string{"*/*/releases/**"}) ||
				len(u.GenericArtifacts["github"]) != 1 || !slices.Equal(u.Git["github"].Repos, []string{"git-pkgs/*"}) {
				t.Errorf("list keys not added: oci_mirrors %v, generic_paths %v, generic_artifacts %v, git repos %v",
					u.OCIMirrors, u.GenericPaths, u.GenericArtifacts, u.Git["github"].Repos)
			}
			if !u.Git["github"].Offline || !u.Git["gitlab"].Offline {
				t.Errorf("git.offline not applied: github %v, gitlab %v", u.Git["github"].Offline, u.Git["gitlab"].Offline)
			}
		})
	}
}

func TestRepositoriesJSONRoundTrip(t *testing.T) {
	in := RepositoryUpstreams{
		URLs:         map[string]string{"oci": "https://ghcr.io"},
		OCIMirrors:   []string{"ghcr.io"},
		GenericPaths: []string{"a/**"},
		Git:          &GitUpstream{URL: "https://github.com", Offline: true},
	}
	data, err := in.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var out RepositoryUpstreams
	if err := out.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Errorf("round trip through %s = %+v, want %+v", data, out, in)
	}
}

func TestRepositoriesConflictWithNamedMaps(t *testing.T) {
	_, err := loadRepositoriesConfig(t, "config.yaml", `upstream:
  maven_repositories: {grails: https://old.example.com/maven}
  repositories:
    grails: {maven: https://repo.grails.org/grails/restricted}
`)
	if err == nil || !strings.Contains(err.Error(), "upstream.maven_repositories.grails and upstream.repositories.grails.maven are both set") {
		t.Fatalf("Validate error = %v, want both set", err)
	}
	if _, err := loadRepositoriesConfig(t, "config.yaml", `upstream:
  maven_repositories: {grails: https://repo.grails.org/grails/restricted}
  repositories:
    grails: {maven: https://repo.grails.org/grails/restricted}
`); err != nil {
		t.Fatalf("the same entry in both: %v", err)
	}
	_, err = loadRepositoriesConfig(t, "config.yaml", `upstream:
  git: {github: {url: https://github.com, offline: true}}
  repositories:
    github: {git: https://github.com}
`)
	if err == nil || !strings.Contains(err.Error(), "upstream.git.github and upstream.repositories.github.git are both set") {
		t.Fatalf("Validate error = %v, want both set for a different offline", err)
	}
	// Lists are compared by content: different ones conflict, and an empty
	// list and an unset one are the same entry.
	for _, tc := range []struct{ name, data, want string }{
		{"different git repos", `upstream:
  git: {github: {url: https://github.com, repos: [mediawiki/*]}}
  repositories:
    github: {git: {url: https://github.com, repos: [git-pkgs/*]}}
`, "upstream.git.github and upstream.repositories.github.git are both set"},
		{"different oci_mirrors", `upstream:
  oci: {ghcr: https://ghcr.io}
  oci_mirrors: {ghcr: [ghcr.io]}
  repositories:
    ghcr: {oci: https://ghcr.io, oci_mirrors: [mirror.example.com]}
`, "upstream.oci_mirrors.ghcr and upstream.repositories.ghcr.oci_mirrors are both set"},
		{"empty and unset git repos", `upstream:
  git: {github: {url: https://github.com}}
  repositories:
    github: {git: {url: https://github.com, repos: []}}
`, ""},
		{"empty and unset oci_mirrors", `upstream:
  oci: {ghcr: https://ghcr.io}
  oci_mirrors: {ghcr: null}
  repositories:
    ghcr: {oci: https://ghcr.io, oci_mirrors: []}
`, ""},
	} {
		_, err := loadRepositoriesConfig(t, "config.yaml", tc.data)
		if tc.want == "" && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: Validate error = %v, want %q", tc.name, err, tc.want)
		}
	}
	// git.offline sets both, so they no longer differ.
	if _, err := loadRepositoriesConfig(t, "config.yaml", `git: {offline: true}
upstream:
  git: {github: {url: https://github.com, offline: true}}
  repositories:
    github: {git: https://github.com}
`); err != nil {
		t.Fatalf("offline in upstream.git under git.offline: %v", err)
	}
}

// Each ecosystem checks the names of its entries by its own rules; the
// plain /repo/{name}/ rule holds only where an entry is served there.
func TestRepositoryNamesFollowTheirEcosystem(t *testing.T) {
	for _, tc := range []struct{ name, repository, want string }{
		{"maven name with dots and capitals", `Grails.Plugins: {maven: https://repo.grails.org/grails/plugins}`, ""},
		{"maven name of a group root", `org: {maven: https://repo.example.com/maven}`, "org"},
		{"capitals served at /repo/", `Corp: {pypi: https://p.example.com, pypi_download: https://f.example.com}`, "served at /repo/{name}/"},
		{"debian reserved name", `dists: {debian: https://deb.example.com}`, "reserved"},
		{"oci_mirrors without oci", `ghcr: {oci_mirrors: [ghcr.io]}`, "oci_mirrors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadRepositoriesConfig(t, "config.yaml", "upstream:\n  repositories:\n    "+tc.repository+"\n")
			if tc.want == "" && err != nil {
				t.Fatalf("Validate error = %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Validate error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoadStrictReadsRepositoryKeys(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"config.yaml", `upstream:
  repositories:
    corp:
      cargo: https://cargo.example.com/index
      cargo_download: https://cargo.example.com/dl
    github:
      generic: https://github.com
      generic_paths: ["*/*/releases/**"]
      git: {url: https://github.com, repos: [git-pkgs/*]}
    gitlab: {git: https://gitlab.com}
`, ""},
		{"config.json", `{"upstream": {"repositories": {
  "corp": {"cargo": "https://cargo.example.com/index", "cargo_download": "https://cargo.example.com/dl"},
  "github": {"generic": "https://github.com", "generic_paths": ["*/*/releases/**"],
    "git": {"url": "https://github.com", "repos": ["git-pkgs/*"]}},
  "gitlab": {"git": "https://gitlab.com"}
}}}`, ""},
		{"config.yaml", `upstream:
  repositories:
    github: {git: {url: https://github.com, offlne: true}}
`, `unknown configuration key "upstream.repositories.github.git.offlne", did you mean "offline"?`},
	} {
		filename := filepath.Join(t.TempDir(), tc.name)
		if err := os.WriteFile(filename, []byte(tc.data), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadStrict(filename)
		if tc.want == "" && err != nil {
			t.Errorf("%s: LoadStrict: %v", tc.name, err)
		}
		if tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s: LoadStrict error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

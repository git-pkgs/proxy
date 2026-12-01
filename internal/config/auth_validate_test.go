package config

import (
	"strings"
	"testing"
)

func TestValidateRejectsUnknownUpstreamAuthType(t *testing.T) {
	for _, typ := range []string{"token", "", "bearer "} {
		cfg := Default()
		cfg.Upstream.Auth = map[string]AuthConfig{
			"https://registry.example.com/private": {Type: typ, Token: "t"},
		}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("type %q: Validate() error = nil, want an unknown type error", typ)
		}
		for _, want := range []string{"upstream.auth", "https://registry.example.com/private", `"` + typ + `"`, "bearer, basic, header, ecr or gcp"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("type %q: Validate() error = %q, want it to contain %q", typ, err, want)
			}
		}
	}
}

func TestValidateAcceptsEveryUpstreamAuthType(t *testing.T) {
	for _, typ := range []string{"bearer", "basic", "header", "ecr", "gcp", "Bearer", "ECR", "GCP"} {
		cfg := Default()
		cfg.Upstream.Auth = map[string]AuthConfig{
			"https://registry.example.com": {Type: typ},
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("type %q: Validate() error = %v", typ, err)
		}
	}
}

func TestValidateGCPUpstreamAuth(t *testing.T) {
	scope := "https://europe-west3-npm.pkg.dev/my-project/npm-remote"
	tests := []struct {
		name string
		auth AuthConfig
		want string
	}{
		{"defaults", AuthConfig{Type: "gcp"}, ""},
		{"scopes", AuthConfig{Type: "gcp", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform.read-only"}}, ""},
		{"basic username", AuthConfig{Type: "GCP", Username: "oauth2accesstoken"}, ""},
		{"empty scope", AuthConfig{Type: "gcp", Scopes: []string{""}}, "empty scope"},
		{"token", AuthConfig{Type: "gcp", Token: "${TOKEN}"}, "token"},
		{"password", AuthConfig{Type: "gcp", Username: "oauth2accesstoken", Password: "p"}, "password"},
		{"header", AuthConfig{Type: "gcp", HeaderName: "X-Key", HeaderValue: "v"}, "header_name"},
		{"region", AuthConfig{Type: "gcp", Region: "europe-west3"}, "region"},
		{"scopes on bearer", AuthConfig{Type: "bearer", Token: "t", Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}}, "scopes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Upstream.Auth = map[string]AuthConfig{scope: tt.auth}
			err := cfg.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() error = nil, want one about %s", tt.want)
			}
			for _, want := range []string{"upstream.auth", scope, tt.want} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() error = %q, want it to contain %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "${TOKEN}") {
				t.Errorf("Validate() error = %q leaks the configured value", err)
			}
		})
	}
}

func TestWarningsUpstreamAuthWithoutCredentials(t *testing.T) {
	t.Setenv("AUTH_TEST_SET", "secret")
	t.Setenv("AUTH_TEST_EMPTY", "")

	cfg := Default()
	cfg.Upstream.Auth = map[string]AuthConfig{
		"https://ok-bearer.example.com":    {Type: "bearer", Token: "${AUTH_TEST_SET}"},
		"https://ok-basic.example.com":     {Type: "basic", Username: "u"},
		"https://ok-header.example.com":    {Type: "header", HeaderName: "X-Key", HeaderValue: "${AUTH_TEST_SET}"},
		"https://ok-ecr.example.com":       {Type: "ecr"},
		"https://ok-gcp.example.com":       {Type: "gcp"},
		"https://no-token.example.com":     {Type: "bearer", Token: "${AUTH_TEST_EMPTY}"},
		"https://no-user.example.com":      {Type: "basic", Password: "p"},
		"https://no-name.example.com":      {Type: "header", HeaderValue: "v"},
		"https://no-value.example.com":     {Type: "header", HeaderName: "X-Key", HeaderValue: "${AUTH_TEST_EMPTY}"},
		"https://a-no-token.example.com/p": {Type: "Bearer"},
	}

	var got []string
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "upstream.auth") {
			got = append(got, w)
		}
	}
	want := []string{
		"https://a-no-token.example.com/p",
		"https://no-name.example.com",
		"https://no-token.example.com",
		"https://no-user.example.com",
		"https://no-value.example.com",
	}
	if len(got) != len(want) {
		t.Fatalf("Warnings() = %q, want one for each of %q", got, want)
	}
	for i, scope := range want {
		if !strings.Contains(got[i], `"`+scope+`"`) || !strings.Contains(got[i], "without credentials") {
			t.Errorf("warning %d = %q, want it to name %q and say requests go out without credentials", i, got[i], scope)
		}
		if strings.Contains(got[i], "secret") {
			t.Errorf("warning %d = %q leaks a credential", i, got[i])
		}
	}
}

// A scope can carry a credential of its own, which the messages naming the
// scope leave out.
func TestUpstreamAuthMessagesLeaveOutScopeCredentials(t *testing.T) {
	const scope = "https://user:scope-pass@registry.example.com/private?api_key=scope-secret"
	const shown = `"https://registry.example.com/private"`

	cfg := Default()
	cfg.Upstream.Auth = map[string]AuthConfig{scope: {Type: "bearer"}}
	var warning string
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "upstream.auth") {
			warning = w
		}
	}

	cfg.Upstream.Auth = map[string]AuthConfig{scope: {Type: "token"}}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate() error = nil, want an unknown type error")
	}

	for name, message := range map[string]string{"warning": warning, "error": err.Error()} {
		if !strings.Contains(message, shown) {
			t.Errorf("%s = %q, want it to name %s", name, message, shown)
		}
		for _, secret := range []string{"scope-pass", "scope-secret", "user:", "api_key"} {
			if strings.Contains(message, secret) {
				t.Errorf("%s = %q, want it without %q", name, message, secret)
			}
		}
	}
}

// An invalid scope is named without its credentials too.
func TestInvalidUpstreamAuthScopeLeavesOutItsCredentials(t *testing.T) {
	for scope, shown := range map[string]string{
		"https://user:scope-pass@/private?api_key=scope-secret": `"https:///private"`,
		"https://user:scope-pass@host/%zz?api_key=scope-secret": `"(invalid URL)"`,
	} {
		cfg := Default()
		cfg.Upstream.Auth = map[string]AuthConfig{scope: {Type: "bearer", Token: "t"}}
		err := cfg.Validate()
		if err == nil {
			t.Fatalf("%s: Validate() error = nil, want an invalid URL error", shown)
		}
		if !strings.Contains(err.Error(), shown) {
			t.Errorf("Validate() error = %q, want it to name %s", err, shown)
		}
		for _, secret := range []string{"scope-pass", "scope-secret", "user:", "api_key"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("Validate() error = %q, want it without %q", err, secret)
			}
		}
	}
}

// A gcp token works on every Google API the identity can reach, so it is
// only sent over https, except to a loopback address.
func TestValidateGCPUpstreamAuthRequiresHTTPS(t *testing.T) {
	for _, tc := range []struct {
		scope string
		ok    bool
	}{
		{"https://europe-west3-npm.pkg.dev/my-project", true},
		{"HTTPS://europe-west3-npm.pkg.dev/my-project", true},
		{"http://localhost:8080/repo", true},
		{"http://127.0.0.1:8080", true},
		{"http://[::1]:8080", true},
		{"http://europe-west3-npm.pkg.dev/my-project", false},
		{"http://localhost.evil.test", false},
		{"ftp://europe-west3-npm.pkg.dev", false},
	} {
		cfg := Default()
		cfg.Upstream.Auth = map[string]AuthConfig{tc.scope: {Type: "gcp"}}
		err := cfg.Validate()
		if tc.ok {
			if err != nil {
				t.Errorf("%s: Validate() error = %v", tc.scope, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("%s: Validate() error = %v, want one requiring https", tc.scope, err)
		}
	}

	cfg := Default()
	cfg.Upstream.Auth = map[string]AuthConfig{"http://registry.example.com": {Type: "bearer", Token: "t"}}
	if err := cfg.Validate(); err != nil {
		t.Errorf("bearer over http: Validate() error = %v, want the https rule to apply to gcp only", err)
	}
}

// The username of a gcp entry goes into a Basic credential as user:token, so
// a colon in it would move part of it into the password.
func TestValidateGCPUpstreamAuthRejectsColonInUsername(t *testing.T) {
	t.Setenv("GCP_TEST_COLON_USER", "a:b")
	for _, username := range []string{"oauth2:accesstoken", "${GCP_TEST_COLON_USER}"} {
		cfg := Default()
		cfg.Upstream.Auth = map[string]AuthConfig{
			"https://europe-west3-python.pkg.dev/my-project": {Type: "gcp", Username: username},
		}
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "username") {
			t.Errorf("username %q: Validate() error = %v, want one about the username", username, err)
		}
		if err != nil && strings.Contains(err.Error(), "a:b") {
			t.Errorf("username %q: Validate() error = %q leaks the expanded value", username, err)
		}
	}
}

func TestWarningsGCPUsernameExpandsToNothing(t *testing.T) {
	t.Setenv("GCP_TEST_USER", "oauth2accesstoken")
	t.Setenv("GCP_TEST_EMPTY_USER", "")

	cfg := Default()
	cfg.Upstream.Auth = map[string]AuthConfig{
		"https://a.pkg.dev/set":   {Type: "gcp", Username: "${GCP_TEST_USER}"},
		"https://a.pkg.dev/none":  {Type: "gcp"},
		"https://a.pkg.dev/empty": {Type: "gcp", Username: "${GCP_TEST_EMPTY_USER}"},
		"https://a.pkg.dev/unset": {Type: "gcp", Username: "${GCP_TEST_UNSET_USER}"},
	}
	var got []string
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "upstream.auth") {
			got = append(got, w)
		}
	}
	if len(got) != 2 {
		t.Fatalf("Warnings() = %q, want one each for the empty and unset usernames", got)
	}
	for i, scope := range []string{"https://a.pkg.dev/empty", "https://a.pkg.dev/unset"} {
		if !strings.Contains(got[i], `"`+scope+`"`) || !strings.Contains(got[i], "Bearer") {
			t.Errorf("warning %d = %q, want it to name %q and say the token is sent as Bearer", i, got[i], scope)
		}
	}
}

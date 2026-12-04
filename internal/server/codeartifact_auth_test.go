package server

import (
	"context"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
)

func TestCodeArtifactEndpoint(t *testing.T) {
	tests := []struct {
		url                   string
		domain, owner, region string
		ok                    bool
	}{
		{"https://my-domain-123456789012.d.codeartifact.eu-north-1.amazonaws.com/npm/repo/", "my-domain", "123456789012", "eu-north-1", true},
		{"https://acme-123456789012.d.codeartifact.cn-north-1.amazonaws.com.cn/npm/repo/", "acme", "123456789012", "cn-north-1", true},
		{"https://acme-1234.d.codeartifact.eu-north-1.amazonaws.com/npm/repo/", "", "", "", false},
		{"https://acme-123456789012.d.codeartifact.eu-north-1.example.com/npm/repo/", "", "", "", false},
		{"https://123456789012.d.codeartifact.eu-north-1.amazonaws.com/", "", "", "", false},
		{"https://registry.npmjs.org/", "", "", "", false},
		{"http://acme-123456789012.d.codeartifact.eu-north-1.amazonaws.com/npm/repo/", "", "", "", false},
	}
	for _, tt := range tests {
		domain, owner, region, ok := config.CodeArtifactEndpoint(tt.url)
		if domain != tt.domain || owner != tt.owner || region != tt.region || ok != tt.ok {
			t.Errorf("CodeArtifactEndpoint(%q) = %q, %q, %q, %v", tt.url, domain, owner, region, ok)
		}
	}
}

func TestAuthForURLCodeArtifact(t *testing.T) {
	const repo = "https://acme-123456789012.d.codeartifact.eu-north-1.amazonaws.com/npm/repo/"

	e := testECRTokens()
	calls := 0
	e.codeArtifact.getToken = func(_ context.Context, key string) (string, time.Time, error) {
		calls++
		if key != "acme/123456789012/eu-north-1" {
			t.Errorf("key = %q", key)
		}
		return "ca-token", time.Now().Add(time.Hour), nil
	}

	s := &Server{
		ecr: e,
		cfg: &config.Config{Upstream: config.UpstreamConfig{
			Auth: map[string]config.AuthConfig{repo: {Type: "codeartifact"}},
		}},
	}

	for range 2 {
		name, value := s.authForURL(repo + "@acme/pkg/-/pkg-1.0.0.tgz")
		if name != "Authorization" || value != "Bearer ca-token" {
			t.Fatalf("authForURL() = %q, %q", name, value)
		}
	}
	if calls != 1 {
		t.Errorf("token fetched %d times, want 1", calls)
	}
}

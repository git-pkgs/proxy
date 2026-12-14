package handler

import (
	"bytes"
	"compress/gzip"
	cryptorand "crypto/rand"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestHexParseTarballFilename(t *testing.T) {
	h := &HexHandler{proxy: &Proxy{Logger: slog.Default()}}

	tests := []struct {
		filename    string
		wantName    string
		wantVersion string
	}{
		{"phoenix-1.7.10.tar", "phoenix", "1.7.10"},
		{"ecto-3.11.0.tar", "ecto", "3.11.0"},
		{"phoenix_live_view-0.20.1.tar", "phoenix_live_view", "0.20.1"},
		{"amqp_client-4.1.5-1.tar", "amqp_client", "4.1.5-1"},
		{"bandit-0.1.0-dev-10.tar", "bandit", "0.1.0-dev-10"},
		{"ex_doc-0.34.0-rc.1.tar", "ex_doc", "0.34.0-rc.1"},
		{"-1.0.0.tar", "", ""},
		{"phoenix-.tar", "", ""},
		{"invalid", "", ""},
	}

	for _, tt := range tests {
		name, version := h.parseTarballFilename(tt.filename)
		if name != tt.wantName || version != tt.wantVersion {
			t.Errorf("parseTarballFilename(%q) = (%q, %q), want (%q, %q)",
				tt.filename, name, version, tt.wantName, tt.wantVersion)
		}
	}
}

// buildHexRelease encodes a Release protobuf message.
func buildHexRelease(version string) []byte {
	var release []byte
	// field 1 = version (string)
	release = protowire.AppendTag(release, 1, protowire.BytesType)
	release = protowire.AppendString(release, version)
	// field 2 = inner_checksum (bytes) - required
	release = protowire.AppendTag(release, 2, protowire.BytesType)
	release = protowire.AppendBytes(release, []byte("fakechecksum1234567890123456789012"))
	// field 5 = outer_checksum (bytes)
	release = protowire.AppendTag(release, 5, protowire.BytesType)
	release = protowire.AppendBytes(release, []byte("outerchecksum123456789012345678901"))
	return release
}

// buildHexPackage encodes a Package protobuf message.
func buildHexPackage(name string, versions []string) []byte {
	var pkg []byte
	for _, v := range versions {
		release := buildHexRelease(v)
		pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
		pkg = protowire.AppendBytes(pkg, release)
	}
	// field 2 = name
	pkg = protowire.AppendTag(pkg, 2, protowire.BytesType)
	pkg = protowire.AppendString(pkg, name)
	// field 3 = repository
	pkg = protowire.AppendTag(pkg, 3, protowire.BytesType)
	pkg = protowire.AppendString(pkg, "hexpm")
	return pkg
}

// buildHexSigned wraps a payload in a Signed protobuf message and gzips it.
func buildHexSigned(payload []byte) []byte {
	var signed []byte
	signed = protowire.AppendTag(signed, 1, protowire.BytesType)
	signed = protowire.AppendBytes(signed, payload)
	// field 2 = signature (optional, add a fake one)
	signed = protowire.AppendTag(signed, 2, protowire.BytesType)
	signed = protowire.AppendBytes(signed, []byte("fakesignature"))

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(signed)
	_ = gw.Close()
	return buf.Bytes()
}

func TestHexHandlePackagesWithCooldown(t *testing.T) {
	now := time.Now()
	oldTime := now.Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)
	recentTime := now.Add(-1 * time.Hour).Format(time.RFC3339Nano)

	pkg := buildHexPackage("testpkg", []string{testVersion100, "2.0.0"})
	gzippedProto := buildHexSigned(pkg)

	apiJSON, _ := json.Marshal(hexPackageAPI{
		Releases: []hexRelease{
			{Version: testVersion100, InsertedAt: oldTime},
			{Version: "2.0.0", InsertedAt: recentTime},
		},
	})

	// Serve both the protobuf repo and the JSON API from the same test server
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/packages/testpkg":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(gzippedProto)
		case "/api/packages/testpkg":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(apiJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	proxy := testProxy()
	proxy.Cooldown = &cooldown.Config{
		Default: "3d",
	}

	h := NewHexHandlerWithUpstreams(proxy, "http://proxy.test", upstream.URL, upstream.URL)
	w := getWith(t, h.Routes(), "/packages/testpkg", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if versions := hexVersions(t, w.Body.Bytes()); len(versions) != 1 || versions[0] != testVersion100 {
		t.Errorf("filtered versions = %v, want [%s]", versions, testVersion100)
	}
}

func TestHexHandlePackagesWithoutCooldown(t *testing.T) {
	pkg := buildHexPackage("testpkg", []string{testVersion100})
	gzipped := buildHexSigned(pkg)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gzipped)
	}))
	defer upstream.Close()

	h := &HexHandler{
		proxy:       testProxy(), // no cooldown
		upstreamURL: upstream.URL,
		proxyURL:    "http://proxy.local",
	}

	req := httptest.NewRequest(http.MethodGet, "/packages/testpkg", nil)
	req.SetPathValue("name", "testpkg")
	w := httptest.NewRecorder()
	h.handlePackages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHexCooldownMetadataSizeLimit(t *testing.T) {
	const limit = 1024
	now := time.Now()
	releases := []hexRelease{
		{Version: testVersion100, InsertedAt: now.Add(-7 * 24 * time.Hour).Format(time.RFC3339Nano)},
		{Version: "2.0.0", InsertedAt: now.Add(-time.Hour).Format(time.RFC3339Nano)},
	}
	apiJSON, _ := json.Marshal(hexPackageAPI{Releases: releases})
	pkg := buildHexPackage("testpkg", []string{testVersion100, "2.0.0"})
	proto := buildHexSigned(pkg)

	// An unknown bytes field pads the payload: it compresses to a few bytes
	// but decompresses past the limit.
	padded := protowire.AppendTag(append([]byte(nil), pkg...), 4, protowire.BytesType)
	padded = protowire.AppendBytes(padded, make([]byte, 64*limit))
	bomb := buildHexSigned(padded)
	if len(bomb) >= limit {
		t.Fatalf("compressed package is %d bytes, want under %d", len(bomb), limit)
	}
	// Padding that doesn't compress makes the response itself too large.
	noise := make([]byte, 2*limit)
	_, _ = cryptorand.Read(noise)
	large := protowire.AppendTag(append([]byte(nil), pkg...), 4, protowire.BytesType)
	large = buildHexSigned(protowire.AppendBytes(large, noise))
	if len(large) <= limit {
		t.Fatalf("compressed package is %d bytes, want over %d", len(large), limit)
	}

	tests := []struct {
		name     string
		pkg, api []byte
	}{
		{"package over limit", large, apiJSON},
		{"package decompresses past limit", bomb, apiJSON},
		{"API response over limit", proto, append(append([]byte(nil), apiJSON...), bytes.Repeat([]byte(" "), 2*limit)...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/packages/testpkg":
					_, _ = w.Write(tt.pkg)
				case "/api/packages/testpkg":
					_, _ = w.Write(tt.api)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer upstream.Close()

			proxy, _, _, _ := setupTestProxy(t)
			proxy.Cooldown = &cooldown.Config{Default: "3d"}
			proxy.MetadataMaxSize = limit
			h := NewHexHandlerWithUpstreams(proxy, "http://proxy.test", upstream.URL, upstream.URL)

			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/packages/testpkg", nil))
			if w.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want %d", w.Code, http.StatusBadGateway)
			}
		})
	}
}

// A package's rewrite goes by the publish times it is given: a release
// still in cooldown is left out and recorded for the package page, and one
// the times don't have is left out when they may be out of date.
func TestHexFilterPackageRecordsWithheldVersions(t *testing.T) {
	proxy, db, old, recent := withheldTestProxy(t)
	h := &HexHandler{proxy: proxy, proxyURL: "http://proxy.local"}
	gzipped := buildHexSigned(buildHexPackage("testpkg", []string{testVersion100, "2.0.0", "3.0.0"}))
	docs := timedDocuments{
		published:       publishTimes{testVersion100: old, "2.0.0": recent},
		withholdUnknown: true,
	}

	out, kept, err := h.filterPackage("testpkg", gzipped, docs)
	if err != nil {
		t.Fatalf("filterPackage: %v", err)
	}
	if len(kept) != 1 || kept[0] != testVersion100 {
		t.Errorf("kept = %v, want only %s", kept, testVersion100)
	}
	if bytes.Equal(out, gzipped) {
		t.Error("filterPackage returned upstream's package, want it filtered")
	}
	assertWithheldRecorded(t, db, "hex", "testpkg", "2.0.0", recent)
	assertNotRecorded(t, db, "hex", "testpkg", testVersion100)
	assertNotRecorded(t, db, "hex", "testpkg", "3.0.0")

	docs.withholdUnknown = false
	if _, kept, err := h.filterPackage("testpkg", gzipped, docs); err != nil || len(kept) != 2 {
		t.Errorf("filterPackage = %v, %v; want 3.0.0 kept when the times are current", kept, err)
	}

	// Cooldown is judged at the proxy's clock, which dates the rewrite.
	proxy.now = func() time.Time { return recent.AddDate(0, 1, 0) }
	if out, kept, err := h.filterPackage("testpkg", gzipped, docs); err != nil || len(kept) != 3 || !bytes.Equal(out, gzipped) {
		t.Errorf("filterPackage = %v, %v; want upstream's package once 2.0.0 has left cooldown", kept, err)
	}
}

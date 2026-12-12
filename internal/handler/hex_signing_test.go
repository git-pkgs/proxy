package handler

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/config"
	hexmeta "github.com/git-pkgs/proxy/internal/metadata/hex"
	"google.golang.org/protobuf/encoding/protowire"
)

func newHexTestSigner(t *testing.T) *hexmeta.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := hexmeta.NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// hexTestIssuer is a repository signed by one key at every tier.
func hexTestIssuer(t *testing.T, keys ...*hexmeta.Signer) *hexmeta.Issuer {
	t.Helper()
	var signing []hexmeta.IssuerKey
	for _, k := range keys {
		signing = append(signing, hexmeta.IssuerKey{Key: k.Key(hexmeta.KeyActive), Signer: k})
	}
	iss, err := hexmeta.NewIssuer(hexmeta.IssuerConfig{
		RootKeys:         signing[:1],
		IntermediateKeys: signing[:1],
		SigningKeys:      signing,
		FreshnessKeys:    signing[:1],
	})
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func hexNamesPayload(names ...string) []byte {
	var b []byte
	for _, name := range names {
		var pkg []byte
		pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
		pkg = protowire.AppendString(pkg, name)
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, pkg)
	}
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	return protowire.AppendString(b, "hexpm")
}

func hexVersionsPayload(packages map[string][]string, retired map[string][]int32) []byte {
	var b []byte
	names := make([]string, 0, len(packages))
	for name := range packages {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		var pkg []byte
		pkg = protowire.AppendTag(pkg, 1, protowire.BytesType)
		pkg = protowire.AppendString(pkg, name)
		for _, v := range packages[name] {
			pkg = protowire.AppendTag(pkg, 2, protowire.BytesType)
			pkg = protowire.AppendString(pkg, v)
		}
		if idx := retired[name]; len(idx) > 0 {
			var packed []byte
			for _, i := range idx {
				packed = protowire.AppendVarint(packed, uint64(i))
			}
			pkg = protowire.AppendTag(pkg, 3, protowire.BytesType)
			pkg = protowire.AppendBytes(pkg, packed)
		}
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, pkg)
	}
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	return protowire.AppendString(b, "hexpm")
}

// fakeHexpm is an upstream Hex repository and API, signed with root keys.
type fakeHexpm struct {
	t   *testing.T
	now func() time.Time

	mu       sync.Mutex
	issuer   *hexmeta.Issuer
	files    map[string][]byte // payloads by path
	releases map[string]map[string]time.Time
	tamper   bool

	keyListFetches atomic.Int32
}

func newFakeHexpm(t *testing.T, now func() time.Time, issuer *hexmeta.Issuer) *fakeHexpm {
	return &fakeHexpm{t: t, now: now, issuer: issuer, files: map[string][]byte{}, releases: map[string]map[string]time.Time{}}
}

func (f *fakeHexpm) resource(path string) hexmeta.Resource {
	switch path {
	case "/names":
		return hexmeta.ResourceNames
	case "/versions":
		return hexmeta.ResourceVersions
	}
	return hexmeta.ResourcePackage
}

func (f *fakeHexpm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/keys/intermediate" || r.URL.Path == "/keys/signing":
		f.keyListFetches.Add(1)
		lists, err := f.issuer.KeyLists(f.now())
		if err != nil {
			f.t.Error(err)
		}
		if r.URL.Path == "/keys/intermediate" {
			_, _ = w.Write(lists.Intermediate)
		} else {
			_, _ = w.Write(lists.Signing)
		}
	case r.URL.Path == "/api/packages" && r.URL.Query().Get("sort") == "updated_at":
		var page []map[string]any
		if r.URL.Query().Get("page") == "1" {
			for name, releases := range f.releases {
				var rs []hexRelease
				var updated time.Time
				for v, at := range releases {
					rs = append(rs, hexRelease{Version: v, InsertedAt: at.Format(time.RFC3339Nano)})
					if at.After(updated) {
						updated = at
					}
				}
				page = append(page, map[string]any{"name": name, "updated_at": updated.Format(time.RFC3339Nano), "releases": rs})
			}
			slices.SortFunc(page, func(a, b map[string]any) int {
				return -compareStrings(a["updated_at"].(string), b["updated_at"].(string))
			})
		}
		_ = json.NewEncoder(w).Encode(page)
	case strings.HasPrefix(r.URL.Path, "/api/packages/"):
		releases := f.releases[r.URL.Path[len("/api/packages/"):]]
		var rs []hexRelease
		for v, at := range releases {
			rs = append(rs, hexRelease{Version: v, InsertedAt: at.Format(time.RFC3339Nano)})
		}
		_ = json.NewEncoder(w).Encode(hexPackageAPI{Releases: rs})
	default:
		payload, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		signed, err := f.issuer.SignFile(f.resource(r.URL.Path), payload)
		if err != nil {
			f.t.Error(err)
		}
		if f.tamper {
			signed = buildHexSigned(append([]byte(nil), payload...))
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(signed)
	}
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// hexClient verifies what the proxy serves as a Hex client configured with
// the proxy's root keys does.
type hexClient struct {
	t     *testing.T
	h     http.Handler
	trust hexmeta.Trust
	now   time.Time
	keys  *hexmeta.VerifiedKeys
}

func (c *hexClient) updateKeys() {
	c.t.Helper()
	lists := hexmeta.KeyLists{
		Intermediate: getWith(c.t, c.h, "/keys/intermediate", nil).Body.Bytes(),
		Signing:      getWith(c.t, c.h, "/keys/signing", nil).Body.Bytes(),
	}
	var stored *hexmeta.KeyLists
	if c.keys != nil {
		stored = &c.keys.Files
	}
	v, err := hexmeta.UpdateKeyLists(lists, stored, c.trust, c.now)
	if err != nil {
		c.t.Fatalf("client key list update: %v", err)
	}
	c.keys = &v
}

// get fetches a registry file and checks its signature and freshness,
// returning its payload.
func (c *hexClient) get(path string, resource hexmeta.Resource) []byte {
	c.t.Helper()
	w := getWith(c.t, c.h, path, nil)
	if w.Code != http.StatusOK {
		c.t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	signed, err := hexmeta.Gunzip(w.Body.Bytes(), 1<<20)
	if err != nil {
		c.t.Fatal(err)
	}
	f, err := c.keys.VerifyFile(resource, signed, c.now)
	if err != nil {
		c.t.Fatalf("GET %s: %v", path, err)
	}
	if _, err := c.keys.CheckFreshness(w.Header().Get(hexmeta.FreshnessHeader), hexmeta.PayloadHash(f.Payload), c.now); err != nil {
		c.t.Fatalf("GET %s freshness: %v", path, err)
	}

	// A 304 carries a freshness header for the same payload.
	etag := w.Header().Get("ETag")
	nm := getWith(c.t, c.h, path, http.Header{"If-None-Match": {etag}})
	if nm.Code != http.StatusNotModified {
		c.t.Fatalf("GET %s with its ETag: %d", path, nm.Code)
	}
	if _, err := c.keys.CheckFreshness(nm.Header().Get(hexmeta.FreshnessHeader), hexmeta.PayloadHash(f.Payload), c.now); err != nil {
		c.t.Fatalf("304 for %s freshness: %v", path, err)
	}
	return f.Payload
}

type hexSigningSetup struct {
	upstream *fakeHexpm
	proxy    *Proxy
	client   *hexClient
	now      *time.Time
	upKey    *hexmeta.Signer
}

func setupHexSigning(t *testing.T, cooldownDuration string) *hexSigningSetup {
	t.Helper()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	s := &hexSigningSetup{now: &now}
	clock := func() time.Time { return *s.now }

	s.upKey = newHexTestSigner(t)
	upIssuer := hexTestIssuer(t, s.upKey)
	s.upstream = newFakeHexpm(t, clock, upIssuer)
	srv := httptest.NewServer(s.upstream)
	t.Cleanup(srv.Close)

	proxyIssuer := hexTestIssuer(t, newHexTestSigner(t))
	s.proxy = testProxy()
	s.proxy.now = clock
	s.proxy.HexSigning = &HexSigning{Issuer: proxyIssuer, UpstreamTrust: upIssuer.Trust()}
	// As served by default: with the rewrite cache, a signed file's ETag is
	// the hash of its bytes, so a client's copy revalidates with a 304.
	s.proxy.SetMetadataRewriteCacheSize(1 << 20)
	if cooldownDuration != "" {
		s.proxy.Cooldown = &cooldown.Config{Default: cooldownDuration}
		d, _ := time.ParseDuration("72h")
		s.proxy.LongestCooldown = func(string) time.Duration { return d }
	}
	h := NewHexHandlerWithUpstreams(s.proxy, "http://proxy.test", srv.URL, srv.URL).Routes()
	s.client = &hexClient{t: t, h: h, trust: proxyIssuer.Trust(), now: now}
	s.client.updateKeys()
	return s
}

func (s *hexSigningSetup) publish(name, version string, at time.Time) {
	s.upstream.mu.Lock()
	defer s.upstream.mu.Unlock()
	if s.upstream.releases[name] == nil {
		s.upstream.releases[name] = map[string]time.Time{}
	}
	s.upstream.releases[name][version] = at
	packages := map[string][]string{}
	var names []string
	for pkg, releases := range s.upstream.releases {
		names = append(names, pkg)
		for v := range releases {
			packages[pkg] = append(packages[pkg], v)
		}
		slices.Sort(packages[pkg])
		s.upstream.files["/packages/"+pkg] = buildHexPackage(pkg, packages[pkg])
	}
	slices.Sort(names)
	s.upstream.files["/names"] = hexNamesPayload(names...)
	s.upstream.files["/versions"] = hexVersionsPayload(packages, map[string][]int32{"phoenix": {0}})
}

func hexPayloadVersions(t *testing.T, payload []byte, name string) []string {
	t.Helper()
	listed, err := hexmeta.VersionsPackages(payload, map[string]bool{name: true})
	if err != nil {
		t.Fatal(err)
	}
	return listed[name]
}

func TestHexSignedRegistryWithCooldown(t *testing.T) {
	s := setupHexSigning(t, "3d")
	old := s.now.Add(-30 * 24 * time.Hour)
	s.publish("phoenix", "1.0.0", old)
	s.publish("phoenix", "1.1.0", s.now.Add(-time.Hour))
	s.publish("fresh", "0.1.0", s.now.Add(-time.Hour))

	payload := s.client.get("/packages/phoenix", hexmeta.ResourcePackage)
	if versions, _ := hexmeta.ReleaseVersions(payload); !slices.Equal(versions, []string{"1.0.0"}) {
		t.Fatalf("package releases = %v, want [1.0.0]", versions)
	}

	versions := s.client.get("/versions", hexmeta.ResourceVersions)
	if got := hexPayloadVersions(t, versions, "phoenix"); !slices.Equal(got, []string{"1.0.0"}) {
		t.Fatalf("versions lists phoenix %v, want [1.0.0]", got)
	}
	if got := hexPayloadVersions(t, versions, "fresh"); got != nil {
		t.Fatalf("versions lists fresh %v, want nothing", got)
	}

	names := s.client.get("/names", hexmeta.ResourceNames)
	if want := hexNamesPayload("phoenix"); string(names) != string(want) {
		t.Fatalf("names payload doesn't drop the package whose releases are all in cooldown")
	}

	// Four days on, the releases leave cooldown.
	*s.now = s.now.Add(4 * 24 * time.Hour)
	s.client.now = *s.now
	s.client.updateKeys()
	payload = s.client.get("/packages/phoenix", hexmeta.ResourcePackage)
	if versions, _ := hexmeta.ReleaseVersions(payload); !slices.Equal(versions, []string{"1.0.0", "1.1.0"}) {
		t.Fatalf("package releases after cooldown = %v", versions)
	}
	versions = s.client.get("/versions", hexmeta.ResourceVersions)
	if got := hexPayloadVersions(t, versions, "fresh"); !slices.Equal(got, []string{"0.1.0"}) {
		t.Fatalf("versions lists fresh %v after cooldown", got)
	}
}

func TestHexSignedRegistryWithoutCooldown(t *testing.T) {
	s := setupHexSigning(t, "")
	s.publish("phoenix", "1.0.0", s.now.Add(-time.Hour))
	payload := s.client.get("/packages/phoenix", hexmeta.ResourcePackage)
	if versions, _ := hexmeta.ReleaseVersions(payload); !slices.Equal(versions, []string{"1.0.0"}) {
		t.Fatalf("package releases = %v", versions)
	}
	s.client.get("/versions", hexmeta.ResourceVersions)
	s.client.get("/names", hexmeta.ResourceNames)
}

func TestHexSignedRegistryRejectsTamperedUpstream(t *testing.T) {
	s := setupHexSigning(t, "3d")
	s.publish("phoenix", "1.0.0", s.now.Add(-30*24*time.Hour))
	s.upstream.tamper = true
	for _, path := range []string{"/packages/phoenix", "/versions", "/names"} {
		if w := getWith(t, s.client.h, path, nil); w.Code != http.StatusBadGateway {
			t.Fatalf("GET %s of an unsigned upstream file: %d", path, w.Code)
		}
	}
}

func TestHexSignedRegistryFollowsUpstreamSigningKeys(t *testing.T) {
	s := setupHexSigning(t, "")
	s.publish("phoenix", "1.0.0", s.now.Add(-time.Hour))
	s.client.get("/packages/phoenix", hexmeta.ResourcePackage)
	fetches := s.upstream.keyListFetches.Load()

	// Upstream adds a signing key and signs a new package with it only.
	newKey := newHexTestSigner(t)
	s.upstream.mu.Lock()
	cfg := hexmeta.IssuerConfig{
		RootKeys:         []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		IntermediateKeys: []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		SigningKeys:      []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyRevoked)}, {Key: newKey.Key(hexmeta.KeyActive), Signer: newKey}},
		Generation:       1,
	}
	iss, err := hexmeta.NewIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.upstream.issuer = iss
	s.upstream.mu.Unlock()
	s.publish("ecto", "3.0.0", s.now.Add(-time.Hour))

	// Within a minute of the last check the proxy keeps its lists.
	if w := getWith(t, s.client.h, "/packages/ecto", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("file of an unknown signing key within a minute: %d", w.Code)
	}
	*s.now = s.now.Add(2 * time.Minute)
	s.client.now = *s.now
	s.client.get("/packages/ecto", hexmeta.ResourcePackage)
	if s.upstream.keyListFetches.Load() == fetches {
		t.Fatal("the proxy didn't fetch the upstream key lists again")
	}
}

func TestLoadHexSigning(t *testing.T) {
	dir := t.TempDir()
	writeKey := func(name string, curve elliptic.Curve) string {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root := writeKey("root.pem", elliptic.P384())
	signing := writeKey("signing.pem", elliptic.P256())

	s, err := LoadHexSigning(config.HexSigningConfig{
		RootKeys:    []config.HexKeyConfig{{PrivateKeyFile: root}},
		SigningKeys: []config.HexKeyConfig{{PrivateKeyFile: signing}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.UpstreamTrust.RootKeys) != 3 || s.UpstreamTrust.Threshold != 2 {
		t.Fatalf("upstream trust = %+v, want hex.pm's", s.UpstreamTrust)
	}
	now := time.Now()
	lists, err := s.Issuer.KeyLists(now)
	if err != nil {
		t.Fatal(err)
	}
	v, err := hexmeta.UpdateKeyLists(lists, nil, s.Issuer.Trust(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Signing.SigningKeys) != 1 || len(v.Signing.FreshnessKeys) != 1 || v.Signing.SigningKeys[0].Algorithm != hexmeta.KeyAlgorithmP256SHA256 {
		t.Fatalf("signing key list = %+v", v.Signing)
	}

	if _, err := LoadHexSigning(config.HexSigningConfig{RootKeys: []config.HexKeyConfig{{PrivateKeyFile: filepath.Join(dir, "missing.pem")}}}); err == nil {
		t.Fatal("loaded a missing key file")
	}
	off, err := LoadHexSigning(config.HexSigningConfig{})
	if err != nil || off != nil {
		t.Fatalf("signing off: %v, %v", off, err)
	}
}

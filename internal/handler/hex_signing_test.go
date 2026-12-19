package handler

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

	mu     sync.Mutex
	issuer *hexmeta.Issuer
	// fileIssuer signs the registry files when set, issuer otherwise.
	fileIssuer *hexmeta.Issuer
	files      map[string][]byte // payloads by path
	releases   map[string]map[string]time.Time
	tamper     bool

	keyListFetches atomic.Int32
	// listingReads counts the reads of the listing's first page.
	listingReads atomic.Int32
	// onListingPage, when set, runs before a page of the listing is
	// served, with f.mu held.
	onListingPage func(page int)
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
		f.serveListing(w, r)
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
		issuer := f.issuer
		if f.fileIssuer != nil {
			issuer = f.fileIssuer
		}
		signed, err := issuer.SignFile(f.resource(r.URL.Path), payload)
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

// serveListing serves a page of the package listing sorted by updated_at.
// f.mu is held.
func (f *fakeHexpm) serveListing(w http.ResponseWriter, r *http.Request) {
	pageNum, _ := strconv.Atoi(r.URL.Query().Get("page"))
	perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	if pageNum == 1 {
		f.listingReads.Add(1)
	}
	if f.onListingPage != nil {
		f.onListingPage(pageNum)
	}
	page := []map[string]any{}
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
		if c := -compareStrings(a["updated_at"].(string), b["updated_at"].(string)); c != 0 {
			return c
		}
		return compareStrings(a["name"].(string), b["name"].(string))
	})
	start := min((pageNum-1)*perPage, len(page))
	_ = json.NewEncoder(w).Encode(page[start:min(start+perPage, len(page))])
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
	return setupHexSigningProxy(t, cooldownDuration, testProxy())
}

// setupHexSigningProxy is setupHexSigning on proxy.
func setupHexSigningProxy(t *testing.T, cooldownDuration string, proxy *Proxy) *hexSigningSetup {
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
	s.proxy = proxy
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
	s.publishLocked(name, version, at)
}

// publishLocked is publish with s.upstream.mu held.
func (s *hexSigningSetup) publishLocked(name, version string, at time.Time) {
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

// hexPayloadVersions returns the versions a Versions payload lists for
// the package name: each package is field 1, with its name in field 1 and
// its versions in field 2.
func hexPayloadVersions(t *testing.T, payload []byte, name string) []string {
	t.Helper()
	var listed []string
	for rest := payload; len(rest) > 0; {
		num, typ, n := protowire.ConsumeTag(rest)
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		size := protowire.ConsumeFieldValue(num, typ, rest[n:])
		if size < 0 {
			t.Fatal(protowire.ParseError(size))
		}
		value := rest[n : n+size]
		rest = rest[n+size:]
		if num != 1 || typ != protowire.BytesType {
			continue
		}
		pkg, _ := protowire.ConsumeBytes(value)
		var pkgName string
		var versions []string
		for len(pkg) > 0 {
			num, typ, n := protowire.ConsumeTag(pkg)
			if n < 0 {
				t.Fatal(protowire.ParseError(n))
			}
			size := protowire.ConsumeFieldValue(num, typ, pkg[n:])
			if size < 0 {
				t.Fatal(protowire.ParseError(size))
			}
			if typ == protowire.BytesType {
				v, _ := protowire.ConsumeBytes(pkg[n : n+size])
				switch num {
				case 1:
					pkgName = string(v)
				case 2:
					versions = append(versions, string(v))
				}
			}
			pkg = pkg[n+size:]
		}
		if pkgName == name {
			listed = versions
		}
	}
	return listed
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

func TestHexSignedRegistryWithoutRewriteCache(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	proxy.CacheMetadata = true
	proxy.MetadataTTL = time.Hour
	s := setupHexSigningProxy(t, "3d", proxy)
	s.proxy.SetMetadataRewriteCacheSize(0)
	s.publish("phoenix", "1.0.0", s.now.Add(-30*24*time.Hour))
	s.publish("fresh", "0.1.0", s.now.Add(-time.Hour))

	versions := s.client.get("/versions", hexmeta.ResourceVersions)
	if got := hexPayloadVersions(t, versions, "fresh"); got != nil {
		t.Fatalf("versions lists fresh %v, want nothing", got)
	}
	etag := getWith(t, s.client.h, "/versions", nil).Header().Get("ETag")

	// Four days on, the upstream file is the same, but fresh has left
	// cooldown, so the client's copy is out of date.
	*s.now = s.now.Add(4 * 24 * time.Hour)
	s.client.now = *s.now
	s.client.updateKeys()
	if w := getWith(t, s.client.h, "/versions", http.Header{"If-None-Match": {etag}}); w.Code != http.StatusOK {
		t.Fatalf("GET /versions with the ETag from before cooldown ended: %d, want 200", w.Code)
	}
	versions = s.client.get("/versions", hexmeta.ResourceVersions)
	if got := hexPayloadVersions(t, versions, "fresh"); !slices.Equal(got, []string{"0.1.0"}) {
		t.Fatalf("versions lists fresh %v after cooldown", got)
	}
}

func TestHexSignedRegistrySharesListingReads(t *testing.T) {
	// With cache_metadata off the upstream files have no stored digest, so
	// the proxy knows them by their hash.
	for _, cacheMetadata := range []bool{true, false} {
		t.Run(fmt.Sprintf("cache_metadata=%t", cacheMetadata), func(t *testing.T) {
			proxy, _, _, _ := setupTestProxy(t)
			proxy.CacheMetadata = cacheMetadata
			proxy.MetadataTTL = time.Hour
			s := setupHexSigningProxy(t, "3d", proxy)
			// Without the rewrite cache every request filters the file again.
			s.proxy.SetMetadataRewriteCacheSize(0)
			s.publish("phoenix", "1.0.0", s.now.Add(-30*24*time.Hour))
			s.publish("fresh", "0.1.0", s.now.Add(-time.Hour))

			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					if w := getWith(t, s.client.h, "/versions", nil); w.Code != http.StatusOK {
						t.Errorf("GET /versions: %d", w.Code)
					}
				})
			}
			wg.Wait()
			if n := s.upstream.listingReads.Load(); n != 1 {
				t.Fatalf("listing read %d times for concurrent requests, want once", n)
			}

			// The names file was first seen after that read started, so it
			// reads the listing again; after that both files share the read.
			s.client.get("/names", hexmeta.ResourceNames)
			s.client.get("/versions", hexmeta.ResourceVersions)
			s.client.get("/names", hexmeta.ResourceNames)
			if n := s.upstream.listingReads.Load(); n != 2 {
				t.Fatalf("listing read %d times, want 2", n)
			}
		})
	}
}

// publishFillers publishes n packages with a release in cooldown, an hour
// old and older, which fill the first pages of the listing.
func (s *hexSigningSetup) publishFillers(n int) {
	for i := range n {
		s.publish(fmt.Sprintf("filler%03d", i), "1.0.0", s.now.Add(-time.Hour-time.Duration(i)*time.Minute))
	}
}

func TestHexSignedRegistryRereadsTheFirstListingPage(t *testing.T) {
	s := setupHexSigning(t, "3d")
	s.publishFillers(150)
	// late is on the second page until it is updated.
	s.publish("late", "0.9.0", s.now.Add(-30*24*time.Hour))
	s.publish("late", "1.0.0", s.now.Add(-2*24*time.Hour))
	moved := false
	s.upstream.onListingPage = func(page int) {
		if page == 2 && !moved {
			// A release while the proxy reads the listing moves late to
			// the first page, which the proxy has read already. The
			// registry files show it later than the API.
			moved = true
			s.upstream.releases["late"]["1.1.0"] = *s.now
		}
	}

	versions := s.client.get("/versions", hexmeta.ResourceVersions)
	if got := hexPayloadVersions(t, versions, "late"); !slices.Equal(got, []string{"0.9.0"}) {
		t.Fatalf("versions lists late %v, want [0.9.0]", got)
	}
}

func TestHexSignedRegistryGivesUpOnAMovingListing(t *testing.T) {
	s := setupHexSigning(t, "3d")
	s.publishFillers(150)
	published := 0
	s.upstream.onListingPage = func(page int) {
		if page != 2 {
			return
		}
		// More packages are updated during each read than a page holds.
		for range hexRecentPageSize {
			published++
			s.publishLocked(fmt.Sprintf("moving%04d", published), "1.0.0", s.now.Add(time.Duration(published)*time.Second))
		}
	}
	if w := getWith(t, s.client.h, "/versions", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("GET /versions with a listing that keeps moving: %d, want 502", w.Code)
	}
	if n := s.upstream.listingReads.Load(); n != 2*maxHexRecentAttempts {
		t.Fatalf("first listing page read %d times, want %d", n, 2*maxHexRecentAttempts)
	}
}

func TestHexSignedRegistryReverifiesAfterUpstreamRevokesAKey(t *testing.T) {
	s := setupHexSigning(t, "")
	s.publish("phoenix", "1.0.0", s.now.Add(-time.Hour))
	s.client.get("/packages/phoenix", hexmeta.ResourcePackage)

	// Upstream revokes the signing key the cached file was verified with,
	// but the file it serves is still signed with that key.
	newKey := newHexTestSigner(t)
	s.upstream.mu.Lock()
	s.upstream.fileIssuer = s.upstream.issuer
	iss, err := hexmeta.NewIssuer(hexmeta.IssuerConfig{
		RootKeys:         []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		IntermediateKeys: []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		SigningKeys:      []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyRevoked)}, {Key: newKey.Key(hexmeta.KeyActive), Signer: newKey}},
		Generation:       1,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.upstream.issuer = iss
	s.upstream.mu.Unlock()

	// Once the proxy has read the new lists, the signed file it made
	// before isn't served again without verifying upstream's file.
	*s.now = s.now.Add(2 * time.Hour)
	s.client.now = *s.now
	s.client.updateKeys()
	if w := getWith(t, s.client.h, "/packages/phoenix", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("GET of a file signed with a revoked upstream key: %d, want 502", w.Code)
	}
}

func TestHexSignedRegistryDatesFilesUnderOneName(t *testing.T) {
	proxy, _, _, _ := setupTestProxy(t)
	s := setupHexSigningProxy(t, "", proxy)
	// Dates are only given after the proxy started, by the test's clock.
	proxy.started = s.now.Add(-time.Hour)
	*s.now = s.now.Add(time.Second)
	s.publish("phoenix", "1.0.0", s.now.Add(-time.Hour))
	first := getWith(t, s.client.h, "/packages/phoenix", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("GET /packages/phoenix: %d", first.Code)
	}

	// Upstream signs its key lists again with the same keys: the lists
	// change, the file doesn't.
	s.upstream.mu.Lock()
	iss, err := hexmeta.NewIssuer(hexmeta.IssuerConfig{
		RootKeys:         []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		IntermediateKeys: []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		SigningKeys:      []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		FreshnessKeys:    []hexmeta.IssuerKey{{Key: s.upKey.Key(hexmeta.KeyActive), Signer: s.upKey}},
		Generation:       1,
	})
	if err != nil {
		s.upstream.mu.Unlock()
		t.Fatal(err)
	}
	s.upstream.issuer = iss
	s.upstream.mu.Unlock()
	*s.now = s.now.Add(2 * time.Hour)

	second := getWith(t, s.client.h, "/packages/phoenix", nil)
	if second.Code != http.StatusOK {
		t.Fatalf("GET /packages/phoenix after upstream signed its lists again: %d", second.Code)
	}
	if a, b := first.Header().Get("Last-Modified"), second.Header().Get("Last-Modified"); a == "" || a != b {
		t.Errorf("Last-Modified %q, then %q for the same file; want it unchanged", a, b)
	}
	var rows int
	if err := dbOf(proxy).QueryRow("SELECT COUNT(*) FROM metadata_dates WHERE ecosystem = 'hex'").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("%d metadata_dates rows for one hex file, want 1", rows)
	}
}

// writeHexTestKey writes a new private key on curve to dir/name.
func writeHexTestKey(t *testing.T, dir, name string, curve elliptic.Curve) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return writeHexTestPEM(t, dir, name, "EC PRIVATE KEY", der)
}

// writeHexTestPublicKey writes the public key of a new key on curve to
// dir/name.
func writeHexTestPublicKey(t *testing.T, dir, name string, curve elliptic.Curve) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return writeHexTestPEM(t, dir, name, "PUBLIC KEY", der)
}

func writeHexTestPEM(t *testing.T, dir, name, typ string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadHexSigning(t *testing.T) {
	dir := t.TempDir()
	root := writeHexTestKey(t, dir, "root.pem", elliptic.P384())
	signing := writeHexTestKey(t, dir, "signing.pem", elliptic.P256())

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

	// One upstream key in two files counts once towards the threshold.
	upstream := writeHexTestPublicKey(t, dir, "upstream.pem", elliptic.P256())
	_, err = LoadHexSigning(config.HexSigningConfig{
		RootKeys:              []config.HexKeyConfig{{PrivateKeyFile: root}},
		UpstreamRootKeys:      []string{upstream, upstream},
		UpstreamRootThreshold: 2,
	})
	if err == nil || !strings.Contains(err.Error(), "1 different upstream root keys") {
		t.Fatalf("threshold 2 with one upstream key in two files: %v", err)
	}

	if _, err := LoadHexSigning(config.HexSigningConfig{RootKeys: []config.HexKeyConfig{{PrivateKeyFile: filepath.Join(dir, "missing.pem")}}}); err == nil {
		t.Fatal("loaded a missing key file")
	}
	off, err := LoadHexSigning(config.HexSigningConfig{})
	if err != nil || off != nil {
		t.Fatalf("signing off: %v, %v", off, err)
	}
}

func TestLoadHexSigningRevokedAt(t *testing.T) {
	dir := t.TempDir()
	root := writeHexTestKey(t, dir, "root.pem", elliptic.P384())
	revoked := writeHexTestPublicKey(t, dir, "revoked.pem", elliptic.P384())
	for _, revokedAt := range []string{"", "2026-12-01T00:00:00Z"} {
		key := config.HexKeyConfig{PublicKeyFile: revoked, Status: "revoked", RevokedAt: revokedAt}
		for _, tc := range []struct {
			name string
			cfg  config.HexSigningConfig
		}{
			// A revoked intermediate key needs the time it was revoked.
			{"revoked intermediate key", config.HexSigningConfig{
				RootKeys:         []config.HexKeyConfig{{PrivateKeyFile: root}},
				IntermediateKeys: []config.HexKeyConfig{{PrivateKeyFile: root}, key},
			}},
			// The last step of replacing a root key, with only root keys
			// configured: they are the intermediate keys too.
			{"revoked root key without intermediate keys", config.HexSigningConfig{
				RootKeys: []config.HexKeyConfig{{PrivateKeyFile: root}, key},
			}},
		} {
			_, err := LoadHexSigning(tc.cfg)
			if (err == nil) != (revokedAt != "") || (err != nil && !strings.Contains(err.Error(), "revoked_at")) {
				t.Errorf("%s with revoked_at %q: %v", tc.name, revokedAt, err)
			}
		}
	}
}

package handler

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	hexmeta "github.com/git-pkgs/proxy/internal/metadata/hex"
)

// HexSigning is a Hex registry the proxy signs with keys of its own: Hex
// clients are configured with its root keys, and verify the names,
// versions and package files the proxy serves, filtered by cooldown or
// not, against the key lists it publishes. The proxy verifies what it
// reads from upstream with the upstream's root keys first.
type HexSigning struct {
	Issuer *hexmeta.Issuer
	// UpstreamTrust verifies the upstream registry.
	UpstreamTrust hexmeta.Trust
}

// LoadHexSigning reads the keys of a Hex signing configuration. It returns
// nil when signing is off.
func LoadHexSigning(cfg config.HexSigningConfig) (*HexSigning, error) {
	if !cfg.Enabled() {
		return nil, nil
	}
	roots, err := loadHexKeys(cfg.RootKeys)
	if err != nil {
		return nil, fmt.Errorf("hex.signing.root_keys: %w", err)
	}
	intermediates, err := loadHexKeysOr(cfg.IntermediateKeys, roots)
	if err != nil {
		return nil, fmt.Errorf("hex.signing.intermediate_keys: %w", err)
	}
	signing, err := loadHexKeysOr(cfg.SigningKeys, intermediates)
	if err != nil {
		return nil, fmt.Errorf("hex.signing.signing_keys: %w", err)
	}
	var freshness []hexmeta.IssuerKey
	if !cfg.DisableFreshness {
		if freshness, err = loadHexKeysOr(cfg.FreshnessKeys, signing); err != nil {
			return nil, fmt.Errorf("hex.signing.freshness_keys: %w", err)
		}
	}
	issuer, err := hexmeta.NewIssuer(hexmeta.IssuerConfig{
		RootKeys:         roots,
		IntermediateKeys: nonRoot(intermediates),
		SigningKeys:      nonRoot(signing),
		FreshnessKeys:    nonRoot(freshness),
		Generation:       uint16(cfg.Generation), //nolint:gosec // validated to fit
	})
	if err != nil {
		return nil, err
	}

	trust := hexmeta.HexpmTrust()
	if len(cfg.UpstreamRootKeys) > 0 {
		trust = hexmeta.Trust{Threshold: 1}
		seen := map[string]bool{}
		for _, file := range cfg.UpstreamRootKeys {
			key, err := readHexPublicKey(file)
			if err != nil {
				return nil, fmt.Errorf("hex.signing.upstream_root_keys: %w", err)
			}
			// A key in two files signs once: lists are checked for that
			// many different keys.
			if id := string(hexmeta.KeyID(key.PublicKey)); !seen[id] {
				seen[id] = true
				trust.RootKeys = append(trust.RootKeys, key)
			}
		}
	}
	if cfg.UpstreamRootThreshold > 0 {
		trust.Threshold = cfg.UpstreamRootThreshold
	}
	if trust.Threshold > len(trust.RootKeys) {
		return nil, fmt.Errorf("hex.signing.upstream_root_threshold %d is more than the %d different upstream root keys", trust.Threshold, len(trust.RootKeys))
	}
	return &HexSigning{Issuer: issuer, UpstreamTrust: trust}, nil
}

// nonRoot returns keys with retiring, which only root keys can be, read as
// active: a tier defaulting to the root keys gets their usable ones.
func nonRoot(keys []hexmeta.IssuerKey) []hexmeta.IssuerKey {
	out := make([]hexmeta.IssuerKey, len(keys))
	for i, k := range keys {
		if k.Key.Status == hexmeta.KeyRetiring {
			k.Key.Status = hexmeta.KeyActive
			k.Key.RetiresAt = 0
		}
		out[i] = k
	}
	return out
}

func loadHexKeysOr(keys []config.HexKeyConfig, fallback []hexmeta.IssuerKey) ([]hexmeta.IssuerKey, error) {
	if len(keys) == 0 {
		return fallback, nil
	}
	return loadHexKeys(keys)
}

func loadHexKeys(keys []config.HexKeyConfig) ([]hexmeta.IssuerKey, error) {
	out := make([]hexmeta.IssuerKey, 0, len(keys))
	for i, k := range keys {
		key, err := loadHexKey(k)
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		out = append(out, key)
	}
	return out, nil
}

func loadHexKey(k config.HexKeyConfig) (hexmeta.IssuerKey, error) {
	status := hexmeta.KeyActive
	switch k.Status {
	case "retiring":
		status = hexmeta.KeyRetiring
	case "revoked":
		status = hexmeta.KeyRevoked
	}
	var key hexmeta.IssuerKey
	if k.PrivateKeyFile != "" {
		private, err := readHexPrivateKey(k.PrivateKeyFile)
		if err != nil {
			return key, err
		}
		if key.Signer, err = hexmeta.NewSigner(private); err != nil {
			return key, fmt.Errorf("%s: %w", k.PrivateKeyFile, err)
		}
		key.Key = key.Signer.Key(status)
	} else {
		public, err := readHexPublicKey(k.PublicKeyFile)
		if err != nil {
			return key, err
		}
		key.Key = public
		key.Key.Status = status
	}
	if k.RetiresAt != "" {
		t, err := time.Parse(time.RFC3339, k.RetiresAt)
		if err != nil {
			return key, err
		}
		key.Key.RetiresAt = t.Unix()
	}
	if k.RevokedAt != "" {
		t, err := time.Parse(time.RFC3339, k.RevokedAt)
		if err != nil {
			return key, err
		}
		key.RevokedAt = t
	}
	return key, nil
}

func readPEM(file string) (*pem.Block, error) {
	b, err := os.ReadFile(file) //nolint:gosec // a path from the operator's configuration
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("%s: no PEM block", file)
	}
	return block, nil
}

func readHexPrivateKey(file string) (*ecdsa.PrivateKey, error) {
	block, err := readPEM(file)
	if err != nil {
		return nil, err
	}
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: not an EC private key", file)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an ECDSA private key", file)
	}
	return key, nil
}

func readHexPublicKey(file string) (hexmeta.Key, error) {
	block, err := readPEM(file)
	if err != nil {
		return hexmeta.Key{}, err
	}
	algorithm, _, err := hexmeta.ParsePublicKey(block.Bytes)
	if err != nil {
		return hexmeta.Key{}, fmt.Errorf("%s: %w", file, err)
	}
	return hexmeta.Key{Algorithm: algorithm, PublicKey: block.Bytes, Status: hexmeta.KeyActive}, nil
}

// hexKeyListRefresh is how long the proxy uses the upstream key lists it
// verified before fetching them again. Clients fetch them at least daily.
const hexKeyListRefresh = time.Hour

// hexKeyListMinRefresh is how long after a check a file that doesn't
// verify can make the proxy fetch the key lists again.
const hexKeyListMinRefresh = time.Minute

// maxHexPayloadHashes bounds the payload hashes kept for freshness headers;
// a hash not kept is read from the file again.
const maxHexPayloadHashes = 10000

// hexSigned serves a Hex registry signed by the proxy.
type hexSigned struct {
	h *HexHandler
	*HexSigning

	mu       sync.Mutex
	upstream *hexmeta.VerifiedKeys
	checked  time.Time
	// upstreamID identifies the upstream key lists in upstream. It is part
	// of a signed rewrite's digest (see signedRewrite).
	upstreamID string

	// recentMu guards recent, the last read of the Hex API's recently
	// updated packages, which names and versions files share.
	recentMu sync.Mutex
	recent   *hexRecentRead
	// seen records when the proxy first saw each upstream names or
	// versions file, by resource: a read of the listing that started
	// before then may miss releases the file has.
	seen map[hexmeta.Resource]hexSeenFile

	// hashes maps the ETag of a signed file the proxy served to the hash
	// of its payload, which the freshness header of a 304 signs.
	hashMu sync.Mutex
	hashes map[string][32]byte
}

func (s *hexSigned) storeHash(etag string, h [32]byte) {
	s.hashMu.Lock()
	defer s.hashMu.Unlock()
	if s.hashes == nil || len(s.hashes) >= maxHexPayloadHashes {
		s.hashes = make(map[string][32]byte)
	}
	s.hashes[etag] = h
}

func (s *hexSigned) loadHash(etag string) ([32]byte, bool) {
	s.hashMu.Lock()
	defer s.hashMu.Unlock()
	h, ok := s.hashes[etag]
	return h, ok
}

// upstreamKeys returns the upstream key lists, verified, fetching them
// again when they are older than hexKeyListRefresh, or when force is set.
// The lists last verified are what new ones are checked against, so the
// upstream can't roll them back while the proxy runs.
func (s *hexSigned) upstreamKeys(ctx context.Context, force bool) (*hexmeta.VerifiedKeys, error) {
	now := s.h.proxy.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstream != nil && !s.upstream.Expired(now) {
		age := now.Sub(s.checked)
		// A file that doesn't verify asks for the lists again, at most once
		// a minute, so a broken upstream file doesn't refetch them on every
		// request.
		if age < hexKeyListRefresh && (!force || age < hexKeyListMinRefresh) {
			return s.upstream, nil
		}
	}
	fetched, err := s.fetchUpstreamKeyLists(ctx)
	if err == nil {
		var stored *hexmeta.KeyLists
		if s.upstream != nil {
			stored = &s.upstream.Files
		}
		var v hexmeta.VerifiedKeys
		if v, err = hexmeta.UpdateKeyLists(fetched, stored, s.UpstreamTrust, now); err == nil {
			s.upstream, s.checked = &v, now
			sum := sha256.Sum256(append(append([]byte(nil), v.Files.Intermediate...), v.Files.Signing...))
			s.upstreamID = hex.EncodeToString(sum[:8])
			return s.upstream, nil
		}
	}
	// Lists verified before keep serving while they are valid, as clients
	// keep their stored lists when an update fails. The fetch took time, so
	// that is checked at the time it ended.
	now = s.h.proxy.clock()
	if s.upstream != nil && !s.upstream.Expired(now) {
		s.h.proxy.Logger.Warn("hex: keeping the upstream key lists verified before", "error", err)
		s.checked = now
		return s.upstream, nil
	}
	return nil, fmt.Errorf("verifying upstream hex key lists: %w", err)
}

// signedRewrite returns the rewrite cache name and digest of a signed file
// read from upstream as in with digest. The name stays the same, so the file
// is dated under one name; the upstream key lists it is verified with go in
// the digest, so lists that revoke a key the cached file was verified with
// make the next request verify it again. Reading them first also refreshes
// them hourly when every file is a cache hit.
func (s *hexSigned) signedRewrite(ctx context.Context, name, digest string, in []byte) (string, string, error) {
	if _, err := s.upstreamKeys(ctx, false); err != nil {
		return "", "", err
	}
	s.mu.Lock()
	id := s.upstreamID
	s.mu.Unlock()
	return "signed/" + name, variantDigest(digest, in, id), nil
}

func (s *hexSigned) fetchUpstreamKeyLists(ctx context.Context) (hexmeta.KeyLists, error) {
	var lists hexmeta.KeyLists
	for _, f := range []struct {
		path string
		dst  *[]byte
	}{{"/keys/intermediate", &lists.Intermediate}, {"/keys/signing", &lists.Signing}} {
		meta, err := s.h.proxy.fetchUpstreamMetadata(ctx, s.h.upstreamURL+f.path, nil, "*/*", "identity")
		if err != nil {
			return lists, err
		}
		body, err := s.h.proxy.decodedMetadataBody(metadataResult{body: meta.body, contentEncoding: meta.contentEncoding})
		if err != nil {
			return lists, err
		}
		*f.dst = body
	}
	return lists, nil
}

// verify checks a gzipped registry file from upstream against the upstream
// key lists, fetching them again once when it doesn't verify, as a client
// does after a signing key was added, and returns its payload.
func (s *hexSigned) verify(ctx context.Context, resource hexmeta.Resource, gzipped []byte) ([]byte, error) {
	signed, err := s.h.decompressSigned(gzipped)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", hexmeta.ErrUntrustedSignature, err)
	}
	keys, err := s.upstreamKeys(ctx, false)
	if err != nil {
		return nil, err
	}
	now := s.h.proxy.clock()
	f, err := keys.VerifyFile(resource, signed, now)
	if errors.Is(err, hexmeta.ErrUntrustedSignature) {
		if keys, err = s.upstreamKeys(ctx, true); err != nil {
			return nil, err
		}
		f, err = keys.VerifyFile(resource, signed, now)
	}
	if err != nil {
		return nil, fmt.Errorf("upstream hex %s: %w", resource, err)
	}
	return f.Payload, nil
}

// sign returns a payload as a gzipped file signed by the proxy, and
// remembers its payload hash for the freshness header.
func (s *hexSigned) sign(resource hexmeta.Resource, payload []byte) ([]byte, error) {
	out, err := s.Issuer.SignFile(resource, payload)
	if err != nil {
		return nil, err
	}
	s.storeHash(metadataETag(out), hexmeta.PayloadHash(payload))
	return out, nil
}

// payloadHash returns the payload hash of a signed file the proxy serves.
func (s *hexSigned) payloadHash(m rewrittenMetadata) ([32]byte, error) {
	if h, ok := s.loadHash(m.etag); ok {
		return h, nil
	}
	signed, err := s.h.decompressSigned(m.content())
	if err != nil {
		return [32]byte{}, err
	}
	f, err := hexmeta.DecodeSigned(signed)
	if err != nil {
		return [32]byte{}, err
	}
	h := hexmeta.PayloadHash(f.Payload)
	s.storeHash(m.etag, h)
	return h, nil
}

// serve writes a signed file with its validators and freshness header, or
// 304 when the client's copy is current. The freshness header goes on both.
func (s *hexSigned) serve(w http.ResponseWriter, r *http.Request, m rewrittenMetadata) {
	hash, err := s.payloadHash(m)
	if err != nil {
		s.h.proxy.Logger.Error("hex: reading a signed file", "error", err)
		http.Error(w, "failed to sign registry file", http.StatusInternalServerError)
		return
	}
	header, err := s.Issuer.Freshness(hash, s.h.proxy.clock())
	if err != nil {
		s.h.proxy.Logger.Error("hex: signing freshness", "error", err)
		http.Error(w, "failed to sign registry file", http.StatusInternalServerError)
		return
	}
	if header != "" {
		w.Header().Set(hexmeta.FreshnessHeader, header)
	}
	// Freshness entries expire within a day, so a client asks again.
	w.Header().Set("Cache-Control", "no-cache")
	serveHexPackage(w, r, m)
}

// serveKeyList serves keys/intermediate or keys/signing.
func (s *hexSigned) serveKeyList(w http.ResponseWriter, r *http.Request) {
	lists, err := s.Issuer.KeyLists(s.h.proxy.clock())
	if err != nil {
		s.h.proxy.Logger.Error("hex: signing key lists", "error", err)
		http.Error(w, "failed to sign key list", http.StatusInternalServerError)
		return
	}
	body := lists.Signing
	if r.URL.Path == "/keys/intermediate" {
		body = lists.Intermediate
	}
	w.Header().Set("Cache-Control", "no-cache")
	serveHexPackage(w, r, rewrittenMetadata{plain: body, metadataValidators: metadataValidators{etag: metadataETag(body)}, size: len(body)})
}

// serveRegistryFile serves names or versions: upstream's file, verified,
// filtered by filter and signed by the proxy. filter is given when the
// proxy first saw the upstream file.
func (s *hexSigned) serveRegistryFile(w http.ResponseWriter, r *http.Request, resource hexmeta.Resource, filter func(context.Context, []byte, time.Time) ([]byte, error)) {
	path := string(resource)
	doc := s.h.proxy.lookupMetadata(r.Context(), "hex", path, s.h.upstreamURL+"/"+path, "*/*", "identity", nil)
	if doc.err != nil {
		s.h.proxy.writeMetadataFetchError(w, doc.err)
		return
	}
	// Without a stored digest (cache_metadata off) the file is known by
	// its hash, so requests for the same upstream file share a listing read.
	fileDigest := doc.digest
	if fileDigest == "" {
		fileDigest = sha256Digest(doc.body)
	}
	seen := s.seenAt(resource, fileDigest)
	name, digest, err := s.signedRewrite(r.Context(), path, doc.digest, doc.body)
	if err != nil {
		s.h.proxy.Logger.Error("hex: serving signed registry file", "resource", resource, "error", err)
		http.Error(w, "failed to verify or sign registry file", http.StatusBadGateway)
		return
	}
	m, err := s.h.proxy.cachedRewrite(r.Context(), "hex", s.h.proxyURL, name, doc.body, digest,
		func(in []byte) ([]byte, []string, error) {
			body, err := s.h.proxy.decodedMetadataBody(metadataResult{body: in, contentEncoding: doc.contentEncoding})
			if err != nil {
				return nil, nil, err
			}
			payload, err := s.verify(r.Context(), resource, body)
			if err != nil {
				return nil, nil, err
			}
			if payload, err = filter(r.Context(), payload, seen); err != nil {
				return nil, nil, err
			}
			out, err := s.sign(resource, payload)
			// The filtered payload fixes the output, so its hash is what
			// the ETag is made of when the rewrite isn't cached: the
			// upstream file alone doesn't change when a release leaves
			// cooldown.
			hash := hexmeta.PayloadHash(payload)
			return out, []string{hex.EncodeToString(hash[:])}, err
		})
	if err != nil {
		s.h.proxy.Logger.Error("hex: serving signed registry file", "resource", resource, "error", err)
		http.Error(w, "failed to verify or sign registry file", http.StatusBadGateway)
		return
	}
	markStale(w, doc.stale)
	s.serve(w, r, m)
}

// signedPackage verifies a package file, filters it with cooldown when
// docs carries publish times, and signs it.
func (s *hexSigned) signedPackage(ctx context.Context, name string, gzipped []byte, docs *timedDocuments) ([]byte, []string, error) {
	payload, err := s.verify(ctx, hexmeta.ResourcePackage, gzipped)
	if err != nil {
		return nil, nil, err
	}
	versions, err := hexmeta.ReleaseVersions(payload)
	if err != nil {
		return nil, nil, err
	}
	if docs != nil {
		withheld := hexmeta.Withheld(name, versions, s.h.cooldownOptions(*docs))
		if len(withheld) > 0 {
			if payload, err = hexmeta.FilterReleases(payload, withheld, nil); err != nil {
				return nil, nil, err
			}
			kept := versions[:0:0]
			for _, v := range versions {
				if !withheld[v] {
					kept = append(kept, v)
				}
			}
			versions = kept
		}
	}
	out, err := s.sign(hexmeta.ResourcePackage, payload)
	return out, versions, err
}

// recentReleases maps each package of the Hex API listing that has a
// release published within the longest cooldown to the publish times of
// its releases.
type recentReleases map[string]map[string]time.Time

// hexRecentRead is one read of the Hex API listing of recently updated
// packages, which the names and versions files share.
type hexRecentRead struct {
	// started is when the read began, by the wall clock. A file the proxy
	// first saw before then can use it.
	started time.Time
	longest time.Duration
	done    chan struct{}

	packages recentReleases
	err      error
}

// expired reports whether a finished read is too old to serve another file.
// One still running is waited for.
func (r *hexRecentRead) expired() bool {
	select {
	case <-r.done:
		return time.Since(r.started) >= hexRecentReuse
	default:
		return false
	}
}

// hexSeenFile is an upstream names or versions file and when the proxy
// first saw it, by the wall clock.
type hexSeenFile struct {
	digest string
	at     time.Time
}

// hexRecentReuse is how long a read of the listing serves the names and
// versions files that ask after it started. A file the proxy saw after the
// read started gets a new read, so reusing it doesn't miss its releases.
const hexRecentReuse = time.Minute

// seenAt returns when the proxy first saw the upstream file of resource
// with digest. A file without digest counts as seen now.
func (s *hexSigned) seenAt(resource hexmeta.Resource, digest string) time.Time {
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	f, ok := s.seen[resource]
	if !ok || digest == "" || f.digest != digest {
		f = hexSeenFile{digest: digest, at: time.Now()}
		if s.seen == nil {
			s.seen = make(map[hexmeta.Resource]hexSeenFile)
		}
		s.seen[resource] = f
	}
	return f.at
}

// recentReleases returns the packages that may have a release in
// cooldown, from a read of the listing that started no earlier than
// notBefore. Callers asking at the same time share one read.
func (s *hexSigned) recentReleases(ctx context.Context, notBefore time.Time) (recentReleases, error) {
	if s.h.proxy.LongestCooldown == nil || s.h.proxy.cooldown() == nil {
		return nil, nil
	}
	longest := s.h.proxy.LongestCooldown("hex")
	if longest <= 0 {
		return nil, nil
	}
	s.recentMu.Lock()
	r := s.recent
	if r == nil || r.longest != longest || r.started.Before(notBefore) || r.expired() {
		r = &hexRecentRead{started: time.Now(), longest: longest, done: make(chan struct{})}
		s.recent = r
		s.recentMu.Unlock()
		// The read is shared, so it runs to the end when this caller
		// leaves.
		r.packages, r.err = s.readRecent(context.WithoutCancel(ctx), longest)
		if r.err != nil {
			s.recentMu.Lock()
			if s.recent == r {
				s.recent = nil
			}
			s.recentMu.Unlock()
		}
		close(r.done)
		return r.packages, r.err
	}
	s.recentMu.Unlock()
	select {
	case <-r.done:
		return r.packages, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readRecent reads the listing of packages by updated_at down to the first
// package updated before the longest cooldown, and returns those with a
// release published within it. A package updated while the pages are read
// moves to page one, which was read already, so page one is read again at
// the end and what it lists taken in. When none of it was listed before,
// more packages were updated than a page holds, and the read starts over.
func (s *hexSigned) readRecent(ctx context.Context, longest time.Duration) (recentReleases, error) {
	for range maxHexRecentAttempts {
		cutoff := s.h.proxy.clock().Add(-longest)
		out := recentReleases{}
		first, more, err := s.readRecentPage(ctx, 1, cutoff, out)
		if err != nil {
			return nil, err
		}
		pages := 1
		for page := 2; more; page++ {
			if page > maxHexRecentPages {
				return nil, errHexTooManyRecent
			}
			if _, more, err = s.readRecentPage(ctx, page, cutoff, out); err != nil {
				return nil, err
			}
			pages = page
		}
		if pages == 1 {
			return out, nil
		}
		again, _, err := s.readRecentPage(ctx, 1, cutoff, out)
		if err != nil {
			return nil, err
		}
		if overlaps(first, again) {
			return out, nil
		}
	}
	return nil, errHexListingMoving
}

// recentEntry identifies a package on a page of the listing at one update.
type recentEntry struct {
	name    string
	updated time.Time
}

func overlaps(a, b []recentEntry) bool {
	seen := make(map[recentEntry]bool, len(a))
	for _, e := range a {
		seen[e] = true
	}
	for _, e := range b {
		if seen[e] {
			return true
		}
	}
	return false
}

// readRecentPage reads a page of the listing into out and returns the
// packages it lists, and whether the next page can list packages updated
// after cutoff.
func (s *hexSigned) readRecentPage(ctx context.Context, page int, cutoff time.Time, out recentReleases) ([]recentEntry, bool, error) {
	url := fmt.Sprintf("%s/api/packages?sort=updated_at&per_page=%d&page=%d", s.h.apiURL, hexRecentPageSize, page)
	// Read fresh rather than from the metadata cache: a cached page older
	// than the names or versions file would miss its newest releases and
	// let them through. The filtered file is cached.
	res, err := s.h.proxy.fetchUpstreamMetadata(ctx, url, nil, contentTypeJSON, "")
	if err != nil {
		return nil, false, fmt.Errorf("reading recently updated hex packages: %w", err)
	}
	recent, err := hexmeta.RecentPackages(res.body)
	if err != nil {
		return nil, false, fmt.Errorf("reading recently updated hex packages: %w", err)
	}
	entries := make([]recentEntry, 0, len(recent))
	for _, p := range recent {
		entries = append(entries, recentEntry{p.Name, p.UpdatedAt})
		if p.UpdatedAt.Before(cutoff) {
			return entries, false, nil
		}
		if !s.h.proxy.cooldownApplies("hex", p.Name) {
			continue
		}
		for _, at := range p.Releases {
			if !at.Before(cutoff) {
				out[p.Name] = p.Releases
				break
			}
		}
	}
	return entries, len(recent) == hexRecentPageSize, nil
}

// The Hex API lists at most hexRecentPageSize packages a page, and
// maxHexRecentPages bounds the pages read for one names or versions file.
const (
	hexRecentPageSize    = 100
	maxHexRecentPages    = 100
	maxHexRecentAttempts = 3
)

var (
	errHexTooManyRecent = errors.New("more hex packages updated within the longest cooldown than the proxy reads")
	errHexListingMoving = errors.New("hex packages updated faster than the proxy reads the listing")
)

// recentWithheld returns the releases in cooldown now of each package of
// recent that has one, and whether that is every release it has. Cooldown
// is evaluated here, not when the listing was read, so a shared read holds
// back no release that has left cooldown since, and the rewrite running
// hears of each release it holds back for when its result expires.
func (s *hexSigned) recentWithheld(recent recentReleases) map[string]recentWithheldPackage {
	withheld := map[string]recentWithheldPackage{}
	for name, releases := range recent {
		versions := make([]string, 0, len(releases))
		for v := range releases {
			versions = append(versions, v)
		}
		o := s.h.cooldownOptions(timedDocuments{published: releases})
		// The package's own file records what it withholds when it is
		// requested; the listing covers every recent package.
		o.OnWithheld = nil
		if w := hexmeta.Withheld(name, versions, o); len(w) > 0 {
			withheld[name] = recentWithheldPackage{versions: w, all: len(w) == len(versions)}
		}
	}
	return withheld
}

// recentWithheldPackage is the releases of a package in cooldown, and
// whether that is every release it has.
type recentWithheldPackage struct {
	versions map[string]bool
	all      bool
}

// filterVersions leaves the releases in cooldown out of a versions file
// the proxy first saw at seen.
func (s *hexSigned) filterVersions(ctx context.Context, payload []byte, seen time.Time) ([]byte, error) {
	recent, err := s.recentReleases(ctx, seen)
	if err != nil {
		return nil, err
	}
	withheld := map[string]map[string]bool{}
	for name, p := range s.recentWithheld(recent) {
		withheld[name] = p.versions
	}
	return hexmeta.FilterVersions(payload, withheld)
}

// filterNames leaves the packages whose every release is in cooldown out
// of a names file the proxy first saw at seen.
func (s *hexSigned) filterNames(ctx context.Context, payload []byte, seen time.Time) ([]byte, error) {
	recent, err := s.recentReleases(ctx, seen)
	if err != nil {
		return nil, err
	}
	drop := map[string]bool{}
	for name, p := range s.recentWithheld(recent) {
		if p.all {
			drop[name] = true
		}
	}
	return hexmeta.FilterNames(payload, drop)
}

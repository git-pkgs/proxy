package handler

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/records"
	"golang.org/x/crypto/blake2b"
)

// APT and RPM repositories have a release file (InRelease, Release,
// repomd.xml, ALT's base/release) that lists the sha256 of each index file,
// or for ALT its BLAKE2b or MD5. Clients fetch the
// release file first and reject an index that doesn't match it. Each file
// has its own metadata cache entry and TTL, so without care a client could
// get a cached release file and a freshly fetched index, or the reverse.
//
// An index the cached release file lists is therefore served by that
// listing rather than by its own TTL: the cached copy when it matches,
// whatever its age, and otherwise a copy fetched from upstream. If upstream
// only has an index the cached release file doesn't list, upstream has moved
// on; that index is served and the release file is expired, so the next
// update gets a matching pair.

// cachedRelease is a release file in the metadata cache.
type cachedRelease struct {
	ecosystem string
	cacheKey  string
	body      []byte
	fetchedAt time.Time
}

// readCachedRelease returns the cached release file stored under cacheKey,
// or nil.
func (p *Proxy) readCachedRelease(ctx context.Context, ecosystem, cacheKey string) *cachedRelease {
	if !p.CacheMetadata || p.DB == nil || p.Storage == nil {
		return nil
	}
	entry, err := p.DB.GetMetadataCache(ecosystem, cacheKey)
	if err != nil || entry == nil || entry.ContentEncoding != "" {
		return nil
	}
	body, _, err := p.readCachedMetadata(ctx, entry, nil)
	// Bytes another instance replaced since the row was read don't describe
	// the release the row records.
	if err != nil || !matchesEntryDigest(entry, body) {
		return nil
	}
	return &cachedRelease{ecosystem: ecosystem, cacheKey: cacheKey, body: body, fetchedAt: entry.FetchedAt}
}

// sumKind is the hash a release file lists an index by.
type sumKind int

const (
	sumSHA256 sumKind = iota
	sumBLAKE2b
	sumMD5
)

// listedSum is the checksum a release file lists for an index.
type listedSum struct {
	hex  string
	kind sumKind
}

// of returns body's checksum of s's kind.
func (s listedSum) of(body []byte) string {
	switch s.kind {
	case sumBLAKE2b:
		return blake2bHex(body)
	case sumMD5:
		sum := md5.Sum(body)
		return hex.EncodeToString(sum[:])
	default:
		sum := sha256.Sum256(body)
		return hex.EncodeToString(sum[:])
	}
}

func (s listedSum) matches(body []byte) bool {
	return s.of(body) == s.hex
}

func blake2bHex(body []byte) string {
	sum := blake2b.Sum512(body)
	return hex.EncodeToString(sum[:])
}

// knownSum is a checksum of the document a cache row records under
// contentDigest.
type knownSum struct {
	contentDigest string
	sum           listedSum
}

// proxyListedIndex serves an index file that release lists with the
// checksum want. Without a listing it is served as other metadata.
func (p *Proxy) proxyListedIndex(w http.ResponseWriter, r *http.Request, upstreamURL, ecosystem, cacheKey string, release *cachedRelease, want listedSum) {
	if release == nil || want.hex == "" {
		p.ProxyCached(w, r, upstreamURL, ecosystem, cacheKey, "*/*")
		return
	}
	if entry, _ := p.DB.GetMetadataCache(ecosystem, cacheKey); entry != nil && p.streamableMetadata(entry) &&
		entry.ContentEncoding == "" && p.entryMatchesListing(r.Context(), ecosystem, cacheKey, entry, want) {
		if p.serveMetadataEntry(w, r, ecosystem, cacheKey, entry, true) {
			return
		}
	}
	p.recordMetadataCacheMiss(ecosystem)
	res := p.refreshMetadata(r.Context(), ecosystem, cacheKey, upstreamURL, "*/*", "identity", nil)
	if errors.Is(res.err, ErrMetadataTooLarge) {
		p.proxyMetadataStream(w, r, upstreamURL, "identity", "*/*")
		return
	}
	if res.err != nil {
		p.writeMetadataFetchError(w, res.err)
		return
	}
	matches := want.matches(res.body)
	if want.kind != sumSHA256 && matches && strings.HasPrefix(res.digest, "sha256:") {
		p.sharedProxy().indexSums.Store(ecosystem+"\x00"+cacheKey, knownSum{contentDigest: res.digest, sum: want})
	}
	if !res.stale && !matches {
		p.Logger.Info("index does not match the cached release file, expiring it",
			"ecosystem", ecosystem, "url", upstreamURL)
		if err := p.DB.ExpireMetadataEntry(ecosystem, release.cacheKey); err != nil {
			p.Logger.Warn("failed to expire cached release file", "ecosystem", ecosystem, "error", err)
		}
	}
	writeMetadataResult(w, r, res)
}

// entryMatchesListing reports whether the document entry records is the one
// want lists. Rows record a sha256, so another kind of listing is checked
// against the stored bytes, once per document: the result is remembered by
// the row's digest.
func (p *Proxy) entryMatchesListing(ctx context.Context, ecosystem, cacheKey string, entry *records.MetadataEntry, want listedSum) bool {
	if want.kind == sumSHA256 {
		return entry.ContentDigest == "sha256:"+want.hex
	}
	key := ecosystem + "\x00" + cacheKey
	known := &p.sharedProxy().indexSums
	if v, ok := known.Load(key); ok {
		if k := v.(knownSum); k.contentDigest == entry.ContentDigest && k.sum.kind == want.kind {
			return k.sum.hex == want.hex
		}
	}
	body, _, err := p.readCachedMetadata(ctx, entry, nil)
	if err != nil || !matchesEntryDigest(entry, body) {
		return false
	}
	got := listedSum{hex: want.of(body), kind: want.kind}
	known.Store(key, knownSum{contentDigest: entry.ContentDigest, sum: got})
	return got.hex == want.hex
}

// releaseLineMax bounds a line of a Release file.
const releaseLineMax = 1 << 20

// DebianReleaseSHA256 returns the sha256 an APT Release or InRelease file
// lists for rel, a path relative to the release file's directory, or "".
func DebianReleaseSHA256(release []byte, rel string) string {
	return releaseSum(release, "SHA256:", rel)
}

// altReleaseSum returns the checksum an ALT Linux base/release file lists
// for rel, a path relative to the directory that holds base/: its
// BLAKE2b-512, or its MD5 where the file lists MD5 only, as older branches do.
func altReleaseSum(release []byte, rel string) listedSum {
	if sum := releaseSum(release, "BLAKE2b:", rel); len(sum) == hex.EncodedLen(blake2b.Size) {
		return listedSum{hex: sum, kind: sumBLAKE2b}
	}
	if sum := releaseSum(release, "MD5Sum:", rel); len(sum) == hex.EncodedLen(md5.Size) {
		return listedSum{hex: sum, kind: sumMD5}
	}
	return listedSum{}
}

// releaseSum returns the checksum a Release file lists for rel in the
// section that starts with the line header, or "".
func releaseSum(release []byte, header, rel string) string {
	inSection := false
	scanner := bufio.NewScanner(bytes.NewReader(release))
	scanner.Buffer(nil, releaseLineMax)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if !strings.HasPrefix(line, " ") {
			inSection = line == header
			continue
		}
		if !inSection {
			continue
		}
		if f := strings.Fields(line); len(f) == 3 && f[2] == rel {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

// RepomdSHA256 returns the sha256 an RPM repomd.xml lists for href, a path
// relative to the repository root, or "" when it lists none or another
// checksum type.
func RepomdSHA256(repomd []byte, href string) string {
	var doc struct {
		Data []struct {
			Checksum struct {
				Type  string `xml:"type,attr"`
				Value string `xml:",chardata"`
			} `xml:"checksum"`
			Location struct {
				Href string `xml:"href,attr"`
			} `xml:"location"`
		} `xml:"data"`
	}
	if xml.Unmarshal(repomd, &doc) != nil {
		return ""
	}
	for _, d := range doc.Data {
		if d.Location.Href == href && d.Checksum.Type == "sha256" {
			return strings.ToLower(strings.TrimSpace(d.Checksum.Value))
		}
	}
	return ""
}

// proxyReleaseSignature serves the detached signature of the release file
// cached under releaseKey (Release.gpg, repomd.xml.asc). Each has its own
// cache entry, so a cached signature fetched before the release file was
// fetched again, after its TTL or because an index showed upstream had
// moved on, signs an older release file. It is fetched again rather than
// served with one it doesn't match. If that fetch fails, the request fails
// too: the cached copy refreshMetadata falls back to is that older
// signature, which the client would reject as a bad signature, where an
// error lets it retry.
func (p *Proxy) proxyReleaseSignature(w http.ResponseWriter, r *http.Request, upstreamURL, ecosystem, cacheKey, releaseKey string) {
	if !p.signaturePredatesRelease(ecosystem, cacheKey, releaseKey) {
		p.ProxyCached(w, r, upstreamURL, ecosystem, cacheKey, "*/*")
		return
	}
	p.recordMetadataCacheMiss(ecosystem)
	res := p.refreshMetadata(r.Context(), ecosystem, cacheKey, upstreamURL, "*/*", "identity", nil)
	if res.err == nil && res.stale {
		res.err = res.upstreamErr
	}
	if res.err != nil {
		p.writeMetadataFetchError(w, res.err)
		return
	}
	writeMetadataResult(w, r, res)
}

// signaturePredatesRelease reports whether the signature cached under
// cacheKey was fetched before the release file cached under releaseKey.
func (p *Proxy) signaturePredatesRelease(ecosystem, cacheKey, releaseKey string) bool {
	if !p.CacheMetadata || p.DB == nil {
		return false
	}
	signature, _ := p.DB.GetMetadataCache(ecosystem, cacheKey)
	release, _ := p.DB.GetMetadataCache(ecosystem, releaseKey)
	return signature != nil && release != nil && !signature.FetchedAt.IsZero() &&
		release.FetchedAt.After(signature.FetchedAt)
}

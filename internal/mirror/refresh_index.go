package mirror

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/metadata/alpine"
	"github.com/git-pkgs/proxy/internal/metadata/deb"
	"github.com/git-pkgs/proxy/internal/metadata/rpm"
	"github.com/git-pkgs/vers"
)

// A Debian, Alpine or RPM client finds new versions in a repository index
// rather than in metadata per package. A refresh reads the indexes clients
// fetched again, from the URLs the metadata cache recorded, and mirrors the
// newer files they list of the packages downloaded most.

// osIndex describes the repository index of one ecosystem.
type osIndex struct {
	// ecosystem is what package files are cached under, metaEcosystem what
	// the index documents are cached under.
	ecosystem, metaEcosystem string
	// scheme orders versions.
	scheme       string
	pathIdentity func(path string) (name, version, arch string)
	// base returns the repository base package paths are relative to, for
	// the URL of an index document a refresh starts from, or false for
	// other documents.
	base func(indexURL string) (string, bool)
	// upstreams returns the configured upstreams index documents are read
	// below.
	upstreams func(m *Mirror) []string
	// files lists the package files of the index document body fetched
	// from indexURL. cached are the files of the most used packages under
	// the repository base, for indexes that list their files in parts.
	files func(ctx context.Context, indexes refreshIndexes, indexURL string, body []byte, cached []cachedOSFile) ([]indexFile, error)
}

var osIndexes = map[string]osIndex{
	"alpine": {
		pathIdentity: alpine.PathIdentity,
		ecosystem:    "alpine", metaEcosystem: "alpine", scheme: "alpine",
		base: func(u string) (string, bool) {
			return strings.CutSuffix(u, "/APKINDEX.tar.gz")
		},
		upstreams: func(m *Mirror) []string {
			return slices.Collect(maps.Values(handler.APKRepositories(m.APKRepositories)))
		},
		files: func(_ context.Context, _ refreshIndexes, indexURL string, body []byte, _ []cachedOSFile) ([]indexFile, error) {
			return parseAPKIndex(bytes.NewReader(body), indexURL)
		},
	},
	"deb": {
		pathIdentity: deb.PathIdentity,
		ecosystem:    "deb", metaEcosystem: "debian", scheme: "deb",
		base: func(u string) (string, bool) {
			if !strings.HasSuffix(u, "/InRelease") && !strings.HasSuffix(u, "/Release") {
				return "", false
			}
			base, _, ok := strings.Cut(u, "/dists/")
			return base, ok
		},
		upstreams: func(m *Mirror) []string {
			return append(slices.Collect(maps.Values(m.DebianRepositories)), handler.DebianUpstreamURL(m.DebianUpstream))
		},
		files: debIndexFiles,
	},
	"rpm": {
		pathIdentity: rpm.PathIdentity,
		ecosystem:    "rpm", metaEcosystem: "rpm", scheme: "rpm",
		base: func(u string) (string, bool) {
			return strings.CutSuffix(u, "/repodata/repomd.xml")
		},
		upstreams: func(m *Mirror) []string {
			return []string{handler.RPMUpstreamURL(m.RPMUpstream)}
		},
		files: rpmIndexFiles,
	},
}

// cachedOSFile is a cached file of a most used package, by its path below a
// repository base.
type cachedOSFile struct {
	file                database.UsedFile
	rel                 string
	name, version, arch string
}

func (f cachedOSFile) key() string { return f.name + "\x00" + f.arch }

// indexRefreshItems returns the newer files the recently fetched indexes of
// an ecosystem list for packages, and an error per index it couldn't read.
func (m *Mirror) indexRefreshItems(ctx context.Context, ix osIndex, packages []database.UsedPackage, cutoff time.Time) ([]PackageVersion, []error) {
	docs, err := m.db.RecentMetadataDocuments(ix.metaEcosystem, cutoff)
	if err != nil {
		return nil, []error{fmt.Errorf("listing %s indexes: %w", ix.metaEcosystem, err)}
	}
	reader := refreshIndexes{m: m, ecosystem: ix.metaEcosystem, keys: make(map[string]string, len(docs))}
	for _, doc := range docs {
		reader.keys[doc.UpstreamURL] = doc.Name
	}
	var items []PackageVersion
	var errs []error
	seenIndex := map[string]bool{}
	seenFile := map[string]bool{}
	upstreams := ix.upstreams(m)
	for _, doc := range docs {
		base, ok := ix.base(doc.UpstreamURL)
		if !ok || seenIndex[urlDir(doc.UpstreamURL)] {
			continue
		}
		// An index cached from an upstream that has since been changed
		// names files at an address the proxy no longer serves.
		if !belowUpstream(base, upstreams) {
			continue
		}
		cached := ix.cachedUnder(base, packages)
		if len(cached) == 0 {
			continue
		}
		seenIndex[urlDir(doc.UpstreamURL)] = true
		body, err := reader.readDocument(ctx, doc.UpstreamURL)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", doc.UpstreamURL, err))
			continue
		}
		files, err := ix.files(ctx, reader, doc.UpstreamURL, body, cached)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", doc.UpstreamURL, err))
			continue
		}
		for _, item := range m.newerIndexFiles(ix, base, cached, files) {
			if !seenFile[item.fileURL] {
				seenFile[item.fileURL] = true
				items = append(items, item)
			}
		}
	}
	return items, errs
}

// belowUpstream reports whether the repository base is one of upstreams or
// lies below one.
func belowUpstream(base string, upstreams []string) bool {
	for _, upstream := range upstreams {
		upstream = strings.TrimSuffix(upstream, "/")
		if base == upstream || strings.HasPrefix(base, upstream+"/") {
			return true
		}
	}
	return false
}

// cachedUnder returns the cached files of packages below base.
func (ix osIndex) cachedUnder(base string, packages []database.UsedPackage) []cachedOSFile {
	var cached []cachedOSFile
	for _, pkg := range packages {
		for _, f := range pkg.Files {
			rel, ok := strings.CutPrefix(f.UpstreamURL, base+"/")
			if !ok {
				continue
			}
			name, version, arch := ix.pathIdentity(rel)
			if name != "" {
				cached = append(cached, cachedOSFile{file: f, rel: rel, name: name, version: version, arch: arch})
			}
		}
	}
	return cached
}

// newerIndexFiles returns, per package and architecture cached below base,
// the newest file the index lists when it isn't cached and an older version
// is. Suites sharing a pool are told apart that way: a newer version cached
// from another suite doesn't hide an update to this one, and a package only
// cached in a newer version than this suite has isn't mirrored for it.
func (m *Mirror) newerIndexFiles(ix osIndex, base string, cached []cachedOSFile, files []indexFile) []PackageVersion {
	cachedByKey := map[string][]cachedOSFile{}
	for _, c := range cached {
		cachedByKey[c.key()] = append(cachedByKey[c.key()], c)
	}
	type candidate struct {
		file          indexFile
		name, version string
	}
	newest := map[string]candidate{}
	var order []string
	for _, f := range files {
		if !confinedIndexPath(f.Path) {
			continue
		}
		name, version, arch := ix.pathIdentity(f.Path)
		key := name + "\x00" + arch
		if name == "" || len(cachedByKey[key]) == 0 {
			continue
		}
		if m.proxy != nil && !m.proxy.ReleaseAllowed(ix.ecosystem, name, version, time.Time{}) {
			continue
		}
		current, seen := newest[key]
		if !seen {
			order = append(order, key)
		}
		if !seen || vers.CompareWithScheme(version, current.version, ix.scheme) > 0 {
			newest[key] = candidate{file: f, name: name, version: version}
		}
	}

	items := make([]PackageVersion, 0, len(order))
	for _, key := range order {
		n := newest[key]
		var older *cachedOSFile
		for i, c := range cachedByKey[key] {
			cmp := vers.CompareWithScheme(n.version, c.version, ix.scheme)
			if cmp == 0 {
				older = nil
				break
			}
			if cmp > 0 && older == nil {
				older = &cachedByKey[key][i]
			}
		}
		if older == nil {
			continue
		}
		items = append(items, PackageVersion{
			Ecosystem: ix.ecosystem, Name: n.name, Version: n.version,
			fileURL: base + "/" + n.file.Path, cacheFilename: m.indexCacheFilename(ix, base, *older, n.file.Path), digest: n.file.Digest,
		})
	}
	return items
}

// indexCacheFilename returns the name the handler reads the file at newPath
// under: the older cached file's name with its path replaced. An older file
// cached by file name alone gets the path name instead.
func (m *Mirror) indexCacheFilename(ix osIndex, base string, older cachedOSFile, newPath string) string {
	// Checked first, since a file name is also a path beside repodata.
	if ix.ecosystem == "rpm" {
		if below, ok := strings.CutPrefix(base+"/", handler.RPMUpstreamURL(m.RPMUpstream)+"/"); ok {
			return below + newPath
		}
	}
	if prefix, ok := strings.CutSuffix(older.file.Filename, older.rel); ok && (prefix == "" || strings.HasSuffix(prefix, "/")) {
		return prefix + newPath
	}
	dir := path.Dir(older.file.Filename)
	if ix.ecosystem == "deb" {
		// The older name is the file name behind the repository.
		return path.Join(dir, newPath)
	}
	return path.Join(dir, path.Base(newPath))
}

// confinedIndexPath reports whether an index entry's path is relative and
// stays below the repository base.
func confinedIndexPath(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}

// debIndexFiles reads the Packages indexes an InRelease or Release file
// lists for the components and architectures of the cached files.
func debIndexFiles(ctx context.Context, reader refreshIndexes, indexURL string, body []byte, cached []cachedOSFile) ([]indexFile, error) {
	indexes := debPackagesIndexes(body)
	wanted := map[string]bool{}
	for _, c := range cached {
		component, ok := debComponent(c.rel, indexes)
		if !ok {
			continue
		}
		if reader.storedOnly {
			// A client fetches the index of its own architecture, which
			// need not be the one named after the file's.
			for dir := range indexes {
				if strings.HasPrefix(dir, component+"/binary-") {
					wanted[dir] = true
				}
			}
			continue
		}
		if dir := component + "/binary-" + c.arch; indexes[dir] != "" {
			wanted[dir] = true
			continue
		}
		// Files for every architecture are listed in each binary-* index.
		for dir := range indexes {
			if strings.HasPrefix(dir, component+"/binary-") {
				wanted[dir] = true
				break
			}
		}
	}
	suite := urlDir(indexURL)
	var files []indexFile
	for dir := range wanted {
		rel := indexes[dir]
		sum := handler.DebianReleaseSHA256(body, rel)
		listed, err := reader.readIndex(ctx, suite+"/"+rel, sum, parseDebPackages)
		if reader.storedOnly && errors.Is(err, errIndexNotStored) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files = append(files, listed...)
	}
	return files, nil
}

// debComponent returns the component of a pool file that the release file
// lists indexes for. It is the first segment after pool/, or the second, as
// in the security archive's pool/updates/main.
func debComponent(rel string, indexes map[string]string) (string, bool) {
	rest, ok := strings.CutPrefix(rel, "pool/")
	if !ok {
		return "", false
	}
	first, rest, _ := strings.Cut(rest, "/")
	second, _, _ := strings.Cut(rest, "/")
	for _, component := range []string{first, second} {
		for dir := range indexes {
			if strings.HasPrefix(dir, component+"/binary-") {
				return component, true
			}
		}
	}
	return "", false
}

// rpmIndexFiles reads the primary metadata a repomd.xml points at.
func rpmIndexFiles(ctx context.Context, reader refreshIndexes, indexURL string, body []byte, _ []cachedOSFile) ([]indexFile, error) {
	primary, err := repomdPrimary(body)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSuffix(indexURL, "/repodata/repomd.xml")
	return reader.readIndex(ctx, base+"/"+primary, handler.RepomdSHA256(body, primary), parseRPMPrimary)
}

// Refresh reads must not count as client accesses or unused suites never expire.
type refreshIndexes struct {
	m         *Mirror
	ecosystem string
	keys      map[string]string
	// storedOnly reads indexes from the metadata cache alone, and fails for
	// one that isn't there rather than fetching it.
	storedOnly bool
}

var errIndexNotStored = errors.New("index is not in the metadata cache")

// storedBody returns the document cached from url, if it is stored whole.
func (ix refreshIndexes) storedBody(ctx context.Context, url string) ([]byte, bool) {
	entry := ix.entry(url)
	if entry == nil {
		return nil, false
	}
	return ix.storedDocument(ctx, entry)
}

func (ix refreshIndexes) entry(url string) *database.MetadataCacheEntry {
	key, ok := ix.keys[url]
	if !ok || !ix.m.proxy.CacheMetadata {
		return nil
	}
	entry, err := ix.m.db.GetMetadataCache(ix.ecosystem, key)
	if err != nil || entry == nil || entry.UpstreamURL.String != url || entry.ContentEncoding.String != "" ||
		!strings.HasPrefix(entry.ContentDigest.String, "sha256:") {
		return nil
	}
	return entry
}

func (ix refreshIndexes) readDocument(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	entry := ix.entry(url)
	if entry != nil {
		if entry.ETag.Valid {
			req.Header.Set("If-None-Match", entry.ETag.String)
		}
		if entry.LastModified.Valid {
			req.Header.Set("If-Modified-Since", entry.LastModified.Time.UTC().Format(http.TimeFormat))
		}
	}
	resp, err := ix.m.proxy.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotModified && entry != nil {
		_ = resp.Body.Close()
		if body, ok := ix.storedDocument(ctx, entry); ok {
			return body, nil
		}
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		resp, err = ix.m.proxy.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: upstream returned %d", url, resp.StatusCode)
	}
	return ix.readDocumentBody(resp)
}

func (ix refreshIndexes) readDocumentBody(resp *http.Response) ([]byte, error) {
	encoding := strings.Join(resp.Header.Values("Content-Encoding"), ",")
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return ix.m.proxy.ReadMetadata(resp.Body)
	case "gzip", "x-gzip":
		r, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, err
		}
		defer func() { _ = r.Close() }()
		return ix.m.proxy.ReadMetadata(r)
	default:
		return nil, fmt.Errorf("unsupported content encoding %q", encoding)
	}
}

func (ix refreshIndexes) storedDocument(ctx context.Context, entry *database.MetadataCacheEntry) ([]byte, bool) {
	r, err := ix.m.proxy.Storage.Open(ctx, entry.StoragePath)
	if err != nil {
		return nil, false
	}
	defer func() { _ = r.Close() }()
	body, err := ix.m.proxy.ReadMetadata(r)
	sum := sha256.Sum256(body)
	return body, err == nil && entry.ContentDigest.String == "sha256:"+hex.EncodeToString(sum[:])
}

func (ix refreshIndexes) readIndex(ctx context.Context, indexURL, sum string, parse func(io.Reader) ([]indexFile, error)) ([]indexFile, error) {
	if len(sum) == sha256.Size*2 {
		for _, url := range []string{indexURL, urlDir(indexURL) + "/by-hash/SHA256/" + sum} {
			if entry := ix.entry(url); entry != nil && entry.ContentDigest.String == "sha256:"+sum {
				if files, ok := ix.storedIndex(ctx, entry, indexURL, sum, parse); ok {
					return files, nil
				}
			}
		}
	}
	if ix.storedOnly {
		return nil, fmt.Errorf("%s: %w", indexURL, errIndexNotStored)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, indexURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := ix.m.proxy.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: upstream returned %d", indexURL, resp.StatusCode)
	}
	return parseIndex(indexURL, resp.Body, parse)
}

func (ix refreshIndexes) storedIndex(ctx context.Context, entry *database.MetadataCacheEntry, indexURL, sum string, parse func(io.Reader) ([]indexFile, error)) ([]indexFile, bool) {
	body, err := ix.m.proxy.Storage.Open(ctx, entry.StoragePath)
	if err != nil {
		return nil, false
	}
	defer func() { _ = body.Close() }()
	hash := sha256.New()
	raw := io.TeeReader(&indexLimitReader{r: body, url: indexURL, remaining: maxIndexBytes}, hash)
	files, err := parseIndex(indexURL, raw, parse)
	if err != nil {
		return nil, false
	}
	_, err = io.Copy(io.Discard, raw)
	return files, err == nil && hex.EncodeToString(hash.Sum(nil)) == sum
}

func parseIndex(indexURL string, body io.Reader, parse func(io.Reader) ([]indexFile, error)) ([]indexFile, error) {
	r, err := decompressByName(indexURL, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return parse(&indexLimitReader{r: r, url: indexURL, remaining: maxIndexBytes})
}

// maxIndexBytes bounds an index once decompressed. Debian's largest
// Packages files are under 100 MB and Fedora's primary.xml under 200 MB.
var maxIndexBytes int64 = 512 << 20

// indexLimitReader fails once more than maxIndexBytes have been read, so an
// oversized index fails rather than looking complete.
type indexLimitReader struct {
	r         io.Reader
	url       string
	remaining int64
}

func (l *indexLimitReader) Read(p []byte) (int, error) {
	if int64(len(p)) > l.remaining+1 {
		p = p[:l.remaining+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.remaining {
		return int(l.remaining), fmt.Errorf("%s: index larger than %d bytes", l.url, maxIndexBytes)
	}
	l.remaining -= int64(n)
	return n, err
}

// urlDir returns a URL without its last path segment. path.Dir would fold
// the slashes after the scheme.
func urlDir(u string) string {
	return u[:strings.LastIndex(u, "/")]
}

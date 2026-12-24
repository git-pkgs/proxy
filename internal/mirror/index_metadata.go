package mirror

import (
	"context"
	"fmt"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/vers"
)

// ReadsIndexMetadata reports whether the packages of an ecosystem are
// described by repository indexes rather than by a registry.
func ReadsIndexMetadata(ecosystem string) bool {
	return ecosystem == "deb" || ecosystem == "rpm"
}

// indexedPackage is the newest file an index lists for a package.
type indexedPackage struct {
	version string
	file    indexFile
}

// indexMetadata collects what indexes say about the files due a lookup.
type indexMetadata struct {
	ix       osIndex
	versions map[string]*database.VersionMetadata
	packages map[string]indexedPackage
}

// StoreIndexMetadata stores what the repository indexes in the metadata
// cache say about the cached deb or rpm files whose package or version has
// no lookup stored since before: the summary, homepage and license of each
// package's newest listed version, and each cached version's own license
// and time. A file no cached index lists is recorded as looked up with
// nothing found. Indexes are read from the cache alone, so a repository
// whose index no client fetched through the proxy is left out.
func (m *Mirror) StoreIndexMetadata(ctx context.Context, ecosystem string, before time.Time) error {
	if !ReadsIndexMetadata(ecosystem) {
		return fmt.Errorf("%s packages are not described by a repository index", ecosystem)
	}
	ix := osIndexes[ecosystem]
	due, err := m.db.FilesDueLookup(ix.ecosystem, before)
	if err != nil || len(due) == 0 {
		return err
	}
	docs, err := m.db.RecentMetadataDocuments(ix.metaEcosystem, time.Time{})
	if err != nil {
		return fmt.Errorf("listing %s indexes: %w", ix.metaEcosystem, err)
	}
	reader := refreshIndexes{m: m, ecosystem: ix.metaEcosystem, keys: make(map[string]string, len(docs)), storedOnly: true}
	for _, doc := range docs {
		reader.keys[doc.UpstreamURL] = doc.Name
	}

	found := indexMetadata{ix: ix, versions: map[string]*database.VersionMetadata{}, packages: map[string]indexedPackage{}}
	upstreams := ix.upstreams(m)
	seen := map[string]bool{}
	for _, doc := range docs {
		if err := ctx.Err(); err != nil {
			return err
		}
		base, ok := ix.base(doc.UpstreamURL)
		if !ok || seen[urlDir(doc.UpstreamURL)] || !belowUpstream(base, upstreams) {
			continue
		}
		cached, byRel := dueUnder(ix, base, due)
		if len(cached) == 0 {
			continue
		}
		body, ok := reader.storedBody(ctx, doc.UpstreamURL)
		if !ok {
			continue
		}
		seen[urlDir(doc.UpstreamURL)] = true
		files, err := ix.files(ctx, reader, doc.UpstreamURL, body, cached)
		if err != nil {
			m.logger.Debug("index not read for package metadata", "index", doc.UpstreamURL, "error", err)
			continue
		}
		found.add(files, cached, byRel)
	}
	return m.storeIndexMetadata(due, found)
}

// dueUnder returns the files due a lookup below base, as the index readers
// take them and by their path below base.
func dueUnder(ix osIndex, base string, due []database.LookupFile) ([]cachedOSFile, map[string]database.LookupFile) {
	used := make([]database.UsedPackage, len(due))
	byURL := make(map[string]database.LookupFile, len(due))
	for i, f := range due {
		used[i] = database.UsedPackage{PURL: f.PackagePURL, Files: []database.UsedFile{{UpstreamURL: f.UpstreamURL}}}
		byURL[f.UpstreamURL] = f
	}
	cached := ix.cachedUnder(base, used)
	byRel := make(map[string]database.LookupFile, len(cached))
	for _, c := range cached {
		byRel[c.rel] = byURL[c.file.UpstreamURL]
	}
	return cached, byRel
}

// add records what files, the listing of one index, say about cached.
func (found *indexMetadata) add(files []indexFile, cached []cachedOSFile, byRel map[string]database.LookupFile) {
	packagePURL := make(map[string]string, len(cached))
	for _, c := range cached {
		packagePURL[c.name] = byRel[c.rel].PackagePURL
	}
	for _, f := range files {
		if due, ok := byRel[f.Path]; ok {
			found.versions[due.VersionPURL] = &database.VersionMetadata{License: f.License, PublishedAt: f.Published}
		}
		name, version, _ := found.ix.pathIdentity(f.Path)
		purl, ok := packagePURL[name]
		if !ok {
			continue
		}
		if newest, ok := found.packages[purl]; !ok || vers.CompareWithScheme(version, newest.version, found.ix.scheme) > 0 {
			found.packages[purl] = indexedPackage{version: version, file: f}
		}
	}
}

func (m *Mirror) storeIndexMetadata(due []database.LookupFile, found indexMetadata) error {
	now := time.Now()
	stored := map[string]bool{}
	for _, f := range due {
		if !stored[f.PackagePURL] {
			stored[f.PackagePURL] = true
			var meta *database.PackageMetadata
			if newest, ok := found.packages[f.PackagePURL]; ok {
				meta = &database.PackageMetadata{
					LatestVersion: newest.version,
					License:       newest.file.License,
					Description:   newest.file.Summary,
					Homepage:      newest.file.Homepage,
				}
			}
			if err := m.db.StorePackageLookup(f.PackagePURL, meta, now); err != nil {
				return err
			}
		}
		if !stored[f.VersionPURL] {
			stored[f.VersionPURL] = true
			if err := m.db.StoreVersionLookup(f.VersionPURL, found.versions[f.VersionPURL], now); err != nil {
				return err
			}
		}
	}
	return nil
}

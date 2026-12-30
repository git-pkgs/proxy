package mirror

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"
)

func TestStoreIndexMetadataFromCachedRPMIndex(t *testing.T) {
	m, _, idx := setupIndexRefresh(t)
	const base = "/fedora/updates/40/Everything/x86_64"
	const primaryPath = "repodata/aaaa-primary.xml.gz"
	pkg := func(rel, license string) string {
		return `<package type="rpm"><name>curl</name><arch>x86_64</arch>` +
			`<summary>A utility for getting files from remote servers</summary><url>https://curl.se/</url>` +
			`<time file="1718000000" build="1717000000"/>` +
			`<location href="Packages/c/curl-8.6.0-` + rel + `.fc40.x86_64.rpm"/>` +
			`<format><rpm:license>` + license + `</rpm:license></format></package>`
	}
	index := gzipped(t, `<metadata xmlns="http://linux.duke.edu/metadata/common" xmlns:rpm="http://linux.duke.edu/metadata/rpm">`+
		pkg("10", "MIT")+pkg("11", "curl")+`</metadata>`)
	idx.set(base+"/repodata/repomd.xml", fmt.Appendf(nil,
		`<repomd><data type="primary"><checksum type="sha256">%x</checksum><location href="%s"/></data></repomd>`, sha256.Sum256(index), primaryPath))
	idx.set(base+"/"+primaryPath, index)
	clientFetchesCurl(t, m, "rpm", idx.URL+base+"/repodata/repomd.xml",
		"rpm", "8.6.0-10.fc40", "updates/40/Everything/x86_64/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm", idx.URL+base+"/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm")
	cacheIndex(t, m, "rpm", idx.URL+base+"/"+primaryPath)
	idx.resetRequests()

	if err := m.StoreIndexMetadata(t.Context(), "rpm", time.Now()); err != nil {
		t.Fatal(err)
	}
	idx.checkRequests(t)

	stored, err := m.db.GetPackageByPURL("pkg:rpm/curl")
	if err != nil || stored == nil {
		t.Fatalf("package = %v, %v", stored, err)
	}
	// The package is described by the newest version the index lists.
	if stored.LatestVersion.String != "8.6.0-11.fc40" || stored.License.String != "curl" ||
		stored.Description.String != "A utility for getting files from remote servers" ||
		stored.Homepage.String != "https://curl.se/" || !stored.EnrichedAt.Valid {
		t.Errorf("package = %+v", stored)
	}
	ver, err := m.db.GetVersionByPURL("pkg:rpm/curl@8.6.0-10.fc40")
	if err != nil || ver == nil {
		t.Fatalf("version = %v, %v", ver, err)
	}
	if ver.License.String != "MIT" || !ver.PublishedAt.Time.Equal(time.Unix(1718000000, 0)) || !ver.EnrichedAt.Valid {
		t.Errorf("version = %+v, want the cached version's own license and file time", ver)
	}
}

func TestStoreIndexMetadataFromCachedDebianIndex(t *testing.T) {
	m, _, idx := setupIndexRefresh(t)
	const release = "/debian/dists/stable/InRelease"
	const packages = "/debian/dists/stable/main/binary-amd64/Packages.gz"
	const file = "pool/main/c/curl/curl_1.0-1_amd64.deb"
	index := gzipped(t, "Package: curl\nVersion: 1.0-1\nHomepage: https://curl.se/\n"+
		"Description: command line tool for transferring data\n It supports many protocols.\nFilename: "+file+"\n\n"+
		"Package: curl\nVersion: 1.0-2\nDescription: command line tool, newer\nFilename: pool/main/c/curl/curl_1.0-2_amd64.deb\n\n")
	idx.set(release, fmt.Appendf(nil, "Suite: stable\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n", sha256.Sum256(index), len(index)))
	idx.set(packages, index)
	clientFetchesCurl(t, m, "debian", idx.URL+release, "deb", "1.0-1", file, idx.URL+"/debian/"+file)
	cacheIndex(t, m, "debian", idx.URL+packages)
	idx.resetRequests()

	if err := m.StoreIndexMetadata(t.Context(), "deb", time.Now()); err != nil {
		t.Fatal(err)
	}
	idx.checkRequests(t)

	stored, err := m.db.GetPackageByPURL("pkg:deb/curl")
	if err != nil || stored == nil {
		t.Fatalf("package = %v, %v", stored, err)
	}
	if stored.LatestVersion.String != "1.0-2" || stored.Description.String != "command line tool, newer" ||
		stored.License.Valid || !stored.EnrichedAt.Valid {
		t.Errorf("package = %+v", stored)
	}
	ver, err := m.db.GetVersionByPURL("pkg:deb/curl@1.0-1")
	if err != nil || ver == nil || !ver.EnrichedAt.Valid {
		t.Errorf("version = %+v, %v; want it recorded as looked up", ver, err)
	}
}

// A package whose index isn't in the cache is recorded as looked up with
// nothing found, and the index is not fetched for it.
func TestStoreIndexMetadataWithoutCachedIndex(t *testing.T) {
	m, _, idx := setupIndexRefresh(t)
	const release = "/debian/dists/stable/InRelease"
	const file = "pool/main/c/curl/curl_1.0-1_amd64.deb"
	index := gzipped(t, "Package: curl\nDescription: command line tool\nFilename: "+file+"\n\n")
	idx.set(release, fmt.Appendf(nil, "Suite: stable\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n", sha256.Sum256(index), len(index)))
	idx.set("/debian/dists/stable/main/binary-amd64/Packages.gz", index)
	clientFetchesCurl(t, m, "debian", idx.URL+release, "deb", "1.0-1", file, idx.URL+"/debian/"+file)
	idx.resetRequests()

	if err := m.StoreIndexMetadata(t.Context(), "deb", time.Now()); err != nil {
		t.Fatal(err)
	}
	idx.checkRequests(t)

	stored, err := m.db.GetPackageByPURL("pkg:deb/curl")
	if err != nil || stored == nil || stored.Description.Valid || !stored.EnrichedAt.Valid {
		t.Errorf("package = %+v, %v; want no description and enriched_at set", stored, err)
	}

	// With a lookup stored, the package is no longer due one.
	due, err := m.db.FilesDueLookup("deb", time.Now().Add(-time.Hour))
	if err != nil || len(due) != 0 {
		t.Errorf("files due a lookup = %v, %v; want none", due, err)
	}
}

// apt fetches no binary-all index from Debian, whose other indexes list the
// files for every architecture.
func TestStoreIndexMetadataSkipsDebianIndexesNotCached(t *testing.T) {
	m, _, idx := setupIndexRefresh(t)
	const release = "/debian/dists/stable/InRelease"
	const packages = "/debian/dists/stable/main/binary-amd64/Packages.gz"
	const file = "pool/main/c/curl/curl_1.0-1_all.deb"
	index := gzipped(t, "Package: curl\nDescription: command line tool\nFilename: "+file+"\n\n")
	idx.set(release, fmt.Appendf(nil, "Suite: stable\nSHA256:\n %x %d main/binary-amd64/Packages.gz\n %x %d main/binary-all/Packages.gz\n",
		sha256.Sum256(index), len(index), sha256.Sum256(index), len(index)))
	idx.set(packages, index)
	clientFetchesCurl(t, m, "debian", idx.URL+release, "deb", "1.0-1", file, idx.URL+"/debian/"+file)
	cacheIndex(t, m, "debian", idx.URL+packages)
	idx.resetRequests()

	if err := m.StoreIndexMetadata(t.Context(), "deb", time.Now()); err != nil {
		t.Fatal(err)
	}
	idx.checkRequests(t)

	stored, err := m.db.GetPackageByPURL("pkg:deb/curl")
	if err != nil || stored == nil || stored.Description.String != "command line tool" {
		t.Errorf("package = %+v, %v; want the description of the cached index", stored, err)
	}
}

// A version cached later from another repository is described without the
// package losing the newer version the first repository lists.
func TestStoreIndexMetadataReadsEveryRepositoryOfAPackage(t *testing.T) {
	m, _, idx := setupIndexRefresh(t)
	cacheTree := func(below, version string) {
		base := "/fedora/" + below
		primaryPath := "repodata/" + version + "-primary.xml.gz"
		rpmFile := "Packages/c/curl-" + version + ".x86_64.rpm"
		index := gzipped(t, `<metadata xmlns="http://linux.duke.edu/metadata/common"><package type="rpm"><name>curl</name><arch>x86_64</arch>`+
			`<summary>curl `+version+`</summary><location href="`+rpmFile+`"/></package></metadata>`)
		idx.set(base+"/repodata/repomd.xml", fmt.Appendf(nil,
			`<repomd><data type="primary"><checksum type="sha256">%x</checksum><location href="%s"/></data></repomd>`, sha256.Sum256(index), primaryPath))
		idx.set(base+"/"+primaryPath, index)
		clientFetchesCurl(t, m, "rpm", idx.URL+base+"/repodata/repomd.xml", "rpm", version, below+"/"+rpmFile, idx.URL+base+"/"+rpmFile)
		cacheIndex(t, m, "rpm", idx.URL+base+"/"+primaryPath)
	}
	before := time.Now().Add(-time.Hour)

	cacheTree("updates/40/Everything/x86_64", "8.6.0-11.fc40")
	if err := m.StoreIndexMetadata(t.Context(), "rpm", before); err != nil {
		t.Fatal(err)
	}
	cacheTree("releases/40/Everything/x86_64/os", "8.6.0-1.fc40")
	if err := m.StoreIndexMetadata(t.Context(), "rpm", before); err != nil {
		t.Fatal(err)
	}

	stored, err := m.db.GetPackageByPURL("pkg:rpm/curl")
	if err != nil || stored == nil {
		t.Fatalf("package = %v, %v", stored, err)
	}
	if stored.LatestVersion.String != "8.6.0-11.fc40" || stored.Description.String != "curl 8.6.0-11.fc40" {
		t.Errorf("package = %+v, want it still described by 8.6.0-11.fc40", stored)
	}
	ver, err := m.db.GetVersionByPURL("pkg:rpm/curl@8.6.0-1.fc40")
	if err != nil || ver == nil || !ver.EnrichedAt.Valid {
		t.Errorf("version = %+v, %v; want the older version recorded as looked up", ver, err)
	}
}

func TestStoreIndexMetadataRefusesOtherEcosystems(t *testing.T) {
	m, _, _ := setupIndexRefresh(t)
	if err := m.StoreIndexMetadata(t.Context(), "npm", time.Now()); err == nil {
		t.Error("npm accepted, which has no repository index")
	}
}

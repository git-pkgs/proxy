package mirror

import "testing"

// An index a client fetched before an upstream was changed stays in the
// metadata cache. A refresh must not read it: it would fetch packages from
// an address that is no longer configured.
func TestRefreshSkipsIndexesOfUpstreamsNoLongerConfigured(t *testing.T) {
	apkIndex := func(version string) []byte { return apkIndexArchive(t, "P:curl\nV:"+version+"\nA:aarch64\n\n") }
	debPackages := func(version string) []byte {
		return []byte("Package: curl\nVersion: " + version + "\nArchitecture: amd64\nFilename: pool/main/c/curl/curl_" + version + "_amd64.deb\n\n")
	}
	rpmPrimary := func(rel string) []byte {
		return gzipped(t, `<metadata xmlns="http://linux.duke.edu/metadata/common"><package type="rpm"><name>curl</name><arch>x86_64</arch>`+
			`<location href="Packages/c/curl-8.6.0-`+rel+`.fc40.x86_64.rpm"/></package></metadata>`)
	}
	for _, tt := range []struct {
		name string
		// cache caches an index and a curl package below old, then lists
		// a newer curl in the index.
		cache func(t *testing.T, m *Mirror, idx *indexServer, old string)
		// repoint configures the ecosystem's upstream as url.
		repoint func(m *Mirror, url string)
	}{
		{
			"alpine",
			func(t *testing.T, m *Mirror, idx *indexServer, old string) {
				dir := old + "/v3.20/main/aarch64"
				idx.set(dir+"/APKINDEX.tar.gz", apkIndex("8.9.0-r0"))
				clientFetchesCurl(t, m, "alpine", idx.URL+dir+"/APKINDEX.tar.gz",
					"alpine", "8.9.0-r0", "edge/v3.20/main/aarch64/curl-8.9.0-r0.apk", idx.URL+dir+"/curl-8.9.0-r0.apk")
				idx.set(dir+"/APKINDEX.tar.gz", apkIndex("8.9.1-r0"))
			},
			func(m *Mirror, url string) { m.APKRepositories = map[string]string{"edge": url} },
		},
		{
			"debian",
			func(t *testing.T, m *Mirror, idx *indexServer, old string) {
				idx.set(old+"/dists/trixie/InRelease", []byte("SHA256:\n 0000 1 main/binary-amd64/Packages\n"))
				idx.set(old+"/dists/trixie/main/binary-amd64/Packages", debPackages("8.14.1-1"))
				clientFetchesCurl(t, m, "debian", idx.URL+old+"/dists/trixie/InRelease",
					"deb", "8.14.1-1", "pool/main/c/curl/curl_8.14.1-1_amd64.deb", idx.URL+old+"/pool/main/c/curl/curl_8.14.1-1_amd64.deb")
				idx.set(old+"/dists/trixie/main/binary-amd64/Packages", debPackages("8.14.1-2"))
			},
			func(m *Mirror, url string) { m.DebianUpstream = url },
		},
		{
			"debian repository",
			func(t *testing.T, m *Mirror, idx *indexServer, old string) {
				idx.set(old+"/dists/trixie/InRelease", []byte("SHA256:\n 0000 1 main/binary-amd64/Packages\n"))
				idx.set(old+"/dists/trixie/main/binary-amd64/Packages", debPackages("8.14.1-1"))
				clientFetchesCurl(t, m, "debian", idx.URL+old+"/dists/trixie/InRelease",
					"deb", "8.14.1-1", "extra/pool/main/c/curl/curl_8.14.1-1_amd64.deb", idx.URL+old+"/pool/main/c/curl/curl_8.14.1-1_amd64.deb")
				idx.set(old+"/dists/trixie/main/binary-amd64/Packages", debPackages("8.14.1-2"))
			},
			func(m *Mirror, url string) { m.DebianRepositories = map[string]string{"extra": url} },
		},
		{
			"rpm",
			func(t *testing.T, m *Mirror, idx *indexServer, old string) {
				base := old + "/updates/40/Everything/x86_64"
				idx.set(base+"/repodata/repomd.xml", []byte(`<repomd><data type="primary"><location href="repodata/primary.xml.gz"/></data></repomd>`))
				idx.set(base+"/repodata/primary.xml.gz", rpmPrimary("10"))
				clientFetchesCurl(t, m, "rpm", idx.URL+base+"/repodata/repomd.xml",
					"rpm", "8.6.0-10.fc40", "updates/40/Everything/x86_64/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm", idx.URL+base+"/Packages/c/curl-8.6.0-10.fc40.x86_64.rpm")
				idx.set(base+"/repodata/primary.xml.gz", rpmPrimary("11"))
			},
			func(m *Mirror, url string) { m.RPMUpstream = url },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, fetcher, idx := setupIndexRefresh(t)
			tt.repoint(m, idx.URL+"/old")
			tt.cache(t, m, idx, "/old")
			fetcher.reset()

			// A trailing slash is the same upstream, and a refresh reads it.
			tt.repoint(m, idx.URL+"/old/")
			if progress := refreshOnce(t, m); progress.Completed != 1 || progress.Failed != 0 {
				t.Fatalf("configured: progress = %+v, fetched %v; want one mirrored", progress, fetcher.fetched())
			}
		})
		t.Run(tt.name+" repointed", func(t *testing.T) {
			m, fetcher, idx := setupIndexRefresh(t)
			tt.repoint(m, idx.URL+"/older")
			tt.cache(t, m, idx, "/older")
			fetcher.reset()

			// The new address is a prefix of the old one, but another upstream.
			tt.repoint(m, idx.URL+"/old")
			if progress := refreshOnce(t, m); progress.Completed != 0 || progress.Failed != 0 || len(fetcher.fetched()) != 0 {
				t.Errorf("repointed: progress = %+v, fetched %v; want nothing", progress, fetcher.fetched())
			}
		})
	}
}

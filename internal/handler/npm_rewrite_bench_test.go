package handler

import (
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/npm/npmbench"
)

func BenchmarkNPMRewriteMetadata(b *testing.B) {
	body := npmbench.Packument(5000)
	h := &NPMHandler{proxy: testProxy(), proxyURL: "http://proxy.example"}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := h.rewriteMetadataKeeping("big", body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNPMCachedVersionData(b *testing.B) {
	body := npmbench.Packument(5000)
	u := newStreamUpstream(b, string(body))
	p, _, _, _ := setupTestProxy(b)
	p.CacheMetadata = true
	p.MetadataTTL = time.Hour
	h := NewNPMHandler(p, "http://proxy.example", u.URL)
	registry, key := h.sourceFor("big")
	url := registry + "/big"
	if _, err := h.versionData(b.Context(), "big", url, key, "1.0.2500"); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		data, err := h.versionData(b.Context(), "big", url, key, "1.0.2500")
		if err != nil {
			b.Fatal(err)
		}
		if data.published == "" || npmEntryTarball(data.entry) != "https://registry.npmjs.org/big/-/big-1.0.2500.tgz" {
			b.Fatal("missing tarball or publish time")
		}
	}
}

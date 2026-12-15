package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/denylist"
)

func setTestDenylistEntries(t testing.TB, p *Proxy, entries ...denylist.Entry) {
	t.Helper()
	var err error
	if p.Denylist, err = denylist.New(entries); err != nil {
		t.Fatal(err)
	}
}

// TestNPMDenylistRange checks that a range removes every version in it from
// a packument, prereleases included, and moves latest off them.
func TestNPMDenylistRange(t *testing.T) {
	p := testProxy()
	setTestDenylistEntries(t, p, denylist.Entry{PURL: "pkg:npm/@scope/demo", Vers: "vers:npm/>=1.2.0|<1.4.0"})
	h := NewNPMHandler(p, "https://proxy.example", "")
	if !p.mustFilterMetadata("npm", "@scope/demo") || p.mustFilterMetadata("npm", "other") {
		t.Fatal("mustFilterMetadata doesn't follow the range's package")
	}
	body := `{"versions":{"1.1.0":{},"1.2.0":{},"1.3.0-beta.1":{},"1.3.9":{},"1.4.0":{}},` +
		`"time":{"created":"2020-01-01T00:00:00Z","1.1.0":"2020-01-01T00:00:00Z","1.3.9":"2021-01-01T00:00:00Z"},` +
		`"dist-tags":{"latest":"1.3.9","beta":"1.3.0-beta.1","old":"1.1.0"}}`
	out, kept, err := h.rewriteMetadataKeeping("@scope/demo", []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Versions map[string]any    `json:"versions"`
		Time     map[string]string `json:"time"`
		Tags     map[string]string `json:"dist-tags"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.2.0", "1.3.0-beta.1", "1.3.9"} {
		if _, ok := doc.Versions[version]; ok {
			t.Errorf("denied version %s kept", version)
		}
	}
	if len(doc.Versions) != 2 || len(kept) != 2 {
		t.Errorf("versions = %v, kept = %v", doc.Versions, kept)
	}
	if doc.Time["created"] == "" || doc.Time["1.3.9"] != "" {
		t.Errorf("time = %v", doc.Time)
	}
	// As for an exact entry, latest moves to the highest stable version left.
	if doc.Tags["latest"] != "1.4.0" || doc.Tags["beta"] != "" || doc.Tags["old"] != "1.1.0" {
		t.Errorf("dist-tags = %v", doc.Tags)
	}
	if _, err := h.rewriteNPMVersionFromPackument("@scope/demo", "1.3.9", []byte(body)); !errors.Is(err, ErrVersionDenied) || !strings.Contains(err.Error(), "pkg:npm/%40scope/demo@1.3.9") {
		t.Errorf("version metadata error = %v, want ErrVersionDenied naming pkg:npm/%%40scope/demo@1.3.9", err)
	}
}

func TestCargoDenylistRange(t *testing.T) {
	p := testProxy()
	setTestDenylistEntries(t, p, denylist.Entry{PURL: "pkg:cargo/demo", Vers: "vers:cargo/>=2.0.0"})
	h := &CargoHandler{proxy: p}
	input := "{\"name\":\"demo\",\"vers\":\"1.0.0\"}\n{\"name\":\"demo\",\"vers\":\"2.0.0\"}\n{\"name\":\"demo\",\"vers\":\"3.0.0-rc.1\"}\n"
	w := httptest.NewRecorder()
	h.applyCooldownFiltering(w, []byte(input))
	if w.Body.String() != "{\"name\":\"demo\",\"vers\":\"1.0.0\"}\n" {
		t.Fatalf("index: %s", w.Body.String())
	}
}

func TestPyPIDenylistRangeSimple(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body string }{
		{"html", "text/html", `<html><a href="https://files.pythonhosted.org/packages/a/b/zope_interface-5.9.tar.gz">zope_interface-5.9.tar.gz</a>` +
			`<a href="https://files.pythonhosted.org/packages/a/b/zope_interface-6.1-py3-none-any.whl">zope_interface-6.1-py3-none-any.whl</a>` +
			`<a href="https://files.pythonhosted.org/packages/a/b/zope.interface-7.0rc1.tar.gz">zope.interface-7.0rc1.tar.gz</a></html>`},
		{"json", pypiSimpleJSON, `{"meta":{"api-version":"1.1"},"name":"zope-interface","versions":["5.9","6.1","7.0rc1"],"files":[` +
			`{"filename":"zope_interface-5.9.tar.gz","url":"https://files.pythonhosted.org/packages/a/b/zope_interface-5.9.tar.gz"},` +
			`{"filename":"zope_interface-6.1-py3-none-any.whl","url":"https://files.pythonhosted.org/packages/a/b/zope_interface-6.1-py3-none-any.whl"},` +
			`{"filename":"zope.interface-7.0rc1.tar.gz","url":"https://files.pythonhosted.org/packages/a/b/zope.interface-7.0rc1.tar.gz"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p := setupPyPIHandler(t, func(r *http.Request) (*http.Response, error) {
				return pypiHTTPResponse(r, tc.contentType, tc.body), nil
			})
			setTestDenylistEntries(t, p, denylist.Entry{PURL: "pkg:pypi/zope.interface", Vers: "vers:pypi/>=6"})
			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/simple/zope-interface/", nil))
			body := w.Body.String()
			if w.Code != http.StatusOK || strings.Contains(body, "6.1") || strings.Contains(body, "7.0rc1") || !strings.Contains(body, "5.9") {
				t.Fatalf("status=%d body=%s", w.Code, body)
			}
		})
	}
}

func TestPyPIDenylistRangeJSONMetadata(t *testing.T) {
	p := testProxy()
	setTestDenylistEntries(t, p, denylist.Entry{PURL: "pkg:pypi/demo", Vers: "vers:pypi/<2"})
	h := NewPyPIHandlerWithUpstreams(p, "https://proxy.example", "", "")
	body := `{"info":{"name":"Demo","version":"2.0.0"},"releases":{"1.0.0":[],"1.5.0":[],"2.0.0":[]},"urls":[]}`
	out, _, err := h.rewriteJSONMetadata([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		Releases map[string]any `json:"releases"`
	}
	if err := json.Unmarshal(out, &metadata); err != nil {
		t.Fatal(err)
	}
	if len(metadata.Releases) != 1 || metadata.Releases["2.0.0"] == nil {
		t.Fatalf("releases = %v", metadata.Releases)
	}
}

func TestDenylistRangeBlocksDownloadWithReason(t *testing.T) {
	p, db, store, _ := setupTestProxy(t)
	seedPackage(t, db, store, "npm", "demo", "1.3.0", "demo-1.3.0.tgz", "cached content")
	setTestDenylistEntries(t, p, denylist.Entry{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.4.0", Reason: "maintainer account compromised"})
	w := httptest.NewRecorder()
	NewNPMHandler(p, "http://proxy.test", "").Routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/demo/-/demo-1.3.0.tgz", nil))
	want := "package version blocked by denylist: pkg:npm/demo@1.3.0 (reason: maintainer account compromised)"
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestCRANDenylistRangeBinaries checks that a range compares CRAN binaries
// by their release version, cached under a qualified one or not.
func TestCRANDenylistRangeBinaries(t *testing.T) {
	proxy, db, store, _ := setupTestProxy(t)
	seedPackageWithPURL(t, db, store, "cran", "dplyr", "1.1.0_windows_4.3", "dplyr_1.1.0.zip", "cran binary")
	seedPackageWithPURL(t, db, store, "cran", "dplyr", "1.0.0_windows_4.3", "dplyr_1.0.0.zip", "older binary")
	setTestDenylistEntries(t, proxy, denylist.Entry{PURL: "pkg:cran/dplyr", Vers: "vers:cran/>=1.1.0"})
	srv := httptest.NewServer(NewCRANHandler(proxy, "http://localhost").Routes())
	defer srv.Close()
	for path, want := range map[string]int{
		"/bin/windows/contrib/4.3/dplyr_1.1.0.zip": http.StatusForbidden,
		"/bin/windows/contrib/4.3/dplyr_1.0.0.zip": http.StatusOK,
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
}

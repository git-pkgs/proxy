package denylist

import (
	"strings"
	"testing"
)

func TestRanges(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:npm/%40scope/demo", Vers: "vers:npm/>=1.2.0|<1.4.0", Reason: "maintainer account compromised"},
		{PURL: "pkg:npm/everything", Vers: "vers:npm/*"},
		{PURL: "pkg:cargo/serde", Vers: "vers:cargo/>=2.0.0"},
		{PURL: "pkg:pypi/My_Package", Vers: "vers:pypi/>=2.0|<3"},
		{PURL: "pkg:gem/nokogiri", Vers: "vers:gem/>=1.16.0|<1.17"},
		{PURL: "pkg:golang/example.com/mod", Vers: "vers:golang/>=v1.2.0|<v1.3.0"},
		{PURL: "pkg:deb/debian/curl", Vers: "vers:deb/>=8.5.0-2|<8.6"},
		{PURL: "pkg:conda/numpy?channel=conda-forge", Vers: "vers:conda/>=2"},
		{PURL: "pkg:maven/com.example/lib", Vers: "vers:maven/>=1.0|<2.0|!=1.5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{
		"pkg:npm/%40scope/demo@1.2.0", "pkg:npm/@scope/demo@1.3.9",
		// Prereleases are in a range by SemVer order, unlike npm's rules
		// for dependency ranges.
		"pkg:npm/%40scope/demo@1.3.0-beta.1", "pkg:npm/everything@0.0.1-rc.1", "pkg:npm/everything@999.0.0",
		"pkg:cargo/serde@2.0.0", "pkg:cargo/serde@3.0.0-alpha",
		"pkg:pypi/my-package@2.0", "pkg:pypi/my.package@2.5.0", "pkg:pypi/my-package@2.9rc1",
		// Prereleases of an exclusive upper bound come before it in PEP
		// 440 order, though a <3 specifier leaves them out.
		"pkg:pypi/my-package@3.0rc1", "pkg:pypi/my-package@3.dev1", "pkg:pypi/my-package@3.0a1.dev2",
		"pkg:gem/nokogiri@1.16.0", "pkg:gem/nokogiri@1.16.5-x86_64-linux",
		"pkg:golang/example.com/mod@v1.2.5",
		"pkg:deb/curl@8.5.0-3", "pkg:deb/ubuntu/curl@1:8.5.1-1",
		"pkg:conda/numpy@2.1.0?channel=conda-forge",
		"pkg:maven/com.example/lib@1.4",
	} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
	for _, value := range []string{
		"pkg:npm/%40scope/demo@1.1.9", "pkg:npm/%40scope/demo@1.4.0", "pkg:npm/demo@1.3.0",
		// Not versions, which a bounded range can't order: npm's time map
		// has these keys.
		"pkg:npm/%40scope/demo@created", "pkg:npm/%40scope/demo@modified", "pkg:npm/everything",
		"pkg:cargo/serde@1.9.9",
		"pkg:pypi/my-package@1.9", "pkg:pypi/my-package@2.0rc1", "pkg:pypi/my-package@3.0", "pkg:pypi/my-package@3.0.post1",
		// A platform gem is compared by its version: RubyGems would count
		// 1.17.0-x86_64-linux as a prerelease of 1.17.0, inside <1.17.
		"pkg:gem/nokogiri@1.15.9", "pkg:gem/nokogiri@1.17.0-x86_64-linux",
		"pkg:golang/example.com/mod@v1.3.0",
		"pkg:deb/curl@8.5.0-1", "pkg:deb/curl@8.6.0-1",
		"pkg:conda/numpy@2.1.0?channel=defaults", "pkg:conda/numpy@1.26.4?channel=conda-forge",
		"pkg:maven/com.example/lib@1.5", "pkg:maven/com.example/lib@2.0",
	} {
		if p.Denied(value) {
			t.Errorf("unexpected denial: %s", value)
		}
	}
	if reason, denied := p.Reason("pkg:npm/%40scope/demo@1.3.0"); !denied || reason != "maintainer account compromised" {
		t.Errorf("Reason = %q, %t", reason, denied)
	}
	for _, pkg := range []string{"pkg:npm/@scope/demo", "pkg:pypi/my.package", "pkg:conda/numpy?channel=conda-forge"} {
		if !p.Covers(pkg) {
			t.Errorf("Covers(%s) = false", pkg)
		}
	}
	if p.Covers("pkg:npm/demo") || p.Covers("pkg:conda/numpy") {
		t.Error("Covers matched a package without entries")
	}
}

// TestExactEntriesComeFirst checks that a version both an exact entry and a
// range name reports the exact entry's reason.
func TestExactEntriesComeFirst(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.0.0", Reason: "range"},
		{PURL: "pkg:npm/demo@1.2.0", Reason: "exact"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.1.0", Reason: "second range"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"pkg:npm/demo@1.2.0": "exact",
		"pkg:npm/demo@1.3.0": "range",
	} {
		if reason, _ := p.Reason(value); reason != want {
			t.Errorf("Reason(%s) = %q, want %q", value, reason, want)
		}
	}
}

func TestInvalidRanges(t *testing.T) {
	for _, entry := range []Entry{
		{PURL: "pkg:npm/demo@1.0.0", Vers: "vers:npm/>=1.0.0"},
		{PURL: "pkg:npm/demo", Vers: ">=1.0.0"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>="},
		// Bounds that aren't versions of the scheme, such as a typo.
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.0.0|garbage<"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.4.O"},
		{PURL: "pkg:pypi/demo", Vers: "vers:pypi/!=foo"},
		{PURL: "pkg:npm/demo", Vers: "vers:pypi/>=1.0"},
		{PURL: "pkg:npm/demo?arch=x86", Vers: "vers:npm/>=1.0.0"},
		{PURL: "pkg:npm/demo#src", Vers: "vers:npm/>=1.0.0"},
		{PURL: "pkg:rubygems/rake", Vers: "vers:gem/>=13"},
		{PURL: "pkg:deb/curl", Vers: "vers:deb/>=1:8.5.0"},
		{PURL: "pkg:rpm/curl", Vers: "vers:rpm/<1:8.5.0"},
		// Go versions are checked with the "v", which bounds must give.
		{PURL: "pkg:golang/example.com/mod", Vers: "vers:golang/>=1.2.0|<1.4.0"},
		{PURL: "pkg:golang/example.com/mod", Vers: "vers:golang/>=v1.2.0|!=1.3.0"},
		// These types order a version with a "v" apart from one without.
		{PURL: "pkg:maven/org.example/demo", Vers: "vers:maven/>=v1.0.0|<v2.0.0"},
		{PURL: "pkg:maven/org.example/demo", Vers: "vers:maven/>=1.0.0|<V2.0.0"},
		{PURL: "pkg:rpm/curl", Vers: "vers:rpm/>=8.0|!=v8.5.0"},
		{PURL: "pkg:alpm/arch/demo", Vers: "vers:alpm/>=v1.0.0|<v2.0.0"},
		{PURL: "pkg:conan/demo", Vers: "vers:conan/>=v1.0.0|<v2.0.0"},
	} {
		t.Run(entry.PURL+" "+entry.Vers, func(t *testing.T) {
			if _, err := New([]Entry{entry}); err == nil {
				t.Fatal("invalid range accepted")
			}
		})
	}
}

// TestRangeBoundsWithV checks that a bound with a "v" still blocks versions
// without it where the scheme compares the two as equal.
func TestRangeBoundsWithV(t *testing.T) {
	for _, pkg := range []string{"pkg:npm/demo", "pkg:pypi/demo", "pkg:composer/acme/demo", "pkg:conda/demo"} {
		t.Run(pkg, func(t *testing.T) {
			scheme, _, _ := strings.Cut(strings.TrimPrefix(pkg, "pkg:"), "/")
			p, err := New([]Entry{{PURL: pkg, Vers: "vers:" + scheme + "/>=v1.0.0|<v2.0.0"}})
			if err != nil {
				t.Fatal(err)
			}
			if !p.Denied(pkg+"@1.5.0") || p.Denied(pkg+"@2.0.0") {
				t.Errorf("1.5.0 denied = %v, 2.0.0 denied = %v, want true and false", p.Denied(pkg+"@1.5.0"), p.Denied(pkg+"@2.0.0"))
			}
		})
	}
}

// TestRangeFingerprint checks that ranges are part of the fingerprint, so
// that a reload changing only a range doesn't serve output the previous
// ranges filtered, and that reasons are not.
func TestRangeFingerprint(t *testing.T) {
	fingerprint := func(entries ...Entry) string {
		t.Helper()
		p, err := New(entries)
		if err != nil {
			t.Fatal(err)
		}
		return p.Fingerprint()
	}
	exact := Entry{PURL: "pkg:npm/demo@1.0.0"}
	base := fingerprint(exact, Entry{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.4.0"})
	if got := fingerprint(exact, Entry{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.4.0", Reason: "compromised"}); got != base {
		t.Error("a reason changed the fingerprint")
	}
	for name, got := range map[string]string{
		"exact only":    fingerprint(exact),
		"other range":   fingerprint(exact, Entry{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.5.0"}),
		"other package": fingerprint(exact, Entry{PURL: "pkg:npm/demo2", Vers: "vers:npm/>=1.2.0|<1.4.0"}),
		"range only":    fingerprint(Entry{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.2.0|<1.4.0"}),
	} {
		if got == base {
			t.Errorf("%s has the fingerprint of a different policy", name)
		}
	}
}

// TestRangeReasonFollowsListOrder checks that the first matching range in
// the list that gives a reason gives it, whether or not it names a conda
// channel, and that an entry without a reason, exact or a range, doesn't
// hide the reason a later one gives.
func TestRangeReasonFollowsListOrder(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:conda/numpy", Vers: "vers:conda/>=3"},
		{PURL: "pkg:conda/numpy?channel=conda-forge", Vers: "vers:conda/>=2", Reason: "first"},
		{PURL: "pkg:conda/numpy", Vers: "vers:conda/>=2", Reason: "second"},
		{PURL: "pkg:npm/demo@1.2.0"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.0.0"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/>=1.1.0", Reason: "range"},
		{PURL: "pkg:npm/demo@1.0.5", Reason: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]string{
		"pkg:conda/numpy@2.1.0?channel=conda-forge": "first",
		"pkg:conda/numpy@2.1.0?channel=defaults":    "second",
		"pkg:conda/numpy@3.0.0?channel=conda-forge": "first",
		"pkg:conda/numpy@3.0.0?channel=defaults":    "second",
		"pkg:npm/demo@1.2.0":                        "range",
		"pkg:npm/demo@1.0.5":                        "exact",
		"pkg:npm/demo@1.0.0":                        "",
	} {
		if reason, denied := p.Reason(value); !denied || reason != want {
			t.Errorf("Reason(%s) = %q, %t, want %q, true", value, reason, denied, want)
		}
	}
}

// TestUnboundedRangeContainsEveryVersion checks that a range without
// bounds blocks every version string, also ones the scheme can't parse,
// such as an OCI tag or digest or a legacy PyPI version.
func TestUnboundedRangeContainsEveryVersion(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:oci/demo", Vers: "vers:oci/*"},
		{PURL: "pkg:generic/demo", Vers: "vers:generic/*"},
		{PURL: "pkg:pypi/demo", Vers: "vers:pypi/*"},
		{PURL: "pkg:npm/demo", Vers: "vers:npm/*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{
		"pkg:oci/demo@latest", "pkg:oci/demo@sha256%3A0123456789abcdef", "pkg:oci/demo@1.2.3",
		"pkg:generic/demo@nightly", "pkg:generic/demo@1.0",
		"pkg:pypi/demo@2004d", "pkg:pypi/demo@1.0",
		"pkg:npm/demo@1.0.0-rc.1", "pkg:npm/demo@beta",
	} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
}

// TestPyPIRangeExclusions checks that a version a PyPI range excludes stays
// out of it when it is compared by PEP 440 order.
func TestPyPIRangeExclusions(t *testing.T) {
	p, err := New([]Entry{{PURL: "pkg:pypi/demo", Vers: "vers:pypi/>=1.0|<2.0|!=2.0rc1"}})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{
		"pkg:pypi/demo@1.5":     true,
		"pkg:pypi/demo@2.0rc2":  true,
		"pkg:pypi/demo@2.0rc1":  false,
		"pkg:pypi/demo@2.0":     false,
		"pkg:pypi/demo@0.9":     false,
		"pkg:pypi/demo@2.0.dev": true,
	} {
		if got := p.Denied(value); got != want {
			t.Errorf("Denied(%s) = %t, want %t", value, got, want)
		}
	}
}

// TestCRANRangeIgnoresBinaryQualifier checks that a cached CRAN binary,
// whose version carries the platform and R version, is compared by its
// release version.
func TestCRANRangeIgnoresBinaryQualifier(t *testing.T) {
	p, err := New([]Entry{{PURL: "pkg:cran/demo", Vers: "vers:cran/<1.2.3"}})
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]bool{
		"pkg:cran/demo@1.2.2":             true,
		"pkg:cran/demo@1.2.2_windows_4.3": true,
		"pkg:cran/demo@1.2.3":             false,
		"pkg:cran/demo@1.2.3_windows_4.3": false,
		"pkg:cran/demo@1.2.4_macosx_4.4":  false,
	} {
		if got := p.Denied(value); got != want {
			t.Errorf("Denied(%s) = %t, want %t", value, got, want)
		}
	}
}

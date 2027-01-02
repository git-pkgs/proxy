package denylist

import (
	"strings"
	"testing"
)

func TestPolicy(t *testing.T) {
	p, err := New(purls("pkg:pypi/My_Package@1.0", "pkg:npm/@scope/name@2.0.0", "pkg:npm/%40scope/name@2.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"pkg:pypi/my-package@1.0", "pkg:npm/%40scope/name@2.0.0"} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
	for _, value := range []string{"pkg:pypi/my-package@1.1", "pkg:pypi/my-package", "pkg:npm/other@2.0.0", "invalid"} {
		if p.Denied(value) {
			t.Errorf("unexpected denial: %s", value)
		}
	}
	if !p.Covers("pkg:pypi/My.Package") || p.Covers("pkg:pypi/other") {
		t.Error("Covers does not match the entries' packages")
	}
	var empty *Policy
	if empty.Denied("pkg:npm/example@1") || empty.Covers("pkg:npm/example") {
		t.Fatal("nil policy must allow everything")
	}
}

func TestInvalidPolicy(t *testing.T) {
	for _, value := range []string{"", "not-a-purl", "pkg:npm/foo", "pkg:npm/foo@*", "pkg:npm/foo@>=1", "pkg:npm/foo@1?arch=x86", "pkg:npm/foo@1#src", "pkg:conda/numpy@1?subdir=linux-64", "pkg:pypi/foo@1?channel=x"} {
		t.Run(value, func(t *testing.T) {
			if _, err := New(purls(value)); err == nil {
				t.Fatal("invalid denylist accepted")
			}
		})
	}
}

// TestUnmatchableEntriesAreRefused checks entries that parse but that no
// handler's PURL can equal. Accepting them would start the proxy with a
// denylist that blocks nothing.
func TestUnmatchableEntriesAreRefused(t *testing.T) {
	for _, value := range []string{
		// Registry or tool names used as the type.
		"pkg:rubygems/rake@13.0.0",
		"pkg:crates/serde@1.0.0",
		"pkg:go/example.com/mod@v1.0.0",
		"pkg:packagist/symfony/console@6.1.7",
		"pkg:debian/curl@8.5.0-2",
		"pkg:bogus/x@1",
		// Ecosystems the proxy serves without a denylist check.
		"pkg:homebrew/wget@1.24.5",
		"pkg:gradle/x@1",
		"pkg:julia/Example@0.5.3",
		// Go versions start with "v"; OSV writes them without.
		"pkg:golang/example.com/mod@1.0.0",
		"pkg:conda/cuda-nvcc@12.1.105?channel=nvidia/label/cuda-12.1.0", "pkg:conda/nvidia/label/cuda-12.1.0/cuda-nvcc@12.1.105",
	} {
		t.Run(value, func(t *testing.T) {
			if _, err := New(purls(value)); err == nil {
				t.Fatal("entry that can never match accepted")
			}
		})
	}
}

// TestHandlerTypesAreAccepted checks an entry of every type a handler checks.
func TestHandlerTypesAreAccepted(t *testing.T) {
	for _, value := range []string{
		"pkg:npm/lodash@1.0.0", "pkg:cargo/serde@1.0.0", "pkg:gem/rake@13.0.0", "pkg:golang/example.com/mod@v1.0.0",
		"pkg:hex/phoenix@1.7.0", "pkg:pub/http@1.0.0", "pkg:pypi/requests@2.31.0", "pkg:maven/com.google.guava/guava@32.0",
		"pkg:nuget/Newtonsoft.Json@13.0.1", "pkg:composer/symfony/console@6.1.7", "pkg:conan/zlib@1.3", "pkg:chef/nginx@1.0.0",
		"pkg:conda/numpy@1.26.4", "pkg:cran/ggplot2@3.4.0", "pkg:swift/apple/swift-nio@2.62.0", "pkg:oci/library/alpine@3.19", "pkg:docker/library/alpine@3.20",
		"pkg:helm/nginx@1.0.0", "pkg:apk/curl@8.5.0-r0", "pkg:alpm/curl@8.5.0-1", "pkg:bsd/freebsd/zsh@5.9", "pkg:deb/curl@8.5.0-2",
		"pkg:rpm/curl@8.5.0-1", "pkg:terraform/hashicorp/random@3.6.0", "pkg:generic/o%2Fr@v1",
	} {
		p, err := New(purls(value))
		if err != nil {
			t.Errorf("%s: %v", value, err)
			continue
		}
		if !p.Denied(value) {
			t.Errorf("%s: not denied by its own entry", value)
		}
	}
}

func TestEcosystemSpellings(t *testing.T) {
	p, err := New(purls(
		"pkg:pypi/zope.interface@6.0",
		"pkg:nuget/Newtonsoft.Json@13.0.1-Beta",
		"pkg:gem/nokogiri@1.16.0",
		"pkg:gem/sorbet-static@0.5.1-universal-darwin-22",
		"pkg:conda/numpy@1.26.4",
		"pkg:conda/scipy@1.0?channel=conda-forge",
		"pkg:conda/bioconda/samtools@1.0",
		"pkg:composer/symfony/console@6.1.7",
		"pkg:composer/monolog/monolog@v3.5.0",
		"pkg:oci/library/alpine@sha256:abc",
		"pkg:oci/upstream%2Fghcr%2Forg%2Fimage@sha256:def",
		"pkg:swift/Apple/Swift-NIO@2.0.0",
		"pkg:generic/swift-registry/apple.example@1.0.0",
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{
		"pkg:pypi/zope-interface@6.0", "pkg:pypi/Zope__Interface@6.0",
		"pkg:pypi/zope.interface@6.0.0", "pkg:pypi/zope.interface@6", "pkg:pypi/zope.interface@v6.0",
		"pkg:nuget/newtonsoft.json@13.0.1-beta",
		"pkg:gem/nokogiri@1.16.0", "pkg:gem/nokogiri@1.16.0-x86_64-linux",
		"pkg:gem/sorbet-static@0.5.1-universal-darwin-22",
		"pkg:conda/numpy@1.26.4", "pkg:conda/conda-forge%2Fnumpy@1.26.4",
		"pkg:conda/conda-forge%2Fscipy@1.0", "pkg:conda/bioconda%2Fsamtools@1.0",
		"pkg:composer/symfony/console@v6.1.7", "pkg:composer/symfony/console@V6.1.7",
		"pkg:composer/monolog/monolog@3.5.0",
		"pkg:oci/library%2Falpine@sha256:abc", "pkg:oci/library/alpine@sha256:abc",
		"pkg:oci/upstream/ghcr/org/image@sha256:def",
		"pkg:generic/swift-registry/apple.swift-nio@2.0.0", "pkg:swift/apple/swift-nio@2.0.0",
		"pkg:swift/apple/example@1.0.0",
	} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
	for _, value := range []string{
		"pkg:pypi/zopeinterface@6.0", "pkg:gem/nokogiri@1.16.1-x86_64-linux", "pkg:gem/Nokogiri@1.16.0",
		"pkg:conda/bioconda%2Fscipy@1.0", "pkg:conda/scipy@1.0", "pkg:conda/conda-forge%2Fsamtools@1.0",
		"pkg:composer/symfony/console@6.1.70", "pkg:composer/symfony/console@vv6.1.7", "pkg:npm/demo@v6.1.7",
		"pkg:oci/alpine@sha256:abc", "pkg:oci/library%2Falpine@sha256:abd",
		"pkg:generic/other/apple.swift-nio@2.0.0", "pkg:swift/github.com/apple/swift-nio@2.0.0",
	} {
		if p.Denied(value) {
			t.Errorf("unexpected denial: %s", value)
		}
	}
	// PyPI versions are kept in packaging's canonical form.
	if !p.Covers("pkg:pypi/zope_interface") || !p.Denied("pkg:pypi/zope_interface@6.0.0") {
		t.Error("pypi versions not found under another spelling")
	}
}

// TestDistroNamespaces checks that the distribution namespace of a distro
// package is ignored on both sides, as handlers build some of these PURLs
// without one and some with one.
func TestDistroNamespaces(t *testing.T) {
	p, err := New(purls("pkg:deb/debian/curl@8.5.0-2", "pkg:rpm/fedora/curl@8.6.0-1.fc40", "pkg:apk/busybox@1.36.1-r15", "pkg:alpm/glibc@2.39-1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"pkg:deb/curl@8.5.0-2", "pkg:rpm/curl@8.6.0-1.fc40", "pkg:apk/alpine/busybox@1.36.1-r15", "pkg:alpm/arch/glibc@2.39-1"} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
	if p.Denied("pkg:deb/curl@8.5.0-3") {
		t.Error("other version denied")
	}
}

// TestDistroEpochs checks that a deb or rpm entry with an epoch matches the
// version as it appears in a filename, which leaves the epoch out.
func TestDistroEpochs(t *testing.T) {
	p, err := New(purls("pkg:deb/foo@1:2.3-1", "pkg:rpm/bar@2:1.0-1.fc40"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"pkg:deb/foo@2.3-1", "pkg:deb/foo@1:2.3-1", "pkg:rpm/bar@1.0-1.fc40"} {
		if !p.Denied(value) {
			t.Errorf("not denied: %s", value)
		}
	}
	if p.Denied("pkg:deb/foo@2.3-2") {
		t.Error("other version denied")
	}
}

// TestPolicyReplace checks that Replace swaps a policy's entries in place,
// for every holder of the same *Policy, and that nil clears them.
func TestPolicyReplace(t *testing.T) {
	var p Policy
	if !p.Empty() || p.Fingerprint() != "" || p.Denied("pkg:npm/demo@1.0.0") {
		t.Fatal("zero policy must deny nothing")
	}
	first, err := New(purls("pkg:npm/demo@1.0.0"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := New([]Entry{{PURL: "pkg:npm/demo@2.0.0", Reason: "GHSA-aaaa-bbbb-cccc"}})
	if err != nil {
		t.Fatal(err)
	}

	p.Replace(first)
	if !p.Denied("pkg:npm/demo@1.0.0") || p.Denied("pkg:npm/demo@2.0.0") || p.Empty() {
		t.Fatal("first policy not applied")
	}
	if p.Fingerprint() != first.Fingerprint() {
		t.Fatal("fingerprint differs from the policy replaced with")
	}

	p.Replace(second)
	if p.Denied("pkg:npm/demo@1.0.0") || !p.Denied("pkg:npm/demo@2.0.0") {
		t.Fatal("second policy not applied")
	}
	if reason, _ := p.Reason("pkg:npm/demo@2.0.0"); reason != "GHSA-aaaa-bbbb-cccc" {
		t.Fatalf("reason = %q after Replace", reason)
	}
	if !p.Covers("pkg:npm/demo") || p.Covers("pkg:npm/other") {
		t.Fatal("Covers does not follow the policy replaced with")
	}
	if !first.Denied("pkg:npm/demo@1.0.0") {
		t.Fatal("Replace changed the policy it copied from")
	}

	generation := p.Snapshot().Generation
	p.Replace(nil)
	if p.Snapshot().Generation == generation {
		t.Fatal("Replace left the generation unchanged")
	}
	if !p.Empty() || p.Fingerprint() != "" || p.Denied("pkg:npm/demo@2.0.0") {
		t.Fatal("Replace(nil) must clear the policy")
	}
	var none *Policy
	if !none.Empty() || none.Fingerprint() != "" || none.Snapshot() != (Snapshot{}) {
		t.Fatal("nil policy must be empty")
	}
}

// TestPolicyFingerprint checks that the fingerprint depends on what a policy
// denies, not on how or in which order its entries spell it.
func TestPolicyFingerprint(t *testing.T) {
	fingerprint := func(entries ...string) string {
		t.Helper()
		p, err := New(purls(entries...))
		if err != nil {
			t.Fatal(err)
		}
		return p.Fingerprint()
	}
	base := fingerprint("pkg:pypi/my_package@1.0", "pkg:npm/demo@1.0.0")
	if base == "" {
		t.Fatal("empty fingerprint for a non-empty policy")
	}
	if got := fingerprint("pkg:npm/demo@1.0.0", "pkg:pypi/My.Package@1.0", "pkg:npm/demo@1.0.0"); got != base {
		t.Errorf("same versions, different spelling and order: %s != %s", got, base)
	}
	for _, other := range [][]string{
		{"pkg:pypi/my_package@1.0"},
		{"pkg:pypi/my_package@1.0", "pkg:npm/demo@1.0.1"},
		{"pkg:pypi/my_package@1.0", "pkg:npm/demo@1.0.0", "pkg:npm/demo@2.0.0"},
		{"pkg:pypi/my_package@1.0", "pkg:npm/demo2@1.0.0"},
	} {
		if got := fingerprint(other...); got == base {
			t.Errorf("%v has the fingerprint of a different policy", other)
		}
	}
}

// purls returns entries without reasons for values.
func purls(values ...string) []Entry {
	entries := make([]Entry, len(values))
	for i, value := range values {
		entries[i] = Entry{PURL: value}
	}
	return entries
}

func TestReasons(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:npm/demo@1.0.0", Reason: "  GHSA-aaaa-bbbb-cccc  "},
		{PURL: "pkg:npm/demo@2.0.0"},
		{PURL: "pkg:npm/demo@2.0.0", Reason: "second entry"},
		{PURL: "pkg:npm/demo@2.0.0", Reason: "third entry"},
		{PURL: "pkg:gem/nokogiri@1.16.0", Reason: "gem"},
		{PURL: "pkg:deb/foo@1:2.3-1", Reason: "deb"},
		{PURL: "pkg:conda/scipy@1.0?channel=conda-forge", Reason: "conda"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ value, reason string }{
		{"pkg:npm/demo@1.0.0", "GHSA-aaaa-bbbb-cccc"},
		// The first entry that gives a reason wins.
		{"pkg:npm/demo@2.0.0", "second entry"},
		{"pkg:gem/nokogiri@1.16.0-x86_64-linux", "gem"},
		{"pkg:deb/foo@2.3-1", "deb"},
		{"pkg:deb/foo@1:2.3-1", "deb"},
		{"pkg:conda/conda-forge%2Fscipy@1.0", "conda"},
	} {
		reason, denied := p.Reason(tc.value)
		if !denied || reason != tc.reason {
			t.Errorf("Reason(%s) = %q, %t; want %q, true", tc.value, reason, denied, tc.reason)
		}
	}
	if reason, denied := p.Reason("pkg:npm/demo@3.0.0"); denied || reason != "" {
		t.Errorf("allowed version: Reason = %q, %t", reason, denied)
	}
	var empty *Policy
	if _, denied := empty.Reason("pkg:npm/demo@1.0.0"); denied {
		t.Error("nil policy denied a version")
	}
}

func TestReasonMustBeOneLine(t *testing.T) {
	for _, reason := range []string{"first\nsecond", "tab\tinside", "bell\a"} {
		if _, err := New([]Entry{{PURL: "pkg:npm/demo@1.0.0", Reason: reason}}); err == nil {
			t.Errorf("reason %q accepted", reason)
		}
	}
}

// TestSnapshotUnderConcurrentReplace checks that a snapshot's fingerprint
// and generation always belong to the same Replace, however a Replace and
// the read interleave: the entries alternate, so the generation tells which
// fingerprint a snapshot must have.
func TestSnapshotUnderConcurrentReplace(t *testing.T) {
	var policies [2]*Policy
	for i, entry := range []string{"pkg:npm/demo@1.0.0", "pkg:npm/demo@2.0.0"} {
		policy, err := New(purls(entry))
		if err != nil {
			t.Fatal(err)
		}
		policies[i] = policy
	}
	var p Policy
	p.Replace(policies[1]) // generation 1 holds policies[1]

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				p.Replace(policies[i%2]) // generation i+2 holds policies[i%2]
			}
		}
	}()
	for range 200000 {
		s := p.Snapshot()
		if want := policies[s.Generation%2].Fingerprint(); s.Fingerprint != want {
			close(stop)
			<-done
			t.Fatalf("generation %d has fingerprint %s, want %s", s.Generation, s.Fingerprint, want)
		}
	}
	close(stop)
	<-done

	// Concurrent Replace calls each raise the generation.
	const replacers = 8
	start := p.Snapshot().Generation
	finished := make(chan struct{})
	for range replacers {
		go func() {
			for range 1000 {
				p.Replace(policies[0])
			}
			finished <- struct{}{}
		}()
	}
	for range replacers {
		<-finished
	}
	if got := p.Snapshot().Generation - start; got != replacers*1000 {
		t.Fatalf("generation rose by %d, want %d", got, replacers*1000)
	}
}

// TestReasonAcrossMatchingEntries checks that an entry without a reason
// doesn't hide the reason of another entry that matches the same PURL.
func TestReasonAcrossMatchingEntries(t *testing.T) {
	p, err := New([]Entry{
		{PURL: "pkg:conda/scipy@1.0"},
		{PURL: "pkg:conda/scipy@1.0?channel=conda-forge", Reason: "conda-forge build"},
		{PURL: "pkg:gem/nokogiri@1.16.0-x86_64-linux"},
		{PURL: "pkg:gem/nokogiri@1.16.0", Reason: "every platform"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ value, reason string }{
		{"pkg:conda/conda-forge%2Fscipy@1.0", "conda-forge build"},
		{"pkg:conda/bioconda%2Fscipy@1.0", ""},
		{"pkg:gem/nokogiri@1.16.0-x86_64-linux", "every platform"},
	} {
		reason, denied := p.Reason(tc.value)
		if !denied || reason != tc.reason {
			t.Errorf("Reason(%s) = %q, %t; want %q, true", tc.value, reason, denied, tc.reason)
		}
	}
}

func TestNewExemptions(t *testing.T) {
	p, err := NewExemptions([]Entry{
		{PURL: "pkg:nuget/Acme.Tool@2.0.0-RC", Reason: "CVE-2026-0001"},
		{PURL: "pkg:pypi/Requests@2.32.4"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, versionPURL := range []string{"pkg:nuget/acme.tool@2.0.0-rc", "pkg:pypi/requests@2.32.4.0"} {
		if !p.Denied(versionPURL) {
			t.Errorf("%s not exempt", versionPURL)
		}
	}
	if reason, ok := p.Reason("pkg:nuget/acme.tool@2.0.0-rc"); !ok || reason != "CVE-2026-0001" {
		t.Errorf("Reason = %q, %v", reason, ok)
	}

	_, err = NewExemptions([]Entry{{PURL: "pkg:conda/numpy@1.26.0?channel=conda-forge"}})
	if err == nil || !strings.Contains(err.Error(), "invalid cooldown exemption package") {
		t.Errorf("conda channel: err = %v, want an exemption error", err)
	}
	if _, err := New([]Entry{{PURL: "pkg:conda/numpy@1.26.0?channel=conda-forge"}}); err != nil {
		t.Errorf("denylist conda channel: %v", err)
	}
	if _, err := NewExemptions([]Entry{{PURL: "pkg:npm/lodash"}}); err == nil || !strings.Contains(err.Error(), "cooldown exemption") {
		t.Errorf("unversioned: err = %v", err)
	}
	// The namespace names a channel as the qualifier does; the exemption
	// would be kept under the channel and never match.
	_, err = NewExemptions([]Entry{{PURL: "pkg:conda/conda-forge/numpy@1.26.0"}})
	if err == nil || !strings.Contains(err.Error(), "invalid cooldown exemption package") {
		t.Errorf("conda channel as namespace: err = %v, want an exemption error", err)
	}
	if _, err := NewExemptions([]Entry{{PURL: "pkg:conda/numpy@1.26.0"}}); err != nil {
		t.Errorf("conda without a channel: %v", err)
	}
	// Exemptions are exact versions; ranges are the denylist's.
	_, err = NewExemptions([]Entry{{PURL: "pkg:npm/lodash", Vers: "vers:npm/>=4.17.21|<4.18.0"}})
	if err == nil || !strings.Contains(err.Error(), "vers ranges are not supported") {
		t.Errorf("range: err = %v, want an exemption error", err)
	}
}

// NuGet ignores build metadata, and downloads leave it out, so an entry
// with it matches the version without it, and the other way round.
func TestNuGetBuildMetadata(t *testing.T) {
	for _, build := range []func([]Entry) (*Policy, error){New, NewExemptions} {
		p, err := build([]Entry{{PURL: "pkg:nuget/Demo@1.0.0%2Bbuild.5"}, {PURL: "pkg:nuget/Demo@2.0.0"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, versionPURL := range []string{"pkg:nuget/demo@1.0.0", "pkg:nuget/demo@1.0.0%2Bother", "pkg:nuget/demo@2.0.0%2Bbuild"} {
			if !p.Denied(versionPURL) {
				t.Errorf("%s not matched", versionPURL)
			}
		}
		if p.Denied("pkg:nuget/demo@1.0.1") {
			t.Error("1.0.1 matched")
		}
	}
}

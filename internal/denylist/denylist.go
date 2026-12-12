// Package denylist implements an exact-version package policy. The proxy
// uses it for the denylist and, with NewExemptions, for the versions cooldown
// lets through whatever their age.
package denylist

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/git-pkgs/proxy/internal/metadata/pypi"
	"github.com/git-pkgs/proxy/internal/packageurl"
	"github.com/git-pkgs/purl"
)

// Policy is safe for concurrent use. A nil policy allows every version.
// Replace swaps in the entries of another policy, so a proxy can reload its
// denylist while every handler keeps the same *Policy.
type Policy struct {
	state atomic.Pointer[state]
}

// state is what a policy denies now, with the count of Replace calls that
// led to it. Both change in one store, so a caller that loads a state never
// sees the entries of one Replace with the generation of another.
type state struct {
	rules      *rules
	generation uint64
}

// rules are a policy's entries. They are never changed once built, so a
// caller that loaded them reads one consistent set.
type rules struct {
	// packages maps a package key to its denied versions and the reason
	// each was denied, "" where the entry gives none.
	packages map[string]map[string]string
	// fingerprint identifies the entries; see Policy.Fingerprint.
	fingerprint string
}

// load returns the policy's current entries, or nil when it has none.
func (p *Policy) load() *rules {
	if p == nil {
		return nil
	}
	if s := p.state.Load(); s != nil {
		return s.rules
	}
	return nil
}

// Replace makes p deny what next denies, and nothing when next is nil.
// A lookup already running finishes with the entries it started with.
func (p *Policy) Replace(next *Policy) {
	r := next.load()
	for {
		current := p.state.Load()
		var generation uint64
		if current != nil {
			generation = current.generation
		}
		if p.state.CompareAndSwap(current, &state{rules: r, generation: generation + 1}) {
			return
		}
	}
}

// Snapshot identifies a policy's entries at one moment: their fingerprint
// and the generation, which every Replace raises.
type Snapshot struct {
	Fingerprint string
	Generation  uint64
}

// Snapshot returns what identifies the policy's entries now, read in one
// load. A cache of output the policy filtered keys the output by the
// fingerprint and keeps it only if the generation is the same once the output
// is made: then no Replace ran in between, and the output was filtered by the
// entries the fingerprint names. A nil policy's snapshot is the zero value.
func (p *Policy) Snapshot() Snapshot {
	if p == nil {
		return Snapshot{}
	}
	s := p.state.Load()
	if s == nil {
		return Snapshot{}
	}
	snapshot := Snapshot{Generation: s.generation}
	if s.rules != nil {
		snapshot.Fingerprint = s.rules.fingerprint
	}
	return snapshot
}

// Empty reports whether the policy denies nothing.
func (p *Policy) Empty() bool {
	r := p.load()
	return r == nil || len(r.packages) == 0
}

// Fingerprint identifies the policy's entries: two policies have the same
// fingerprint exactly when they deny the same versions. It is empty when the
// policy denies nothing. Caches of output the policy filtered key on it, so
// a replaced policy never serves what the previous one filtered.
func (p *Policy) Fingerprint() string {
	if r := p.load(); r != nil {
		return r.fingerprint
	}
	return ""
}

// Entry is a denied version and, optionally, why it is denied, such as an
// advisory ID or a link, which the proxy shows clients it refuses.
type Entry struct {
	PURL   string
	Reason string
}

// handlerTypes are the PURL types handlers and the mirror check against the
// policy. An entry of another type, such as a registry's name used as the
// type (pkg:rubygems, pkg:crates), can never equal one of their PURLs.
// docker is here for the mirror, which takes images as pkg:docker PURLs and
// checks them as written; pulls are checked as pkg:oci. Homebrew
// bottles are pulled as OCI images, Gradle build cache entries have no
// version, and a julia PURL needs a uuid qualifier, which an entry can't
// carry, so none of them has a type here.
var handlerTypes = map[string]bool{
	"alpm": true, "apk": true, "bsd": true, "cargo": true, "chef": true, "composer": true,
	"conan": true, "conda": true, "cran": true, "deb": true, "docker": true, "gem": true, "generic": true,
	"golang": true, "helm": true, "hex": true, "maven": true, "npm": true,
	"nuget": true, "oci": true, "pub": true, "pypi": true, "rpm": true, "swift": true,
	"terraform": true,
}

// unmatchable explains why no checked PURL can equal pkg, or returns "".
func unmatchable(pkg *purl.PURL) string {
	if !handlerTypes[pkg.Type] {
		types := make([]string, 0, len(handlerTypes))
		for t := range handlerTypes {
			types = append(types, t)
		}
		slices.Sort(types)
		return fmt.Sprintf("the proxy checks no packages of type %q; the types are %s", pkg.Type, strings.Join(types, ", "))
	}
	if pkg.Type == "golang" && !strings.HasPrefix(pkg.Version, "v") {
		return fmt.Sprintf("Go versions start with \"v\", as in v%s", pkg.Version)
	}
	return ""
}

// New validates and canonicalizes versioned PURLs. Qualifiers and subpaths are
// rejected because the proxy cannot reliably distinguish them at every endpoint,
// except a conda channel, which download URLs always name. An entry no
// handler's PURL can equal is rejected too, rather than accepted and never
// matched.
//
// A reason must be a single line: it ends up in error responses and logs.
// When entries for the same version give different reasons, the first
// non-empty one is kept.
func New(entries []Entry) (*Policy, error) {
	return newList("denylist", entries, true)
}

// NewExemptions is New for cooldown.exempt: the same entries and matching,
// naming the setting in its errors. Policy's methods then report the
// versions cooldown lets through rather than the ones the proxy denies.
// A conda channel is rejected too: cooldown applies to a conda package in
// every channel alike, and so does an exemption.
func NewExemptions(entries []Entry) (*Policy, error) {
	return newList("cooldown exemption", entries, false)
}

// newList is New, with list naming the setting in errors. condaChannel
// allows a conda entry to name a channel.
func newList(list string, entries []Entry, condaChannel bool) (*Policy, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	denied := make(map[string]map[string]string)
	for _, entry := range entries {
		value := entry.PURL
		reason := strings.TrimSpace(entry.Reason)
		if strings.ContainsFunc(reason, unicode.IsControl) {
			return nil, fmt.Errorf("invalid %s reason for %q: control characters, such as line breaks, are not allowed", list, value)
		}
		pkg, err := purl.Parse(value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s package %q: %w", list, value, err)
		}
		if pkg.Version == "" || !allowedQualifiers(pkg, condaChannel) || pkg.Subpath != "" ||
			strings.ContainsAny(pkg.Namespace+pkg.Name+pkg.Version, "*?[]<>=| \t\r\n") {
			return nil, fmt.Errorf("invalid %s package %q: expected an exact versioned PURL without qualifiers or subpath", list, value)
		}
		if reason := unmatchable(pkg); reason != "" {
			return nil, fmt.Errorf("invalid %s package %q: %s", list, value, reason)
		}
		id := identify(pkg)
		key := id.key
		if id.channel != "" {
			key = id.channelKey()
		}
		add(denied, key, id.version, reason)
		// Debian and RPM filenames leave the epoch out, so an entry with
		// one also matches the version without it.
		if pkg.Type == "deb" || pkg.Type == "rpm" {
			if _, version, ok := strings.Cut(id.version, ":"); ok && version != "" {
				add(denied, key, version, reason)
			}
		}
	}
	p := &Policy{}
	p.state.Store(&state{rules: &rules{packages: denied, fingerprint: fingerprint(denied)}})
	return p, nil
}

func add(denied map[string]map[string]string, key, version, reason string) {
	if denied[key] == nil {
		denied[key] = make(map[string]string)
	}
	if existing, ok := denied[key][version]; !ok || existing == "" {
		denied[key][version] = reason
	}
}

// fingerprint hashes packages in sorted order, each field length-prefixed,
// so the same entries always give the same fingerprint and different ones
// never hash the same bytes. Reasons are left out: they don't change which
// versions filtered output keeps.
func fingerprint(packages map[string]map[string]string) string {
	h := sha256.New()
	var length []byte
	write := func(field string) {
		length = binary.AppendUvarint(length[:0], uint64(len(field)))
		_, _ = h.Write(length)
		_, _ = io.WriteString(h, field)
	}
	for _, key := range slices.Sorted(maps.Keys(packages)) {
		write(key)
		versions := slices.Sorted(maps.Keys(packages[key]))
		length = binary.AppendUvarint(length[:0], uint64(len(versions)))
		_, _ = h.Write(length)
		for _, version := range versions {
			write(version)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func allowedQualifiers(pkg *purl.PURL, condaChannel bool) bool {
	for _, q := range pkg.Qualifiers {
		if !condaChannel || pkg.Type != "conda" || q.Key != "channel" {
			return false
		}
	}
	return true
}

// Denied reports whether a versioned PURL is denied.
func (p *Policy) Denied(value string) bool {
	_, denied := p.Reason(value)
	return denied
}

// Reason reports whether a versioned PURL is denied and the first reason
// the entries that match it give, "" when none gives one.
func (p *Policy) Reason(value string) (string, bool) {
	r := p.load()
	if r == nil || len(r.packages) == 0 {
		return "", false
	}
	pkg, err := purl.Parse(value)
	if err != nil {
		return "", false
	}
	id := identify(pkg)
	versions := []string{id.version}
	// A platform gem's version carries the platform ("1.16.0-x86_64-linux"),
	// so also match the plain version.
	if pkg.Type == "gem" {
		if base, _, found := strings.Cut(id.version, "-"); found && base != "" {
			versions = append(versions, base)
		}
	}
	keys := []string{id.key}
	if id.channel != "" {
		keys = append(keys, id.channelKey())
	}
	// More than one entry can match, such as one for every conda channel and
	// one for a single channel. An entry without a reason doesn't hide the
	// reason another gives.
	var denied bool
	for _, version := range versions {
		for _, key := range keys {
			if reason, ok := r.packages[key][version]; ok {
				if reason != "" {
					return reason, true
				}
				denied = true
			}
		}
	}
	return "", denied
}

// Versions returns a caller-owned set of denied versions for a package PURL,
// PyPI's in pypi.CanonicalVersion's form.
func (p *Policy) Versions(packagePURL string) map[string]bool {
	r := p.load()
	if r == nil || len(r.packages) == 0 {
		return nil
	}
	pkg, err := purl.Parse(packagePURL)
	if err != nil {
		return nil
	}
	id := identify(pkg)
	result := make(map[string]bool)
	for version := range r.packages[id.key] {
		result[version] = true
	}
	if id.channel != "" {
		for version := range r.packages[id.channelKey()] {
			result[version] = true
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// identity is the form a PURL is compared in: the same for denylist entries
// and for the PURLs handlers build, however each spells the package.
type identity struct {
	key     string // versionless PURL without channel
	channel string // conda channel, if any
	version string
}

func (id identity) channelKey() string {
	return id.key + "?channel=" + id.channel
}

// genericSwiftRegistry returns the scope and name of a Swift registry archive,
// which the proxy stores as pkg:generic/swift-registry/{scope}.{name}.
func genericSwiftRegistry(pkg *purl.PURL) (scope, name string, ok bool) {
	if pkg.Type != "generic" || !strings.EqualFold(pkg.Namespace, "swift-registry") {
		return "", "", false
	}
	scope, name, found := strings.Cut(pkg.Name, ".")
	return scope, name, found && scope != "" && name != ""
}

// identify compares PURLs in purl's comparison form. The generic
// swift-registry spelling is the proxy's own, so it is mapped here first.
// The namespace of a distro type names the distribution, which handlers
// include for some types and not others, so it is dropped as retention and
// the inventory do.
func identify(pkg *purl.PURL) identity {
	if scope, name, ok := genericSwiftRegistry(pkg); ok {
		pkg = purl.New("swift", scope, name, pkg.Version, nil)
	}
	c := pkg.ComparisonForm()
	var channel string
	if c.Type == "conda" {
		// An entry without a channel matches every channel.
		channel = c.Qualifier("channel")
	}
	namespace := c.Namespace
	if packageurl.DistroType(c.Type) {
		namespace = ""
	}
	key := purl.New(c.Type, namespace, c.Name, "", nil).String()
	version := c.Version
	if c.Type == "pypi" {
		version = pypi.CanonicalVersion(version)
	}
	return identity{key: packageurl.PolicyPackageKey(key), channel: channel, version: version}
}

// Package denylist implements a package version policy: exact versions, and
// VERS ranges of a package's versions. The proxy uses it for the denylist
// and, with NewExemptions, for the versions cooldown lets through whatever
// their age.
package denylist

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
	"github.com/git-pkgs/vers"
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
	// ranges maps a package key to its denied ranges, in the order the
	// entries give them.
	ranges map[string][]versionRange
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
	return r == nil || (len(r.packages) == 0 && len(r.ranges) == 0)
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
// advisory ID or a link, which the proxy shows clients it refuses. An entry
// with a Vers range denies every version of its package PURL in the range,
// including versions published after the entry was written.
type Entry struct {
	PURL   string
	Vers   string
	Reason string
}

// versionRange is a denied range of a package's versions.
type versionRange struct {
	versions *vers.Range
	order    int // the entry's position in the list
	// raw is the range as the entry gives it, for the fingerprint.
	raw string
	// scheme is the scheme the range was written under, which a version
	// must be valid in to be compared.
	scheme string
	reason string
	// exclusions, for a PyPI range with exclusions, is every version but
	// those, for containsInPEP440Order.
	exclusions *vers.Range
	// all is set for a range without bounds or exclusions, such as
	// vers:oci/*, which contains every version string.
	all bool
}

// contains reports whether version is in the range. A range without bounds
// contains every version, such as an OCI tag or digest; a bounded range
// contains no version the scheme can't parse, which can't be ordered
// against its bounds.
func (r versionRange) contains(version string) bool {
	if r.all {
		return true
	}
	if !vers.ValidWithScheme(version, r.scheme) {
		return false
	}
	return r.versions.Contains(version) || (r.scheme == "pypi" && r.containsInPEP440Order(version))
}

// containsInPEP440Order reports whether version is in the range by plain
// PEP 440 order. A PyPI range follows the rules for version specifiers, in
// which <2.0 leaves out 2.0rc1 and 2.0.dev1, although they come before 2.0.
// That suits picking a version to install but would let them through a
// denied >=1.0|<2.0, so they are compared by order, as npm and Cargo ranges
// are. Exclusions still apply as the specifier rules match them.
func (r versionRange) containsInPEP440Order(version string) bool {
	for _, interval := range r.versions.Intervals {
		if interval.ContainsWithScheme(version, "pypi") {
			return r.exclusions == nil || r.exclusions.Contains(version)
		}
	}
	return false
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
	if pkg.Type == "golang" && pkg.Version != "" && !strings.HasPrefix(pkg.Version, "v") {
		return fmt.Sprintf("Go versions start with \"v\", as in v%s", pkg.Version)
	}
	if strings.Contains(identify(pkg).channel, "/label/") {
		return "a conda channel is named without its label, and the entry then covers every label of it"
	}
	return ""
}

// New validates and canonicalizes versioned PURLs and ranges. Qualifiers and
// subpaths are rejected because the proxy cannot reliably distinguish them at
// every endpoint, except a conda channel, which download URLs always name. An
// entry no handler's PURL can equal is rejected too, rather than accepted and
// never matched.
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
// Only exact versions are accepted, without a VERS range. A conda channel is
// rejected too, as a qualifier or as the namespace: cooldown applies to a
// conda package in every channel alike, and so does an exemption.
func NewExemptions(entries []Entry) (*Policy, error) {
	return newList("cooldown exemption", entries, false)
}

// newList is New, with list naming the setting in errors. Without denylist
// it accepts only the entries NewExemptions does.
func newList(list string, entries []Entry, denylist bool) (*Policy, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	denied := make(map[string]map[string]string)
	ranges := make(map[string][]versionRange)
	for i, entry := range entries {
		value := entry.PURL
		reason := strings.TrimSpace(entry.Reason)
		if strings.ContainsFunc(reason, unicode.IsControl) {
			return nil, fmt.Errorf("invalid %s reason for %q: control characters, such as line breaks, are not allowed", list, value)
		}
		pkg, err := purl.Parse(value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s package %q: %w", list, value, err)
		}
		if entry.Vers != "" && !denylist {
			return nil, fmt.Errorf("invalid %s %q: expected an exact versioned PURL; vers ranges are not supported", list, value)
		}
		if entry.Vers != "" {
			if err := addRange(ranges, pkg, entry.Vers, reason, i); err != nil {
				return nil, fmt.Errorf("invalid denylist range %q for %q: %w", entry.Vers, value, err)
			}
			continue
		}
		if pkg.Version == "" || !allowedQualifiers(pkg, denylist) || pkg.Subpath != "" ||
			strings.ContainsAny(pkg.Namespace+pkg.Name+pkg.Version, "*?[]<>=| \t\r\n") {
			return nil, fmt.Errorf("invalid %s package %q: expected an exact versioned PURL without qualifiers or subpath", list, value)
		}
		if reason := unmatchable(pkg); reason != "" {
			return nil, fmt.Errorf("invalid %s package %q: %s", list, value, reason)
		}
		id := identify(pkg)
		if id.channel != "" && !denylist {
			// pkg:conda/conda-forge/numpy@1.26.0 names the channel as its
			// namespace, which identify moves to the channel.
			return nil, fmt.Errorf("invalid %s package %q: cooldown applies to a conda package in every channel, so an exemption can't name one", list, value)
		}
		key := id.policyKey()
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
	p.state.Store(&state{rules: &rules{packages: denied, ranges: ranges, fingerprint: fingerprint(denied, ranges)}})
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

// addRange adds a VERS range of the versions of pkg, a package PURL.
func addRange(ranges map[string][]versionRange, pkg *purl.PURL, versRange, reason string, order int) error {
	if pkg.Version != "" {
		return errors.New("a range entry's PURL names the package without a version")
	}
	if !allowedQualifiers(pkg, true) || pkg.Subpath != "" ||
		strings.ContainsAny(pkg.Namespace+pkg.Name, "*?[]<>=| \t\r\n") {
		return errors.New("expected a package PURL without qualifiers or subpath")
	}
	if reason := unmatchable(pkg); reason != "" {
		return errors.New(reason)
	}
	r, err := vers.Parse(versRange)
	if err != nil {
		return err
	}
	id := identify(pkg)
	if r.Scheme != id.typ {
		return fmt.Errorf("the range's scheme is %q, but a %s package's versions are compared as vers:%s", r.Scheme, id.typ, id.typ)
	}
	for _, bound := range rangeBounds(r) {
		// The parser takes any string as a bound, so a typo would
		// silently make a range that denies something else.
		if !vers.ValidWithScheme(bound, r.Scheme) {
			return fmt.Errorf("%q is not a valid %s version", bound, r.Scheme)
		}
		if epochVersions[id.typ] && strings.Contains(bound, ":") {
			return errors.New("download filenames leave the epoch out, so a range can't name one")
		}
		// The proxy checks Go versions as the module proxy spells them,
		// with the "v", and a bound without it doesn't order with them.
		if id.typ == "golang" && !strings.HasPrefix(bound, "v") {
			return fmt.Errorf("%q is not a Go version; Go versions start with \"v\", as in v%s", bound, bound)
		}
		// Where v1.0 orders apart from 1.0, a range with such a bound would
		// silently leave out the versions without the "v".
		if bare := strings.TrimLeft(bound, "vV"); bare != bound && vers.CompareWithScheme(bound, bare, r.Scheme) != 0 {
			return fmt.Errorf("%q doesn't compare as %s in vers:%s; write the bound without the \"v\"", bound, bare, r.Scheme)
		}
	}
	entry := versionRange{order: order, raw: versRange, scheme: r.Scheme, reason: reason, all: r.IsUnbounded()}
	if r.Scheme == "pypi" && len(r.Exclusions) > 0 {
		entry.exclusions = &vers.Range{Intervals: []vers.Interval{vers.UnboundedInterval()}, Exclusions: r.Exclusions, Scheme: r.Scheme}
	}
	if r.Scheme == "npm" || r.Scheme == "cargo" {
		// npm and Cargo leave prereleases out of a range unless a bound
		// is a prerelease of the same version, which suits picking a
		// version to install but would let 1.3.0-beta.1 through a
		// denied >=1.2.0|<1.4.0. Plain SemVer ordering includes them.
		r.Scheme = "semver"
	}
	entry.versions = r
	key := id.policyKey()
	ranges[key] = append(ranges[key], entry)
	return nil
}

// epochVersions are the types whose versions can carry an epoch
// ("1:2.0-1") that their download filenames leave out.
var epochVersions = map[string]bool{"deb": true, "rpm": true}

// rangeBounds returns the versions a range names: its intervals' bounds and
// the versions it excludes.
func rangeBounds(r *vers.Range) []string {
	bounds := slices.Clone(r.Exclusions)
	for _, interval := range r.Intervals {
		for _, bound := range []string{interval.Min, interval.Max} {
			if bound != "" {
				bounds = append(bounds, bound)
			}
		}
	}
	return bounds
}

// fingerprint hashes packages in sorted order, then ranges in sorted order of
// their keys and each key's in list order, each field length-prefixed, so the
// same entries always give the same fingerprint and different ones never hash
// the same bytes. Reasons are left out: they don't change which versions
// filtered output keeps.
func fingerprint(packages map[string]map[string]string, ranges map[string][]versionRange) string {
	h := sha256.New()
	var length []byte
	count := func(n int) {
		length = binary.AppendUvarint(length[:0], uint64(n))
		_, _ = h.Write(length)
	}
	write := func(field string) {
		count(len(field))
		_, _ = io.WriteString(h, field)
	}
	count(len(packages))
	for _, key := range slices.Sorted(maps.Keys(packages)) {
		write(key)
		versions := slices.Sorted(maps.Keys(packages[key]))
		count(len(versions))
		for _, version := range versions {
			write(version)
		}
	}
	count(len(ranges))
	for _, key := range slices.Sorted(maps.Keys(ranges)) {
		write(key)
		count(len(ranges[key]))
		for _, r := range ranges[key] {
			write(r.raw)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// allowedQualifiers reports whether pkg has no qualifiers other than a conda
// channel, and that only when condaChannel is set.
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
// the entries that match it give, "" when none gives one. Exact entries are
// checked before ranges.
func (p *Policy) Reason(value string) (string, bool) {
	r := p.load()
	if r == nil || (len(r.packages) == 0 && len(r.ranges) == 0) {
		return "", false
	}
	pkg, err := purl.Parse(value)
	if err != nil || pkg.Version == "" {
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
	reason, inRange := r.rangeReason(id)
	return reason, denied || inRange
}

// rangeReason is Reason for the ranges, which are checked after the exact
// versions: whether a range contains the version, and the reason the first
// matching range in the list gives.
func (r *rules) rangeReason(id identity) (string, bool) {
	if len(r.ranges) == 0 {
		return "", false
	}
	version := id.version
	switch {
	case epochVersions[id.typ]:
		// Ranges name no epoch; see addRange.
		if _, withoutEpoch, ok := strings.Cut(version, ":"); ok {
			version = withoutEpoch
		}
	case id.typ == "gem":
		// RubyGems would compare a platform gem's version as a
		// prerelease, so 1.3.0-x86_64-linux would fall in <1.3.0.
		if base, _, ok := strings.Cut(version, "-"); ok && base != "" {
			version = base
		}
	case id.typ == "cran":
		// CRAN binaries are cached under the version qualified by
		// platform and R version (1.2.3_windows_4.3), which a range
		// would compare as another version. CRAN versions have no "_".
		if base, _, ok := strings.Cut(version, "_"); ok && base != "" {
			version = base
		}
	}
	keys := []string{id.key}
	if id.channel != "" {
		keys = append(keys, id.channelKey())
	}
	// The first matching entry in the list that gives a reason gives it,
	// whether it names a channel or not. Each key's ranges are in list
	// order.
	var match *versionRange
	var inRange bool
	for _, key := range keys {
		for i, vr := range r.ranges[key] {
			if match != nil && vr.order > match.order {
				break
			}
			if !vr.contains(version) {
				continue
			}
			inRange = true
			if vr.reason != "" {
				match = &r.ranges[key][i]
				break
			}
		}
	}
	if match == nil {
		return "", inRange
	}
	return match.reason, true
}

// Covers reports whether any entry, an exact version or a range, names a
// version of the package PURL, so that its metadata must be filtered.
func (p *Policy) Covers(packagePURL string) bool {
	r := p.load()
	if r == nil {
		return false
	}
	pkg, err := purl.Parse(packagePURL)
	if err != nil {
		return false
	}
	id := identify(pkg)
	keys := []string{id.key}
	if id.channel != "" {
		keys = append(keys, id.channelKey())
	}
	for _, key := range keys {
		if len(r.packages[key]) != 0 || len(r.ranges[key]) != 0 {
			return true
		}
	}
	return false
}

// identity is the form a PURL is compared in: the same for denylist entries
// and for the PURLs handlers build, however each spells the package.
type identity struct {
	typ     string // PURL type, swift for a generic swift-registry PURL
	key     string // versionless PURL without channel
	channel string // conda channel, if any
	version string
}

func (id identity) channelKey() string {
	return id.key + "?channel=" + id.channel
}

// policyKey is the key an entry is stored under: with its channel, if it
// names one.
func (id identity) policyKey() string {
	if id.channel != "" {
		return id.channelKey()
	}
	return id.key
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
	switch c.Type {
	case "pypi":
		version = pypi.CanonicalVersion(version)
	case "nuget":
		// NuGet ignores build metadata: a package can't have two versions
		// that differ only in it, and downloads leave it out.
		version, _, _ = strings.Cut(version, "+")
	}
	return identity{typ: c.Type, key: packageurl.PolicyPackageKey(key), channel: channel, version: version}
}

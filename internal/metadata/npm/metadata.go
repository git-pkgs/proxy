// Package npm transforms registry metadata without storage or network access.
package npm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/jsonscan"
	"github.com/git-pkgs/proxy/internal/packageurl"
)

var ErrVersionDenied = errors.New("package version blocked by denylist")
var ErrVersionNotFound = errors.New("version not found")

// CooldownPolicy evaluates version age at the caller's supplied time.
type CooldownPolicy interface {
	Enabled() bool
	Evaluate(ecosystem, packagePURL string, publishedAt, evaluatedAt time.Time) cooldown.Decision
}

// LocalVersion is an already approved hosted version and its publication time.
type LocalVersion struct {
	Version     string
	Entry       json.RawMessage
	PublishedAt string
}

// Options supplies the public URL, policy and hosted versions for a rewrite.
// EvaluatedAt is used as given; the transformation never reads the clock.
type Options struct {
	ProxyURL string
	Cooldown CooldownPolicy
	// Denied reports whether the denylist names a version of the package.
	// nil means it names none, and the document needs no denylist filtering.
	Denied func(version string) bool
	// Exempt reports the versions cooldown lets through whatever their age
	// (cooldown.exempt). Nil exempts none.
	Exempt        func(version string) bool
	EvaluatedAt   time.Time
	LocalVersions []LocalVersion
	// Optional callbacks report changes synchronously without retaining events.
	// OnTarballsRewritten is called at most once per document, with how many
	// tarball URLs it pointed at the proxy, and not at all when none.
	OnTarballsRewritten func(count int)
	OnCooldownFilter    func(version, publishedAt string)
}

type transformer struct{ Options }

// Rewrite filters upstream versions and points their tarball and attestation
// URLs at the proxy, preserving untouched JSON values verbatim. Hosted entries
// override upstream versions. The returned version set is unordered. The
// document, denylist and hosted entries are not modified.
func Rewrite(packageName string, body []byte, options Options) ([]byte, []string, error) {
	return (&transformer{options}).rewriteMetadataWithLocal(packageName, body, options.LocalVersions)
}

// Version resolves a version or dist-tag through the filtered packument.
func Version(packageName, specifier string, packument []byte, options Options) ([]byte, error) {
	filtered, _, err := Rewrite(packageName, packument, options)
	if err != nil {
		return nil, err
	}

	target := specifier
	if resolved, ok, err := jsonscan.LookupString(filtered, "dist-tags", specifier); err != nil {
		return nil, err
	} else if ok {
		target = resolved
	}

	if (&transformer{options}).denied(target) {
		return nil, ErrVersionDenied
	}

	versionRaw, err := jsonscan.Lookup(filtered, "versions", target)
	if err != nil {
		return nil, err
	}
	if len(versionRaw) == 0 {
		return nil, ErrVersionNotFound
	}

	var out bytes.Buffer
	(&transformer{options}).writeNPMVersion(&out, packageName, target, versionRaw)
	return out.Bytes(), nil
}

// Abbreviated reports whether body is an abbreviated packument: one with the
// top-level "modified" field the abbreviated format carries and no "time"
// map, which cooldown needs. A full document without a time map, as some
// registries serve, is not abbreviated, and neither is anything that is not
// a JSON object.
//
// Only the member names decide it, so they are read without checking the
// values: a document with a malformed value is still told apart, and is
// rejected later, when it is rewritten.
func Abbreviated(body []byte) bool {
	var hasTime, hasModified bool
	err := jsonscan.EachKeyLoose(body, func(key []byte) {
		switch {
		case jsonscan.KeyIs(key, "time"):
			hasTime = true
		case jsonscan.KeyIs(key, "modified"):
			hasModified = true
		}
	})
	return err == nil && hasModified && !hasTime
}

func (h *transformer) rewriteMetadataWithLocal(packageName string, body []byte, local []LocalVersion) ([]byte, []string, error) {
	doc, err := indexNPMPackument(body)
	if err != nil {
		return nil, nil, err
	}

	versionsRaw := doc.value(doc.versionsAt)
	if len(versionsRaw) == 0 || versionsRaw[0] != '{' {
		version, ok, err := jsonscan.LookupString(body, "version")
		if err != nil {
			return nil, nil, err
		}
		if ok {
			if h.denied(version) {
				return nil, nil, ErrVersionDenied
			}
			var out bytes.Buffer
			if h.writeNPMVersion(&out, packageName, version, body) {
				h.tarballsRewritten(1)
			}
			return out.Bytes(), []string{version}, nil
		}
		if h.Denied != nil {
			return nil, nil, errors.New("npm metadata has no versions object")
		}
		return body, nil, nil // No versions to rewrite
	}

	// The filters only look at which versions exist, so they run on a map of
	// version names alongside the decoded time map and dist-tags.
	versions := make(map[string]any, len(doc.versions))
	for _, e := range doc.versions {
		versions[e.version] = nil
	}
	metadata := map[string]any{}
	timeMap := doc.decodeObject(doc.timeAt, metadata, "time")
	distTags := doc.decodeObject(doc.tagsAt, metadata, "dist-tags")
	timeEntries := len(timeMap)
	originalTags := maps.Clone(distTags)

	h.applyCooldownFiltering(metadata, versions, packageName)
	h.applyDenylistFiltering(metadata, versions)
	for _, e := range local {
		delete(versions, e.Version)
	}

	// Untouched members are copied as they are; the three the filters
	// handled are written from their filtered state, and only when it changed.
	out, err := doc.write(func(out *bytes.Buffer, i int) error {
		switch {
		case i == doc.versionsAt:
			h.writeNPMVersions(out, packageName, body, doc.versions, versions, local)
			return nil
		case i == doc.timeAt && timeMap != nil && (len(timeMap) != timeEntries || len(local) > 0):
			pushedAt := make([][2]string, 0, len(local))
			for _, e := range local {
				pushedAt = append(pushedAt, [2]string{e.Version, e.PublishedAt})
			}
			return jsonscan.WriteFilteredObject(out, doc.value(i), func(key string) bool {
				_, ok := timeMap[key]
				pushed := slices.ContainsFunc(local, func(e LocalVersion) bool { return e.Version == key })
				return ok && !pushed
			}, pushedAt)
		case i == doc.tagsAt && distTags != nil && !reflect.DeepEqual(distTags, originalTags):
			encoded, err := json.Marshal(distTags)
			out.Write(encoded)
			return err
		default:
			out.Write(doc.value(i))
			return nil
		}
	})
	kept := slices.Collect(maps.Keys(versions))
	for _, e := range local {
		kept = append(kept, e.Version)
	}
	return out, kept, err
}

// npmPackument is a packument's top-level members as offsets into its bytes,
// with the positions of the members rewriteMetadata filters, or -1 for those
// it lacks. A key that repeats is recorded at its last occurrence, the one
// JSON.parse keeps.
type npmPackument struct {
	body                       []byte
	members                    []jsonscan.Member
	versionsAt, timeAt, tagsAt int
	// versions lists the entries of the versions object at versionsAt.
	versions []npmVersionEntry
}

// indexNPMPackument reads the document once: the versions object and each
// entry's dist member are found in the same pass as the top-level members.
func indexNPMPackument(body []byte) (*npmPackument, error) {
	doc := &npmPackument{body: body, versionsAt: -1, timeAt: -1, tagsAt: -1}
	end, err := jsonscan.WalkObject(body, 0, func(keyStart, keyEnd, valStart int) (int, error) {
		key := body[keyStart:keyEnd]
		isVersions := jsonscan.KeyIs(key, "versions")
		var valEnd int
		var err error
		if isVersions {
			doc.versions = doc.versions[:0]
		}
		if isVersions && valStart < len(body) && body[valStart] == '{' {
			valEnd, err = doc.indexVersions(valStart)
		} else {
			valEnd, err = jsonscan.SkipValue(body, valStart)
		}
		if err != nil {
			return 0, err
		}
		switch {
		case isVersions:
			doc.versionsAt = len(doc.members)
		case jsonscan.KeyIs(key, "time"):
			doc.timeAt = len(doc.members)
		case jsonscan.KeyIs(key, "dist-tags"):
			doc.tagsAt = len(doc.members)
		}
		doc.members = append(doc.members, jsonscan.Member{KeyStart: keyStart, KeyEnd: keyEnd, ValStart: valStart, ValEnd: valEnd})
		return valEnd, nil
	})
	if err == nil && !jsonscan.OnlySpace(body[end:]) {
		err = errors.New("npm metadata has content after the document")
	}
	return doc, err
}

// indexVersions records the entries of the versions object starting at
// body[start] and returns the index just past it.
func (d *npmPackument) indexVersions(start int) (int, error) {
	body := d.body
	var entry npmVersionEntry
	distMember := func(keyStart, keyEnd, valStart int) (int, error) {
		valEnd, err := jsonscan.SkipValue(body, valStart)
		if err == nil && jsonscan.KeyIs(body[keyStart:keyEnd], "dist") {
			base := entry.member.ValStart
			entry.dist = jsonscan.Member{KeyStart: keyStart - base, KeyEnd: keyEnd - base, ValStart: valStart - base, ValEnd: valEnd - base}
			entry.hasDist = true
		}
		return valEnd, err
	}
	return jsonscan.WalkObject(body, start, func(keyStart, keyEnd, valStart int) (int, error) {
		version, err := jsonscan.Key(body[keyStart:keyEnd])
		if err != nil {
			return 0, err
		}
		entry = npmVersionEntry{version: version, member: jsonscan.Member{KeyStart: keyStart, KeyEnd: keyEnd, ValStart: valStart}}
		var valEnd int
		if valStart < len(body) && body[valStart] == '{' {
			valEnd, err = jsonscan.WalkObject(body, valStart, distMember)
		} else {
			valEnd, err = jsonscan.SkipValue(body, valStart)
		}
		if err != nil {
			return 0, err
		}
		entry.member.ValEnd = valEnd
		d.versions = append(d.versions, entry)
		return valEnd, nil
	})
}

// value returns the raw value of member i, or nil when i is -1.
func (d *npmPackument) value(i int) []byte {
	if i < 0 {
		return nil
	}
	return d.members[i].Value(d.body)
}

// decodeObject decodes member i into metadata[name] and returns it when it is
// an object. The filters edit the returned map in place.
func (d *npmPackument) decodeObject(i int, metadata map[string]any, name string) map[string]any {
	raw := d.value(i)
	if raw == nil {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	metadata[name] = value
	object, _ := value.(map[string]any)
	return object
}

// write assembles the document in member order, with writeValue writing each
// member's value. Earlier duplicates of the filtered keys are dropped: they
// would carry unfiltered data, and JSON.parse ignores them anyway.
func (d *npmPackument) write(writeValue func(out *bytes.Buffer, i int) error) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(len(d.body) + len(d.body)/8)
	out.WriteByte('{')
	first := true
	for i, m := range d.members {
		if i != d.versionsAt && i != d.timeAt && i != d.tagsAt {
			key := m.Key(d.body)
			if jsonscan.KeyIs(key, "versions") || jsonscan.KeyIs(key, "time") || jsonscan.KeyIs(key, "dist-tags") {
				continue
			}
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(m.Key(d.body))
		out.WriteByte(':')
		if err := writeValue(&out, i); err != nil {
			return nil, err
		}
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// npmVersionEntry is one member of a packument's versions object with its
// decoded name. member holds offsets into the document; dist is the entry's
// dist member as offsets into the entry's value, the last one when the key
// repeats.
type npmVersionEntry struct {
	version string
	member  jsonscan.Member
	dist    jsonscan.Member
	hasDist bool
}

// writeNPMVersions writes the versions object, keeping the versions still in
// keep and pointing each kept version's tarball at this proxy, followed by the
// pushed versions in local.
func (h *transformer) writeNPMVersions(out *bytes.Buffer, packageName string, body []byte, entries []npmVersionEntry, keep map[string]any, local []LocalVersion) {
	out.WriteByte('{')
	first := true
	rewritten := 0
	for _, e := range entries {
		if _, ok := keep[e.version]; !ok {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(e.member.Key(body))
		out.WriteByte(':')
		raw := e.member.Value(body)
		if !e.hasDist {
			out.Write(raw)
		} else if h.writeNPMVersionDist(out, packageName, e.version, raw, e.dist) {
			rewritten++
		}
	}
	h.tarballsRewritten(rewritten)
	for _, e := range local {
		if !first {
			out.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(e.Version)
		out.Write(key)
		out.WriteByte(':')
		out.Write(e.Entry)
	}
	out.WriteByte('}')
}

// writeNPMVersion writes one version entry with its dist.tarball and
// dist.attestations.url pointing at this proxy, and reports whether it
// rewrote the tarball. Members that are missing or not strings are written
// unchanged.
func (h *transformer) writeNPMVersion(out *bytes.Buffer, packageName, version string, raw []byte) bool {
	dist, ok, err := jsonscan.FindMember(raw, "dist")
	if err != nil || !ok {
		out.Write(raw)
		return false
	}
	return h.writeNPMVersionDist(out, packageName, version, raw, dist)
}

// writeNPMVersionDist is writeNPMVersion for an entry whose dist member is
// already located.
func (h *transformer) writeNPMVersionDist(out *bytes.Buffer, packageName, version string, raw []byte, dist jsonscan.Member) bool {
	distRaw := dist.Value(raw)

	var buf [2]urlEdit
	edits := buf[:0]
	tarball, ok := stringMember(distRaw, "tarball")
	if ok {
		tarball.replacement = TarballURL(h.ProxyURL, packageName, version, tarball.old)
		edits = append(edits, tarball.shift(dist.ValStart))
	}
	if attestations, found, err := jsonscan.FindMember(distRaw, "attestations"); err == nil && found {
		if att, ok := stringMember(attestations.Value(distRaw), "url"); ok {
			att.replacement = AttestationsURL(h.ProxyURL, packageName, version)
			edits = append(edits, att.shift(dist.ValStart+attestations.ValStart))
		}
	}
	writeEdits(out, raw, edits)
	return tarball.replacement != ""
}

// urlEdit replaces the string value at raw[start:end], which decodes to old,
// with replacement.
type urlEdit struct {
	start, end  int
	old         string
	replacement string
}

func (e urlEdit) shift(offset int) urlEdit {
	e.start += offset
	e.end += offset
	return e
}

// stringMember finds the string member name in obj.
func stringMember(obj []byte, name string) (urlEdit, bool) {
	m, ok, err := jsonscan.FindMember(obj, name)
	if err != nil || !ok || obj[m.ValStart] != '"' {
		return urlEdit{}, false
	}
	var old string
	if err := json.Unmarshal(m.Value(obj), &old); err != nil {
		return urlEdit{}, false
	}
	return urlEdit{start: m.ValStart, end: m.ValEnd, old: old}, true
}

// writeEdits writes raw with the edits applied. There are at most two, which
// may come in either order.
func writeEdits(out *bytes.Buffer, raw []byte, edits []urlEdit) {
	if len(edits) == 2 && edits[1].start < edits[0].start {
		edits[0], edits[1] = edits[1], edits[0]
	}
	pos := 0
	for _, e := range edits {
		encoded, err := json.Marshal(e.replacement)
		if err != nil {
			continue
		}
		out.Write(raw[pos:e.start])
		out.Write(encoded)
		pos = e.end
	}
	out.Write(raw[pos:])
}

// tarballsRewritten reports once per document how many tarball URLs it
// rewrote. A report per version flooded debug logs: packages such as eslint
// list hundreds of versions, and with cooldown on every request rewrites the
// document again.
func (h *transformer) tarballsRewritten(count int) {
	if count > 0 && h.OnTarballsRewritten != nil {
		h.OnTarballsRewritten(count)
	}
}

// applyCooldownFiltering removes versions that are too recently published,
// and updates the dist-tags that named them.
func (h *transformer) applyCooldownFiltering(metadata map[string]any, versions map[string]any, packageName string) {
	if h.Cooldown == nil || !h.Cooldown.Enabled() {
		return
	}

	timeMap, _ := metadata["time"].(map[string]any)
	if timeMap == nil {
		return
	}

	packagePURL := packageurl.MakeString("npm", packageName, "")

	withheld := map[string]bool{}
	for version := range versions {
		publishedStr, ok := timeMap[version].(string)
		if !ok {
			continue
		}
		publishedAt, err := time.Parse(time.RFC3339, publishedStr)
		if err != nil {
			continue
		}
		if !h.Cooldown.Evaluate("npm", packagePURL, publishedAt, h.EvaluatedAt).Allowed &&
			(h.Exempt == nil || !h.Exempt(version)) {
			if h.OnCooldownFilter != nil {
				h.OnCooldownFilter(version, publishedStr)
			}
			delete(versions, version)
			delete(timeMap, version)
			withheld[version] = true
		}
	}

	h.updateDistTags(metadata, versions, withheld)
}

// updateDistTags drops the tags other than latest that name a withheld
// version, as the denylist does, and moves latest when cooldown withholds the
// version it names, the way npm and pnpm move it when their own release-age
// cutoff holds it back (see latestReplacement). latest is removed when no
// version can take its place.
func (h *transformer) updateDistTags(metadata, versions map[string]any, withheld map[string]bool) {
	distTags, ok := metadata["dist-tags"].(map[string]any)
	if !ok {
		return
	}

	for tag, value := range distTags {
		version, _ := value.(string)
		if tag != "latest" && withheld[version] {
			delete(distTags, tag)
		}
	}

	latest, ok := distTags["latest"].(string)
	if !ok {
		return
	}

	if _, exists := versions[latest]; exists {
		return
	}

	if newLatest := latestReplacement(latest, versions, h.denied); newLatest != "" {
		distTags["latest"] = newLatest
	} else if withheld[latest] {
		delete(distTags, "latest")
	}
}

// How well a remaining version stands in for a withheld latest, worst first.
const (
	// The latest's stability, on a lower major.
	latestLowerMajor = iota + 1
	// A prerelease of a stable latest's major.
	latestPrereleaseOfMajor
	// The latest's stability and major.
	latestSameLane
)

// latestReplacement returns the version latest moves to when the version it
// names is withheld: the highest remaining version no newer than it, preferring
// one of its major and stability, then a prerelease of its major, then one of
// its stability on a lower major. So a stable latest never moves to a
// prerelease while a stable version of its major remains, nor to a backport
// published after it. This is the rule pnpm's minimumReleaseAge applies, and
// npm's min-release-age, which picks the highest version before its cutoff,
// lands on the same version whenever latest is the highest release. A denied
// version is passed over: the denylist runs next, and would replace it with the
// highest stable version, past latest. It decides on version strings alone, as
// the streamed rewrite has no manifests.
func latestReplacement(latest string, versions map[string]any, denied func(string) bool) string {
	target, err := semver.StrictNewVersion(latest)
	if err != nil {
		return ""
	}
	targetPrerelease := target.Prerelease() != ""

	var best *semver.Version
	bestTier, result := 0, ""
	for version := range versions {
		candidate, err := semver.StrictNewVersion(version)
		if err != nil || candidate.GreaterThan(target) || denied(version) {
			continue
		}
		tier := 0
		candidatePrerelease := candidate.Prerelease() != ""
		switch {
		case candidatePrerelease == targetPrerelease && candidate.Major() == target.Major():
			tier = latestSameLane
		case candidatePrerelease && !targetPrerelease && candidate.Major() == target.Major():
			tier = latestPrereleaseOfMajor
		case candidatePrerelease == targetPrerelease:
			tier = latestLowerMajor
		default:
			continue
		}
		if tier > bestTier ||
			(tier == bestTier && (candidate.GreaterThan(best) || (candidate.Equal(best) && version > result))) {
			best, bestTier, result = candidate, tier, version
		}
	}
	return result
}

// TarballURL returns the proxy URL that serves the tarball upstream
// lists at tarball for this version.
func TarballURL(proxyURL, packageName, version, tarball string) string {
	filename := tarball
	if idx := strings.LastIndex(tarball, "/"); idx >= 0 {
		filename = tarball[idx+1:]
	}
	if VersionFromFilename(packageName, filename) != version {
		_, shortName, scoped := strings.Cut(packageName, "/")
		if !scoped {
			shortName = packageName
		}
		filename = shortName + "-" + version + ".tgz"
	}

	return fmt.Sprintf("%s/npm/%s/-/%s", proxyURL, EscapeTarballPackage(packageName), filename)
}

// EscapeTarballPackage escapes a package name for a tarball path. A scoped
// name keeps its slash, as the registry writes it, so clients that derive
// tarball URLs from the registry URL get the same one.
func EscapeTarballPackage(packageName string) string {
	scope, name, scoped := strings.Cut(packageName, "/")
	if scoped && strings.HasPrefix(scope, "@") && len(scope) > 1 && name != "" && !strings.Contains(name, "/") {
		return url.PathEscape(scope) + "/" + url.PathEscape(name)
	}
	return url.PathEscape(packageName)
}

// AttestationsURL returns the proxy URL that serves the attestations of a
// version, in the form the npm registry uses: the package name with its scope
// slash encoded, "@", and the version.
func AttestationsURL(proxyURL, packageName, version string) string {
	return fmt.Sprintf("%s/npm/-/npm/v1/attestations/%s@%s", proxyURL, url.PathEscape(packageName), url.PathEscape(version))
}

// VersionFromFilename extracts a version from an npm tarball filename.
func VersionFromFilename(packageName, filename string) string {
	// Remove .tgz extension
	if !strings.HasSuffix(filename, ".tgz") {
		return ""
	}
	base := strings.TrimSuffix(filename, ".tgz")

	// For scoped packages, the filename uses the short name
	shortName := packageName
	if _, name, scoped := strings.Cut(packageName, "/"); scoped {
		shortName = name
	}

	// Expected format: {shortName}-{version}
	prefix := shortName + "-"
	if !strings.HasPrefix(base, prefix) {
		return ""
	}

	return strings.TrimPrefix(base, prefix)
}

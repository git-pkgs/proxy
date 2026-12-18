// Package pypi transforms PyPI metadata without storage or network access.
package pypi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/proxy/internal/jsonscan"
	"github.com/git-pkgs/proxy/internal/packageurl"
	"golang.org/x/net/html"
)

const minSubmatchParts = 2 // full match + first capture group

// CooldownPolicy evaluates release age at the caller's supplied time.
type CooldownPolicy interface {
	Enabled() bool
	Evaluate(ecosystem, packagePURL string, publishedAt, evaluatedAt time.Time) cooldown.Decision
}

// Options supplies the public and download URLs, the policy and the callbacks
// for a rewrite. EvaluatedAt is used as given; the transformation never reads
// the clock.
type Options struct {
	// ProxyURL is the proxy's public URL; DownloadURL is the host files are
	// served from upstream, such as https://files.pythonhosted.org.
	ProxyURL string
	// DownloadURL may include a path prefix, such as a repository of
	// https://host/artifactory/api/pypi/repo; ArtifactPath serves files below it.
	DownloadURL string
	// PageURL is the URL of the document being rewritten. Links relative to it
	// resolve against it. Without it only absolute links are rewritten.
	PageURL     string
	Cooldown    CooldownPolicy
	EvaluatedAt time.Time
	// Denied reports whether the denylist names a version of a package.
	// The simple API rewrites pass the project as a file's name spells it,
	// or "" for the PEP 700 versions list, since a page lists one project's
	// files; a caller that knows the page's project can ignore name.
	Denied func(name, version string) bool
	// Exempt reports whether cooldown lets a version of a package through
	// whatever its age (cooldown.exempt). Nil exempts none.
	Exempt func(name, version string) bool
	// Optional callbacks report changes synchronously. OnFiltered is called
	// for each release the JSON API rewrite leaves out, OnWithheld for each
	// of those that cooldown held back, with its newest upload time.
	OnFiltered func(name, version string)
	OnWithheld func(name, version string, publishedAt time.Time)
}

var (
	// simpleLinkRe matches a whole anchor tag: <a ...href="...">filename</a>.
	simpleLinkRe = regexp.MustCompile(`<a[^>]+href="[^"]*"[^>]*>[^<]+</a>`)
	// simpleLinkTextRe captures an anchor's text.
	simpleLinkTextRe = regexp.MustCompile(`>([^<]+)</a>`)
)

// simpleFilter returns whether a simple page leaves out the files of a
// version: one in filteredVersions or one o.Denied names. It returns nil when
// the page leaves out nothing.
func simpleFilter(filteredVersions map[string]bool, o Options) func(name, version string) bool {
	if len(filteredVersions) == 0 && o.Denied == nil {
		return nil
	}
	filteredVersions = canonicalVersions(filteredVersions)
	return func(name, version string) bool {
		return version != "" && (filteredVersions[CanonicalVersion(version)] || o.denied(name, version))
	}
}

// RewriteSimpleHTML rewrites package URLs in simple API HTML to point at the
// proxy. Links for the versions in filteredVersions and those o.Denied names
// are removed entirely.
func RewriteSimpleHTML(body []byte, filteredVersions map[string]bool, o Options) []byte {
	if filter := simpleFilter(filteredVersions, o); filter != nil {
		withheld := func(label []byte) bool {
			return filter(FilenameIdentity(strings.TrimSpace(string(label))))
		}
		if hasWithheldLabel(body, withheld) {
			body = simpleLinkRe.ReplaceAllFunc(body, func(match []byte) []byte {
				parts := simpleLinkTextRe.FindSubmatch(match)
				if len(parts) >= minSubmatchParts && withheld(parts[1]) {
					return nil
				}
				return match
			})
		}
	}
	return rewriteResolvedHrefs(RewriteDownloadHrefs(body, o), o)
}

// The href filter usually removes all withheld files before this pass.
// Only match whole anchors if their display text could remove another link.
func hasWithheldLabel(body []byte, withheld func([]byte) bool) bool {
	const closeTag = "</a>"
	for pos := 0; pos < len(body); {
		offset := bytes.Index(body[pos:], []byte(closeTag))
		if offset < 0 {
			break
		}
		end := pos + offset
		// simpleLinkTextRe starts at the first > after the preceding <.
		start := bytes.LastIndexByte(body[:end], '<') + 1
		_, label, ok := bytes.Cut(body[start:end], []byte(">"))
		if ok && len(label) > 0 && withheld(label) {
			return true
		}
		pos = end + len(closeTag)
	}
	return false
}

// RewriteDownloadHrefs points href attributes for files on the download host
// at the proxy. It makes the same replacements as the regular expression
// `href="(<download URL>/packages/[^"]+)"` would: an href whose URL starts
// with the download host's /packages/ and has at least one more character
// before the closing quote. Finding the literal prefix is many times faster
// than running the regular expression over every link.
func RewriteDownloadHrefs(body []byte, o Options) []byte {
	from := []byte(`href="` + o.DownloadURL + `/packages/`)
	// The download route is /pypi/packages/{path...} and keeps the path
	// from the download host, /packages/ included.
	to := []byte(`href="` + o.ProxyURL + `/pypi/packages/packages/`)

	var out []byte
	done := 0 // body[:done] is in out already
	for search := 0; ; {
		i := bytes.Index(body[search:], from)
		if i < 0 {
			break
		}
		start := search + i
		rest := start + len(from)
		end := bytes.IndexByte(body[rest:], '"')
		if end <= 0 {
			// No closing quote, or nothing before it: not a match. The
			// regular expression would go on looking from the next byte.
			search = start + 1
			continue
		}
		if out == nil {
			out = make([]byte, 0, len(body)+len(body)/8)
		}
		out = append(out, body[done:start]...)
		out = append(out, to...)
		done = rest
		search = rest + end + 1
	}
	if out == nil {
		return body
	}
	return append(out, body[done:]...)
}

// FilterSimpleHTMLLinks removes the links to files of the given versions and
// of those o.Denied names, read from their hrefs rather than their display
// text. Tokenization handles single quotes, entity escaping and nested link
// text without reserializing the rest of the index.
func FilterSimpleHTMLLinks(body []byte, versions map[string]bool, o Options) []byte {
	filter := simpleFilter(versions, o)
	if filter == nil {
		return body
	}
	var result bytes.Buffer
	z := html.NewTokenizer(bytes.NewReader(body))
	skip := false
	for {
		tokenType := z.Next()
		if tokenType == html.ErrorToken {
			return result.Bytes()
		}
		raw := append([]byte(nil), z.Raw()...)
		if tokenType == html.StartTagToken || tokenType == html.SelfClosingTagToken {
			token := z.Token()
			if token.Data == "a" {
				skip = deniedSimpleLink(token, filter)
			}
		} else if tokenType == html.EndTagToken && z.Token().Data == "a" {
			if skip {
				skip = false
				continue
			}
		}
		if !skip {
			result.Write(raw)
		}
	}
}

func deniedSimpleLink(token html.Token, filter func(name, version string) bool) bool {
	for _, attr := range token.Attr {
		if attr.Key != "href" {
			continue
		}
		u, err := url.Parse(attr.Val)
		if err != nil {
			continue
		}
		if filter(FilenameIdentity(path.Base(u.Path))) {
			return true
		}
	}
	return false
}

// RewriteSimpleJSON rewrites a PEP 691 simple API document: file URLs point
// at the proxy, and the files and versions of filteredVersions and those
// o.Denied names are left out.
//
// A document as registries write it is rewritten in place: members and file
// entries keep the order and bytes upstream sent, apart from the URLs.
func RewriteSimpleJSON(body []byte, filteredVersions map[string]bool, o Options) ([]byte, error) {
	out, err := rewriteSimpleJSONInPlace(body, filteredVersions, o)
	if errors.Is(err, errUnusualDocument) {
		return rewriteSimpleJSONDecoded(body, filteredVersions, o)
	}
	return out, err
}

// errUnusualDocument reports a document the in-place rewrite leaves to the
// decoding one: text that isn't UTF-8 or escapes a surrogate, or a member
// the filter reads (files, versions, a file's filename or url) that repeats
// or also appears spelled in another case. Copying such a document through
// could show a client that takes the first of two members, or matches names
// in any case, a file the filter never looked at.
var errUnusualDocument = errors.New("pypi simple json is not in the usual form")

func rewriteSimpleJSONInPlace(body []byte, filteredVersions map[string]bool, o Options) ([]byte, error) {
	if !utf8.Valid(body) || bytes.Contains(body, []byte(`\ud`)) || bytes.Contains(body, []byte(`\uD`)) {
		return nil, errUnusualDocument
	}
	doc := simpleDocument{body: body, filter: simpleFilter(filteredVersions, o), filesAt: -1, versionsAt: -1}
	end, err := jsonscan.WalkObject(body, 0, doc.member)
	if errors.Is(err, errUnusualDocument) {
		return nil, err
	}
	if err == nil && !jsonscan.OnlySpace(body[end:]) {
		err = jsonscan.ErrMalformed
	}
	if err != nil {
		return nil, fmt.Errorf("parsing pypi simple json: %w", err)
	}
	if doc.filesAt < 0 || !doc.filesListed {
		return nil, errors.New("pypi simple json response has no files array")
	}

	var out bytes.Buffer
	out.Grow(len(body) + len(body)/8)
	out.WriteByte('{')
	for i, m := range doc.members {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(m.Key(body))
		out.WriteByte(':')
		switch {
		case i == doc.filesAt:
			doc.writeFiles(&out, o)
		case i == doc.versionsAt && doc.versions != nil:
			writeJSONList(&out, body, doc.versions)
		default:
			out.Write(m.Value(body))
		}
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// rewriteSimpleJSONDecoded rewrites the document by decoding all of it.
func rewriteSimpleJSONDecoded(body []byte, filteredVersions map[string]bool, o Options) ([]byte, error) {
	var metadata map[string]any
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, err
	}

	files, ok := metadata["files"].([]any)
	if !ok {
		return nil, errors.New("pypi simple json response has no files array")
	}
	filter := simpleFilter(filteredVersions, o)

	rewrittenFiles := make([]any, 0, len(files))
	for _, file := range files {
		entry, ok := file.(map[string]any)
		if !ok {
			rewrittenFiles = append(rewrittenFiles, file)
			continue
		}

		if filename, ok := entry["filename"].(string); ok && filter != nil && filter(FilenameIdentity(filename)) {
			continue
		}

		rewriteURLEntry(entry, o)
		rewrittenFiles = append(rewrittenFiles, entry)
	}

	metadata["files"] = rewrittenFiles

	// The versions list (PEP 700) loses the filtered versions too, whose
	// files were all left out above.
	if versions, ok := metadata["versions"].([]any); ok && filter != nil {
		keptVersions := make([]any, 0, len(versions))
		for _, v := range versions {
			if version, ok := v.(string); ok && filter("", version) {
				continue
			}
			keptVersions = append(keptVersions, v)
		}
		metadata["versions"] = keptVersions
	}
	return json.Marshal(metadata)
}

// namedLike reports whether a quoted member name decodes to a or b in any
// letter case.
func namedLike(quoted []byte, a, b string) bool {
	plain := true
	for _, c := range quoted {
		if c == '\\' || c >= utf8.RuneSelf {
			plain = false
			break
		}
	}
	if plain {
		name := quoted[1 : len(quoted)-1]
		return len(name) == len(a) && strings.EqualFold(string(name), a) ||
			len(name) == len(b) && strings.EqualFold(string(name), b)
	}
	name, err := jsonscan.Key(quoted)
	return err != nil || strings.EqualFold(name, a) || strings.EqualFold(name, b)
}

// simpleDocument is a PEP 691 document as offsets into its bytes: its
// top-level members, the file entries it keeps and, when versions are
// filtered, the elements of the versions list it keeps.
type simpleDocument struct {
	body    []byte
	filter  func(name, version string) bool // nil when nothing is left out
	members []jsonscan.Member
	// filesAt and versionsAt index the files and versions members, or are
	// -1. filesListed is whether the files member is an array.
	filesAt, versionsAt int
	filesListed         bool
	files               []simpleFile
	versions            []jsonscan.Member // nil when the list is copied as it is

	// The file entry being read: its filename and url members.
	filename, url jsonscan.Member
}

// simpleFile is a kept file entry. url is its url member when that is a
// string, with ValStart 0 otherwise.
type simpleFile struct {
	start, end int
	url        jsonscan.Member
}

func (d *simpleDocument) member(keyStart, keyEnd, valStart int) (int, error) {
	body := d.body
	name := body[keyStart:keyEnd]
	var valEnd int
	var err error
	isFiles, isVersions := jsonscan.KeyIs(name, "files"), jsonscan.KeyIs(name, "versions")
	switch {
	case isFiles && d.filesAt >= 0, isVersions && d.versionsAt >= 0,
		!isFiles && !isVersions && namedLike(name, "files", "versions"):
		return 0, errUnusualDocument
	case isFiles:
		d.filesAt, d.filesListed = len(d.members), body[valStart] == '['
		if d.filesListed {
			valEnd, err = jsonscan.WalkArray(body, valStart, d.file)
		} else {
			valEnd, err = jsonscan.SkipValue(body, valStart)
		}
	case isVersions:
		d.versionsAt = len(d.members)
		if body[valStart] == '[' && d.filter != nil {
			d.versions = []jsonscan.Member{}
			valEnd, err = jsonscan.WalkArray(body, valStart, d.version)
		} else {
			valEnd, err = jsonscan.SkipValue(body, valStart)
		}
	default:
		valEnd, err = jsonscan.SkipValue(body, valStart)
	}
	d.members = append(d.members, jsonscan.Member{KeyStart: keyStart, KeyEnd: keyEnd, ValStart: valStart, ValEnd: valEnd})
	return valEnd, err
}

// file reads one element of the files array, and keeps it unless it is a
// file of a filtered version.
func (d *simpleDocument) file(start int) (int, error) {
	body := d.body
	if body[start] != '{' {
		end, err := jsonscan.SkipValue(body, start)
		d.files = append(d.files, simpleFile{start: start, end: end})
		return end, err
	}
	d.filename, d.url = jsonscan.Member{}, jsonscan.Member{}
	end, err := jsonscan.WalkObject(body, start, d.fileMember)
	if err != nil {
		return 0, err
	}
	if d.filter != nil {
		if filename, ok := jsonString(body, d.filename); ok && d.filter(FilenameIdentity(filename)) {
			return end, nil
		}
	}
	file := simpleFile{start: start, end: end}
	if d.url.ValStart > 0 && body[d.url.ValStart] == '"' {
		file.url = d.url
	}
	d.files = append(d.files, file)
	return end, nil
}

func (d *simpleDocument) fileMember(keyStart, keyEnd, valStart int) (int, error) {
	valEnd, err := jsonscan.SkipValue(d.body, valStart)
	m := jsonscan.Member{KeyStart: keyStart, KeyEnd: keyEnd, ValStart: valStart, ValEnd: valEnd}
	name := d.body[keyStart:keyEnd]
	isFilename, isURL := jsonscan.KeyIs(name, "filename"), jsonscan.KeyIs(name, "url")
	switch {
	case isFilename && d.filename.ValEnd != 0, isURL && d.url.ValEnd != 0,
		!isFilename && !isURL && namedLike(name, "filename", "url"):
		return 0, errUnusualDocument
	case isFilename:
		d.filename = m
	case isURL:
		d.url = m
	}
	return valEnd, err
}

// version reads one element of the versions list, and keeps it unless it
// names a filtered version.
func (d *simpleDocument) version(start int) (int, error) {
	end, err := jsonscan.SkipValue(d.body, start)
	if err != nil {
		return 0, err
	}
	element := jsonscan.Member{ValStart: start, ValEnd: end}
	if version, ok := jsonString(d.body, element); !ok || !d.filter("", version) {
		d.versions = append(d.versions, element)
	}
	return end, nil
}

// writeFiles writes the files array with each kept entry's URL on the
// download host pointing at the proxy.
func (d *simpleDocument) writeFiles(out *bytes.Buffer, o Options) {
	body := d.body
	from := o.DownloadURL + "/packages/"
	// A URL written without escapes is matched and replaced as bytes.
	var quoted bytes.Buffer
	writeJSONString(&quoted, o.ProxyURL+"/pypi/packages")
	to := quoted.Bytes()[:quoted.Len()-1]
	rawFrom := []byte(`"` + from)

	out.WriteByte('[')
	for i, f := range d.files {
		if i > 0 {
			out.WriteByte(',')
		}
		raw := f.url.Value(body)
		switch {
		case f.url.ValEnd == 0:
			out.Write(body[f.start:f.end])
		case bytes.IndexByte(raw, '\\') < 0 && bytes.HasPrefix(raw, rawFrom):
			out.Write(body[f.start:f.url.ValStart])
			out.Write(to)
			out.Write(raw[1+len(o.DownloadURL):])
			out.Write(body[f.url.ValEnd:f.end])
		default:
			target, ok := jsonString(body, f.url)
			proxied, served := "", false
			if ok {
				proxied, served = o.proxiedFileURL(target)
			}
			if !served {
				out.Write(body[f.start:f.end])
				continue
			}
			out.Write(body[f.start:f.url.ValStart])
			writeJSONString(out, proxied)
			out.Write(body[f.url.ValEnd:f.end])
		}
	}
	out.WriteByte(']')
}

// jsonString decodes the value of m when it is a string.
func jsonString(body []byte, m jsonscan.Member) (string, bool) {
	if m.ValEnd == 0 || body[m.ValStart] != '"' {
		return "", false
	}
	raw := m.Value(body)
	if bytes.IndexByte(raw, '\\') < 0 && utf8.Valid(raw) {
		return string(raw[1 : len(raw)-1]), true
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err == nil
}

// writeJSONString writes s as a JSON string, without the escaping of <, >
// and & that json.Marshal adds for HTML.
func writeJSONString(out *bytes.Buffer, s string) {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out.Truncate(out.Len() - 1) // Encode ends with a newline
}

func writeJSONList(out *bytes.Buffer, body []byte, elements []jsonscan.Member) {
	out.WriteByte('[')
	for i, e := range elements {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(e.Value(body))
	}
	out.WriteByte(']')
}

// RewriteJSON rewrites a JSON API document, a package's or one version's:
// releases the denylist names or cooldown holds back are left out, and file
// URLs point at the proxy. It also returns what it kept: the releases, and
// the current version's files unless they were dropped.
func RewriteJSON(body []byte, o Options) ([]byte, []string, error) {
	var metadata map[string]any
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, nil, err
	}

	packageName, _ := documentName(metadata)
	packagePURL := ""
	if packageName != "" {
		packagePURL = packageurl.MakeString("pypi", packageName, "")
	}

	filterAndRewriteReleases(metadata, packageName, packagePURL, o)
	filterAndRewriteURLs(metadata, packagePURL, o)

	var kept []string
	if releases, ok := metadata["releases"].(map[string]any); ok {
		kept = slices.Collect(maps.Keys(releases))
	}
	if urls, ok := metadata["urls"].([]any); ok && len(urls) > 0 {
		// Not a valid release key, so it can't be confused with one.
		kept = append(kept, "\x00urls")
	}

	out, err := json.Marshal(metadata)
	return out, kept, err
}

// filterAndRewriteReleases applies the denylist and cooldown to the releases
// map and rewrites the URLs of the files it keeps.
func filterAndRewriteReleases(metadata map[string]any, packageName, packagePURL string, o Options) {
	releases, ok := metadata["releases"].(map[string]any)
	if !ok {
		return
	}

	for version, files := range releases {
		denied := o.denied(packageName, version)
		held, publishedAt := false, time.Time{}
		if !denied {
			held, publishedAt = heldBack(packagePURL, packageName, version, files, o)
		}
		if denied || held {
			if o.OnFiltered != nil {
				o.OnFiltered(packageName, version)
			}
			if held && o.OnWithheld != nil {
				o.OnWithheld(packageName, version, publishedAt)
			}
			delete(releases, version)
			continue
		}

		rewriteFileEntries(files, o)
	}
}

// filterAndRewriteURLs applies the denylist and cooldown to the urls array,
// the current version's files, and rewrites the URLs it keeps.
func filterAndRewriteURLs(metadata map[string]any, packagePURL string, o Options) {
	urls, ok := metadata["urls"].([]any)
	if !ok {
		return
	}

	name, version := documentNameVersion(metadata)
	if o.denied(name, version) {
		metadata["urls"] = []any{}
	} else if held, publishedAt := heldBack(packagePURL, name, version, urls, o); held {
		if o.OnWithheld != nil {
			o.OnWithheld(name, version, publishedAt)
		}
		metadata["urls"] = []any{}
	}

	if urls, ok := metadata["urls"].([]any); ok {
		for _, u := range urls {
			if umap, ok := u.(map[string]any); ok {
				rewriteURLEntry(umap, o)
			}
		}
	}
}

func (o Options) denied(name, version string) bool {
	return o.Denied != nil && o.Denied(name, version)
}

// heldBack reports whether cooldown holds a release back, and the newest
// upload time that decided it.
func heldBack(packagePURL, name, version string, files any, o Options) (bool, time.Time) {
	if o.Cooldown == nil || !o.Cooldown.Enabled() || packagePURL == "" {
		return false, time.Time{}
	}
	filesArr, ok := files.([]any)
	if !ok {
		return false, time.Time{}
	}
	publishedAt := newestUploadTime(filesArr)
	held := !publishedAt.IsZero() && !o.Cooldown.Evaluate("pypi", packagePURL, publishedAt, o.EvaluatedAt).Allowed &&
		(o.Exempt == nil || !o.Exempt(name, version))
	return held, publishedAt
}

func rewriteFileEntries(files any, o Options) {
	filesArr, ok := files.([]any)
	if !ok {
		return
	}
	for _, f := range filesArr {
		if fmap, ok := f.(map[string]any); ok {
			rewriteURLEntry(fmap, o)
		}
	}
}

// documentName returns the package name a JSON API document gives.
func documentName(metadata map[string]any) (string, bool) {
	info, ok := metadata["info"].(map[string]any)
	if !ok {
		return "", false
	}
	name, ok := info["name"].(string)
	return name, ok
}

func documentNameVersion(metadata map[string]any) (name, version string) {
	info, _ := metadata["info"].(map[string]any)
	name, _ = info["name"].(string)
	version, _ = info["version"].(string)
	return name, version
}

// newestUploadTime returns the most recent upload_time_iso_8601 of a list of
// file entries.
func newestUploadTime(files []any) time.Time {
	var newest time.Time
	for _, f := range files {
		fmap, ok := f.(map[string]any)
		if !ok {
			continue
		}
		ts, ok := fmap["upload_time_iso_8601"].(string)
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			continue
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest
}

// rewriteURLEntry points a file entry's URL on the download host at the proxy.
func rewriteURLEntry(entry map[string]any, o Options) {
	urlStr, ok := entry["url"].(string)
	if !ok {
		return
	}
	if proxied, served := o.proxiedFileURL(urlStr); served {
		entry["url"] = proxied
	}
}

// proxiedFileURL is the proxy URL for a file link the proxy serves: one on the
// download host below /packages/, as PyPI.org links them, or one ArtifactPath
// resolves below a custom download base. Other links are not served.
func (o Options) proxiedFileURL(target string) (string, bool) {
	if strings.HasPrefix(target, o.DownloadURL+"/packages/") {
		return o.ProxyURL + "/pypi/packages" + strings.TrimPrefix(target, o.DownloadURL), true
	}
	if path, fragment, ok := o.ArtifactPath(target); ok {
		return o.proxyArtifactURL(path, fragment), true
	}
	return "", false
}

// ReleaseTimes returns each release's newest upload time from a JSON API
// document, zero for a release without one.
//
// The document is read in place, in one pass that also checks it is
// well-formed. A value of another type than expected is passed over and the
// rest is still read, so a file entry without a usable time doesn't count,
// and a release that isn't a list of files has no time.
func ReleaseTimes(body []byte) (map[string]time.Time, error) {
	var times map[string]time.Time
	end, err := jsonscan.WalkObject(body, 0, func(keyStart, keyEnd, valStart int) (int, error) {
		if jsonscan.KeyIs(body[keyStart:keyEnd], "releases") {
			switch body[valStart] {
			case '{':
				if times == nil {
					times = map[string]time.Time{}
				}
				return readReleaseTimes(body, valStart, times)
			case 'n':
				times = nil
			}
		}
		return jsonscan.SkipValue(body, valStart)
	})
	if err == nil && !jsonscan.OnlySpace(body[end:]) {
		err = jsonscan.ErrMalformed
	}
	if err != nil {
		return nil, fmt.Errorf("parsing pypi json metadata: %w", err)
	}
	if times == nil {
		return nil, errors.New("pypi json metadata has no releases")
	}
	return times, nil
}

// readReleaseTimes adds the newest upload time of each release in the
// releases object starting at body[start] to times, and returns the index
// just past the object.
func readReleaseTimes(body []byte, start int, times map[string]time.Time) (int, error) {
	var newest time.Time
	var uploaded []byte
	member := func(keyStart, keyEnd, valStart int) (int, error) {
		valEnd, err := jsonscan.SkipValue(body, valStart)
		if err == nil && body[valStart] == '"' && jsonscan.KeyIs(body[keyStart:keyEnd], "upload_time_iso_8601") {
			uploaded = body[valStart:valEnd]
		}
		return valEnd, err
	}
	file := func(start int) (int, error) {
		if body[start] != '{' {
			return jsonscan.SkipValue(body, start)
		}
		uploaded = nil
		end, err := jsonscan.WalkObject(body, start, member)
		if err != nil || uploaded == nil {
			return end, err
		}
		if at, ok := uploadTime(uploaded); ok && at.After(newest) {
			newest = at
		}
		return end, nil
	}
	return jsonscan.WalkObject(body, start, func(keyStart, keyEnd, valStart int) (int, error) {
		version, err := jsonscan.Key(body[keyStart:keyEnd])
		if err != nil {
			return 0, err
		}
		newest = time.Time{}
		var end int
		if body[valStart] == '[' {
			end, err = jsonscan.WalkArray(body, valStart, file)
		} else {
			end, err = jsonscan.SkipValue(body, valStart)
		}
		if err != nil {
			return 0, err
		}
		times[version] = newest
		return end, nil
	})
}

// uploadTime parses a quoted RFC 3339 time.
func uploadTime(quoted []byte) (time.Time, bool) {
	text, err := jsonscan.Key(quoted)
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, text)
	return at, err == nil
}

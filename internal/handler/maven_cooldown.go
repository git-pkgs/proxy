package handler

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/maven"
)

// Maven cooldown measures a version by the Last-Modified header of its .pom.
// On Maven Central that is the time the version was deployed. The header is
// read once per version and stored in the versions table, since release
// files don't change.
//
// maven-metadata.xml has a single <lastUpdated> for the whole artifact, so
// the proxy only looks at versions that can still be in cooldown: none when
// <lastUpdated> is older than the window, and otherwise the versions from
// the end of the list back to the first one that is old enough. Maven
// Central blocks clients that send bursts of requests, so the proxy doesn't
// read every version's time.
//
// SNAPSHOT versions are left alone: their files change after publishing.

const errMavenCooldown = "version is in cooldown"

// mavenTimeUserAgent is the User-Agent of publish-time requests, the one
// the artifact fetcher sends.
const mavenTimeUserAgent = "git-pkgs-proxy/1.0"

const (
	mavenMetadataFile = maven.MetadataFile
	mavenSnapshot     = maven.Snapshot
)

// mavenChecksums are the checksum files served beside maven-metadata.xml.
// With cooldown on they are computed from the metadata as served.
var mavenChecksums = map[string]func() hash.Hash{
	".md5":    md5.New,
	".sha1":   sha1.New,
	".sha256": sha256.New,
	".sha512": sha512.New,
}

func (h *MavenHandler) cooldownEnabled() bool {
	return h.proxy.Cooldown != nil && h.proxy.Cooldown.Enabled()
}

// cooldownApplies reports whether cooldown applies to a package.
func (h *MavenHandler) cooldownApplies(group, artifact string) bool {
	return h.cooldownEnabled() && h.proxy.Cooldown.For("maven", mavenPackagePURL(group, artifact)) != 0
}

func mavenPackagePURL(group, artifact string) string {
	return maven.PackagePURL(group, artifact)
}

// mavenCoordinates returns the group and artifact of an artifact directory
// such as com/google/guava/guava; see maven.Coordinates.
func mavenCoordinates(artifactDir string) (group, artifact string, ok bool) {
	return maven.Coordinates(artifactDir)
}

// usableMavenVersion reports whether version can be put in a URL path as
// one segment; see maven.UsableVersion.
func usableMavenVersion(version string) bool {
	return maven.UsableVersion(version)
}

// mavenTimeKey returns the versions-table PURLs a version's time is stored
// under. A named repository's keys carry its upstream as repository_url:
// the same coordinates there can have been published at another time than
// in the default repository.
func (h *MavenHandler) mavenTimeKey(source mavenSource, group, artifact, version string) (versionPURL, packagePURL string, ok bool) {
	if h.proxy.DB == nil {
		return "", "", false
	}
	name := group + ":" + artifact
	versionPURL, packagePURL = canonicalVersionPURL("maven", name, version), canonicalPackagePURL("maven", name)
	if source.name != "" {
		qualifier := "?repository_url=" + url.QueryEscape(source.upstreamURL)
		versionPURL += qualifier
		packagePURL += qualifier
	}
	return versionPURL, packagePURL, true
}

// publishTime returns a version's publish time from the versions table, or
// from the Last-Modified of its .pom, which is then stored. A version
// without a .pom, or whose .pom has no Last-Modified, gets the zero time and
// is let through, as in the other ecosystems. A failed request is an error,
// so a rate-limited upstream can't let a version through.
func (h *MavenHandler) publishTime(ctx context.Context, source mavenSource, artifactDir, version string) (time.Time, error) {
	group, artifact, ok := mavenCoordinates(artifactDir)
	if !ok || !usableMavenVersion(version) {
		return time.Time{}, nil
	}
	versionPURL, packagePURL, store := h.mavenTimeKey(source, group, artifact, version)
	if store {
		if published, ok := h.proxy.storedPublishTime(versionPURL); ok {
			return published, nil
		}
	}

	pomPath := artifactDir + "/" + version + "/" + artifact + "-" + version + ".pom"
	published, found, err := h.pomLastModified(ctx, source.upstreamURL+"/"+pomPath)
	if err == nil && !found && source.fallbackURL != "" {
		published, _, err = h.pomLastModified(ctx, source.fallbackURL+"/"+pomPath)
	}
	if err != nil {
		return time.Time{}, err
	}
	if store && !published.IsZero() {
		if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, packagePURL, published); err != nil {
			h.proxy.Logger.Warn("cooldown: could not store maven publish time",
				"group", group, "artifact", artifact, "version", version, "error", err)
		}
	}
	return published, nil
}

// cooldownFromDownload returns a context that stores the publish time of a
// version from the download of its .pom or Gradle .module, the time already
// stored, and whether the cooldown check is to run after the download. It
// does so only for those files of a version whose time is not stored yet;
// for anything else the check runs before. Both files are deployed with the
// version, and whichever a client fetches first gives its time, also with
// cooldown off.
func (h *MavenHandler) cooldownFromDownload(ctx context.Context, source mavenSource, urlPath, version string) (context.Context, time.Time, bool) {
	group, artifact, ok := publishFile(urlPath, version)
	if !ok {
		return ctx, time.Time{}, false
	}
	versionPURL, packagePURL, store := h.mavenTimeKey(source, group, artifact, version)
	if !store {
		return ctx, time.Time{}, false
	}
	if stored, ok := h.proxy.storedPublishTime(versionPURL); ok {
		return ctx, stored, false
	}
	return WithUpstreamLastModified(ctx, func(published time.Time) {
		if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, packagePURL, published); err != nil {
			h.proxy.Logger.Warn("could not store maven publish time",
				"group", group, "artifact", artifact, "version", version, "error", err)
		}
	}), time.Time{}, h.cooldownEnabled()
}

// publishFile returns the coordinates of a release's .pom or Gradle
// .module. ok is false for any other file and for a SNAPSHOT.
func publishFile(urlPath, version string) (group, artifact string, ok bool) {
	if strings.HasSuffix(version, mavenSnapshot) || !usableMavenVersion(version) {
		return "", "", false
	}
	group, artifact, ok = mavenCoordinates(path.Dir(path.Dir(urlPath)))
	base := artifact + "-" + version
	if !ok || (path.Base(urlPath) != base+".pom" && path.Base(urlPath) != base+".module") {
		return "", "", false
	}
	return group, artifact, true
}

// pomTimeWait bounds a request's wait for a lookup, pomTimeLookup the lookup,
// and pomTimeRetry the pause before a timeless lookup or a timed-out wait.
var (
	pomTimeWait   = time.Second
	pomTimeLookup = 30 * time.Second
	pomTimeRetry  = 5 * time.Minute
)

// maxTimeLookups bounds timeLookups.
const maxTimeLookups = 10000

// maxRunningLookups bounds the lookups running at once, so a slow
// upstream holds at most that many HEADs open.
const maxRunningLookups = 8

// timeLookup is a read of a version's publish time from upstream.
type timeLookup struct {
	done      chan struct{} // closed when published is set
	published time.Time
	retry     time.Time // zero while running
}

// servePublishTime sets Last-Modified on a release's .pom or .module to the
// version's publish time. stored is the time cooldownFromDownload read,
// zero when none was stored; cached is false for a file fetched just now.
func (h *MavenHandler) servePublishTime(w http.ResponseWriter, r *http.Request, source mavenSource, urlPath, version string, stored time.Time, cached bool) {
	group, artifact, ok := publishFile(urlPath, version)
	if !ok {
		return
	}
	versionPURL, _, ok := h.mavenTimeKey(source, group, artifact, version)
	if !ok {
		return
	}
	// Without a stored time, the download or the cooldown check may have
	// stored one since.
	published := stored
	if published.IsZero() {
		published, _ = h.proxy.storedPublishTime(versionPURL)
	}
	// With cooldown, checkCooldown has already asked upstream, except for
	// an exempt version.
	if published.IsZero() && (!h.cooldownApplies(group, artifact) || h.proxy.cooldownExempt("maven", group+":"+artifact, version)) {
		published = h.waitTime(r.Context(), h.lookupTime(source, path.Dir(path.Dir(urlPath)), version, versionPURL, cached))
	}
	if published.IsZero() {
		return
	}
	// Never later than the response (RFC 9110 8.8.2.1); a client's cooldown
	// then holds a future-dated version, as the proxy's does.
	w.Header().Set(headerLastModified, minTime(published, time.Now()).UTC().Format(http.TimeFormat))
}

// lookupTime returns key's lookup, starting one in the background unless one
// runs or ended under pomTimeRetry ago; nil when timeLookups is full or
// maxRunningLookups run.
func (h *MavenHandler) lookupTime(source mavenSource, artifactDir, version, key string, cached bool) *timeLookup {
	h.timeMu.Lock()
	defer h.timeMu.Unlock()
	now := time.Now()
	if l := h.timeLookups[key]; l != nil && (l.retry.IsZero() || now.Before(l.retry)) {
		return l
	}
	if cached && h.timeRunning >= maxRunningLookups {
		return nil
	}
	if len(h.timeLookups) >= maxTimeLookups {
		// Drop ended lookups that may run again.
		maps.DeleteFunc(h.timeLookups, func(_ string, l *timeLookup) bool {
			return !l.retry.IsZero() && !now.Before(l.retry)
		})
		if len(h.timeLookups) >= maxTimeLookups {
			return nil
		}
	}
	if h.timeLookups == nil {
		h.timeLookups = make(map[string]*timeLookup)
	}
	l := &timeLookup{done: make(chan struct{})}
	h.timeLookups[key] = l
	// A file fetched just now gave no time: record an ended lookup.
	if !cached {
		l.retry = now.Add(pomTimeRetry)
		close(l.done)
		return l
	}
	h.timeRunning++
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), pomTimeLookup)
		defer cancel()
		published, err := h.publishTime(ctx, source, artifactDir, version)
		if err != nil {
			h.proxy.Logger.Debug("could not read maven publish time", "version", key, "error", err)
		}
		h.timeMu.Lock()
		l.published, l.retry = published, time.Now().Add(pomTimeRetry)
		h.timeRunning--
		h.timeMu.Unlock()
		close(l.done)
	}()
	return l
}

// waitTime returns l's time, waiting at most pomTimeWait. After a wait
// times out, requests don't wait for pomTimeRetry.
func (h *MavenHandler) waitTime(ctx context.Context, l *timeLookup) time.Time {
	if l == nil {
		return time.Time{}
	}
	select {
	case <-l.done:
		return l.published
	default:
	}
	h.timeMu.Lock()
	skip := time.Now().Before(h.noWaitUntil)
	h.timeMu.Unlock()
	if skip {
		return time.Time{}
	}
	select {
	case <-l.done:
		return l.published
	case <-time.After(pomTimeWait):
		h.timeMu.Lock()
		h.noWaitUntil = time.Now().Add(pomTimeRetry)
		h.timeMu.Unlock()
	case <-ctx.Done():
	}
	return time.Time{}
}

// pomLastModified sends a HEAD request for a .pom and returns its
// Last-Modified. found is false when upstream doesn't have the file. Only a
// 2xx response's header is used: an error page's date says nothing about the
// version.
func (h *MavenHandler) pomLastModified(ctx context.Context, pomURL string) (published time.Time, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, pomURL, nil)
	if err != nil {
		return time.Time{}, false, err
	}
	// Name the proxy as its artifact downloads do; Maven Central asks
	// tools not to send an HTTP library's default.
	req.Header.Set("User-Agent", mavenTimeUserAgent)
	resp, err := h.proxy.HTTPClient.Do(req)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("reading pom time: %w", err)
	}
	_ = resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return time.Time{}, false, nil
	case resp.StatusCode == http.StatusTooManyRequests && h.proxy.RateLimits != nil:
		// The gate has just noted the upstream's Retry-After; pass it on.
		if err := h.proxy.RateLimits.Held(pomURL); err != nil {
			return time.Time{}, false, err
		}
		return time.Time{}, false, fmt.Errorf("reading pom time: upstream returned %d", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return time.Time{}, false, fmt.Errorf("reading pom time: upstream returned %d", resp.StatusCode)
	}
	published, err = parseLastModified(resp.Header.Get(headerLastModified))
	if err != nil {
		return time.Time{}, true, nil
	}
	return published, true, nil
}

// checkCooldown answers a request for a file of a version in cooldown, or
// whose time couldn't be read, and reports whether it did. The answer is
// 403, as for a version on the denylist.
func (h *MavenHandler) checkCooldown(w http.ResponseWriter, r *http.Request, source mavenSource, urlPath, version string) bool {
	if !h.cooldownEnabled() || strings.HasSuffix(version, mavenSnapshot) {
		return false
	}
	artifactDir := path.Dir(path.Dir(urlPath))
	group, artifact, ok := mavenCoordinates(artifactDir)
	if !ok || !h.cooldownApplies(group, artifact) ||
		h.proxy.cooldownExempt("maven", group+":"+artifact, version) {
		return false
	}
	published, err := h.publishTime(r.Context(), source, artifactDir, version)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return true
		}
		h.proxy.Logger.Warn("cooldown: could not read maven version time",
			"group", group, "artifact", artifact, "version", version, "error", err)
		http.Error(w, "failed to check cooldown", http.StatusBadGateway)
		return true
	}
	if !h.proxy.cooldown().IsAllowed("maven", mavenPackagePURL(group, artifact), published) {
		h.proxy.Logger.Info("cooldown: withholding maven version",
			"group", group, "artifact", artifact, "version", version)
		http.Error(w, errMavenCooldown+": "+canonicalVersionPURL("maven", group+":"+artifact, version), http.StatusForbidden)
		return true
	}
	return false
}

// serveCooldownMetadata serves maven-metadata.xml without versions in
// cooldown, and its checksum files computed from what is served. It reports
// false for other files beside the metadata, such as a signature, when the
// metadata is served unchanged, so they are proxied as usual.
func (h *MavenHandler) serveCooldownMetadata(w http.ResponseWriter, r *http.Request, source mavenSource, urlPath string) bool {
	filename := path.Base(urlPath)
	suffix, ok := strings.CutPrefix(filename, mavenMetadataFile)
	if !ok {
		return false
	}
	metadataPath := path.Join(path.Dir(urlPath), mavenMetadataFile)
	res, cacheKey := h.fetchMetadata(r.Context(), source, metadataPath)
	if res.err != nil {
		h.writeMetadataError(w, res.err)
		return true
	}
	body, contentType := res.body, res.contentType

	m, err := h.proxy.cachedRewrite(r.Context(), "maven", h.proxyURL, cacheKey, body, "", func(in []byte) ([]byte, []string, error) {
		// The rewrite is shared by requests waiting on it and cached, so it
		// finishes even if the request that started it goes away.
		out, err := h.filterMetadata(context.WithoutCancel(r.Context()), source, path.Dir(urlPath), in)
		return out, nil, err
	})
	if err != nil {
		if r.Context().Err() != nil {
			return true
		}
		if writeUpstreamHeld(w, err) {
			return true
		}
		h.proxy.Logger.Warn("cooldown: could not filter maven metadata", "path", metadataPath, "error", err)
		http.Error(w, "failed to check cooldown", http.StatusBadGateway)
		return true
	}

	switch {
	case suffix == "":
		// The metadata cache records JSON when an upstream sent no type,
		// and maven-metadata.xml is always XML.
		if contentType == "" || contentType == contentTypeJSON {
			contentType = "text/xml"
		}
		markStale(w, res.stale)
		serveRewrittenMetadataAs(w, r, m, contentType)
	case mavenChecksums[suffix] != nil:
		sum := mavenChecksums[suffix]()
		_, _ = sum.Write(m.content())
		w.Header().Set(headerContentType, "text/plain")
		_, _ = io.WriteString(w, hex.EncodeToString(sum.Sum(nil)))
	case bytes.Equal(m.content(), body):
		return false
	default:
		// A signature of the upstream metadata doesn't match what is served.
		http.Error(w, "not found", http.StatusNotFound)
	}
	return true
}

// filterMetadata removes versions in cooldown from an artifact's
// maven-metadata.xml and points <latest> and <release> at the newest
// versions left; see maven.Filter. Times come from the versions table or
// the .pom's Last-Modified (publishTime), looked up only as far as
// maven.Filter asks.
func (h *MavenHandler) filterMetadata(ctx context.Context, source mavenSource, artifactDir string, body []byte) ([]byte, error) {
	group, artifact, _ := mavenCoordinates(artifactDir)
	return maven.Filter(artifactDir, body, maven.Options{
		Cooldown:    h.proxy.cooldown(),
		EvaluatedAt: time.Now(),
		Exempt:      h.proxy.packageExemption("maven", group+":"+artifact),
		PublishTime: func(version string) (time.Time, error) {
			return h.publishTime(ctx, source, artifactDir, version)
		},
		OnWithheld: func(version string, published time.Time) {
			h.proxy.Logger.Info("cooldown: filtering maven version", "group", group, "artifact", artifact, "version", version)
			// A named repository's times are its own, under PURLs that name
			// it, and the package page shows the default repository's.
			if source.name == "" {
				h.proxy.recordWithheld("maven", group+":"+artifact, version, published)
			}
		},
	})
}

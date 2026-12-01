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
// read every version's time, except under unknown_publish_time: hold, where
// a version without a time can be anywhere in the list.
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
// from the Last-Modified of its .pom, which is then stored. A version whose
// .pom has no Last-Modified gets the zero time, which cooldown lets through
// unless unknown_publish_time holds it, as in the other ecosystems. listed
// is false for a version without a .pom, or whose coordinates can't name
// one, which has no time either. A failed request is an error, so a
// rate-limited upstream can't let a version through. While versions without
// a time are held, one found without a time is remembered for a while
// rather than asked about again (untimedVersions).
func (h *MavenHandler) publishTime(ctx context.Context, source mavenSource, artifactDir, version string) (published time.Time, listed bool, err error) {
	group, artifact, ok := mavenCoordinates(artifactDir)
	if !ok || !usableMavenVersion(version) {
		return time.Time{}, false, nil
	}
	versionPURL, packagePURL, store := h.mavenTimeKey(source, group, artifact, version)
	if store {
		if ver, err := h.proxy.DB.GetVersionByPURL(versionPURL); err == nil && ver != nil && ver.PublishedAt.Valid {
			return ver.PublishedAt.Time, true, nil
		}
	}

	pomPath := artifactDir + "/" + version + "/" + artifact + "-" + version + ".pom"
	pomURL := source.upstreamURL + "/" + pomPath
	// Only while versions without a time are held; see untimedVersions.
	// Keyed by repository too: only the default one has a fallback, so a
	// named repository on the same upstream can find otherwise.
	remember := !h.proxy.cooldown().IsAllowed("maven", mavenPackagePURL(group, artifact), time.Time{})
	if remember {
		if found, ok := h.untimed.get(source.cachePrefix+pomURL, time.Now()); ok {
			return time.Time{}, found, nil
		}
	}
	published, found, err := h.pomLastModified(ctx, pomURL)
	if err == nil && !found && source.fallbackURL != "" {
		published, found, err = h.pomLastModified(ctx, source.fallbackURL+"/"+pomPath)
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if remember && published.IsZero() {
		h.untimed.put(source.cachePrefix+pomURL, found, time.Now())
	}
	if store && !published.IsZero() {
		if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, packagePURL, published); err != nil {
			h.proxy.Logger.Warn("cooldown: could not store maven publish time",
				"group", group, "artifact", artifact, "version", version, "error", err)
		}
	}
	return published, found, nil
}

// cooldownFromDownload returns a context that stores the publish time of a
// version from the download of its .pom or Gradle .module, and whether the
// cooldown check is to run after the download. It does so only for those
// files of a version whose time is not stored yet; for anything else the
// check runs before. Both files are deployed with the version, and
// whichever a client fetches first gives its time.
func (h *MavenHandler) cooldownFromDownload(ctx context.Context, source mavenSource, urlPath, version string) (context.Context, bool) {
	if !h.cooldownEnabled() || strings.HasSuffix(version, mavenSnapshot) {
		return ctx, false
	}
	artifactDir := path.Dir(path.Dir(urlPath))
	group, artifact, ok := mavenCoordinates(artifactDir)
	if base := artifact + "-" + version; !ok || !usableMavenVersion(version) ||
		(path.Base(urlPath) != base+".pom" && path.Base(urlPath) != base+".module") {
		return ctx, false
	}
	versionPURL, packagePURL, store := h.mavenTimeKey(source, group, artifact, version)
	if !store {
		return ctx, false
	}
	if ver, err := h.proxy.DB.GetVersionByPURL(versionPURL); err == nil && ver != nil && ver.PublishedAt.Valid {
		return ctx, false
	}
	return WithUpstreamLastModified(ctx, func(published time.Time) {
		if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, packagePURL, published); err != nil {
			h.proxy.Logger.Warn("cooldown: could not store maven publish time",
				"group", group, "artifact", artifact, "version", version, "error", err)
		}
	}), true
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
//
// A version without a .pom has no time, but isn't refused here: a version
// the upstream doesn't have gets its 404, so a build moves on to its next
// repository. heldIfFound reports that unknown_publish_time holds such a
// version, so the file is to be refused once the upstream is found to have
// it (refuseHeld).
func (h *MavenHandler) checkCooldown(w http.ResponseWriter, r *http.Request, source mavenSource, urlPath, version string) (handled, heldIfFound bool) {
	if !h.cooldownEnabled() || strings.HasSuffix(version, mavenSnapshot) {
		return false, false
	}
	artifactDir := path.Dir(path.Dir(urlPath))
	group, artifact, ok := mavenCoordinates(artifactDir)
	if !ok || h.proxy.Cooldown.For("maven", mavenPackagePURL(group, artifact)) == 0 {
		return false, false
	}
	published, listed, err := h.publishTime(r.Context(), source, artifactDir, version)
	if err != nil {
		if writeUpstreamHeld(w, err) {
			return true, false
		}
		h.proxy.Logger.Warn("cooldown: could not read maven version time",
			"group", group, "artifact", artifact, "version", version, "error", err)
		http.Error(w, "failed to check cooldown", http.StatusBadGateway)
		return true, false
	}
	allowed := h.proxy.cooldown().IsAllowed("maven", mavenPackagePURL(group, artifact), published)
	if !listed {
		return false, !allowed
	}
	if !allowed {
		h.refuseHeld(w, group, artifact, version)
		return true, false
	}
	return false, false
}

// refuseHeld answers a request for a file of a version cooldown holds back.
func (h *MavenHandler) refuseHeld(w http.ResponseWriter, group, artifact, version string) {
	h.proxy.Logger.Info("cooldown: withholding maven version",
		"group", group, "artifact", artifact, "version", version)
	http.Error(w, errMavenCooldown+": "+canonicalVersionPURL("maven", group+":"+artifact, version), http.StatusForbidden)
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
		PublishTime: func(version string) (time.Time, error) {
			published, _, err := h.publishTime(ctx, source, artifactDir, version)
			return published, err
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

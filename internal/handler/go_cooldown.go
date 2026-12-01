package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/git-pkgs/proxy/internal/metadata/golang"
	gomodule "golang.org/x/mod/module"
)

// Go cooldown measures a version by the Time in its .info, which the module
// proxy takes from the commit the version points at. That is when the code
// was committed, not when the version was tagged or first fetched.
//
// Versions in cooldown are left out of @v/list and @latest, and their .info,
// .mod and .zip are answered with 403. The go command falls back to the next
// GOPROXY entry on 404 and 410, so with GOPROXY=proxy,direct a 404 would let
// it fetch the version directly.

const errGoCooldown = "version is in cooldown"

func (h *GoHandler) cooldownEnabled() bool {
	return h.proxy.Cooldown != nil && h.proxy.Cooldown.Enabled()
}

func (h *GoHandler) allowedAt(module string, published time.Time) bool {
	return h.proxy.cooldown().IsAllowed("golang", canonicalPackagePURL("golang", module), published)
}

// writeGoMetadataError answers a failed upstream metadata fetch.
func (h *GoHandler) writeGoMetadataError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrUpstreamNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if h.proxy.writeUpstreamRefusal(w, err) {
		return
	}
	h.proxy.Logger.Error("go metadata fetch failed", "error", err)
	http.Error(w, "failed to fetch from upstream", http.StatusBadGateway)
}

// fetchGoMetadata reads a module's @v/list, @latest, or a version's .info.
// The .info of a canonical version comes from the cache whatever its age,
// like proxyVersionFile serves it.
func (h *GoHandler) fetchGoMetadata(ctx context.Context, escapedModule, module, rest string) ([]byte, error) {
	cacheKey, upstreamURL := module+"/"+rest, h.upstreamURL+"/"+escapedModule+"/"+rest
	if v, ok := strings.CutPrefix(rest, "@v/"); ok && strings.HasSuffix(v, ".info") && goVersionImmutable(strings.TrimSuffix(v, ".info")) {
		res := h.proxy.fetchImmutableMetadata(ctx, "golang", cacheKey, upstreamURL, "*/*")
		return res.body, res.err
	}
	body, _, err := h.proxy.FetchOrCacheMetadata(ctx, "golang", cacheKey, upstreamURL, "*/*")
	return body, err
}

// Keep escaped module paths in publish-time keys for cache compatibility.
// Only canonical versions are stored; branch queries can resolve differently.
func (h *GoHandler) goTimeKey(module, version string) (versionPURL, packagePURL string, ok bool) {
	if h.proxy.DB == nil || gomodule.CanonicalVersion(version) != version {
		return "", "", false
	}
	escaped, err := gomodule.EscapePath(module)
	if err != nil {
		return "", "", false
	}
	return canonicalVersionPURL("golang", escaped, version), canonicalPackagePURL("golang", escaped), true
}

// publishTime returns a version's time from the versions table, or from its
// .info, which is then stored. A version whose .info has no time gets the
// zero time, which cooldown lets through unless unknown_publish_time holds
// it, as in the other ecosystems. listed is false for a version upstream
// doesn't know, which has no time either. A failed fetch is an error, so a
// flaky or rate-limited upstream can't let a version through.
func (h *GoHandler) publishTime(ctx context.Context, escapedModule, module, version string) (published time.Time, listed bool, err error) {
	if versionPURL, _, ok := h.goTimeKey(module, version); ok {
		if ver, err := h.proxy.DB.GetVersionByPURL(versionPURL); err == nil && ver != nil && ver.PublishedAt.Valid {
			return ver.PublishedAt.Time, true, nil
		}
	}

	escapedVersion, err := gomodule.EscapeVersion(version)
	if err != nil {
		return time.Time{}, false, nil
	}
	body, err := h.fetchGoMetadata(ctx, escapedModule, module, "@v/"+escapedVersion+".info")
	if errors.Is(err, ErrUpstreamNotFound) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	info, err := golang.ParseInfo(body)
	if err != nil {
		return time.Time{}, false, err
	}
	if !info.Time.IsZero() {
		h.storePublishTime(module, version, info.Time)
	}
	return info.Time, true, nil
}

func (h *GoHandler) storePublishTime(module, version string, published time.Time) {
	versionPURL, packagePURL, ok := h.goTimeKey(module, version)
	if !ok {
		return
	}
	if err := h.proxy.DB.SetVersionPublishedAt(versionPURL, packagePURL, published); err != nil {
		h.proxy.Logger.Warn("cooldown: could not store go publish time",
			"module", module, "version", version, "error", err)
	}
}

// checkCooldown answers a request for an exact version in cooldown, or whose
// time couldn't be read, and reports whether it did.
//
// A version whose .info upstream doesn't have has no time, but isn't refused
// here: a version upstream doesn't know gets its 404, after which the go
// command tries the next GOPROXY entry. heldIfFound reports that
// unknown_publish_time holds such a version, so the file is to be refused
// once upstream is found to have it: the go command fetches the .mod and
// .zip of a version go.sum pins without reading its .info.
func (h *GoHandler) checkCooldown(w http.ResponseWriter, r *http.Request, escapedModule, module, version string) (handled, heldIfFound bool) {
	if !h.cooldownEnabled() {
		return false, false
	}
	published, listed, err := h.publishTime(r.Context(), escapedModule, module, version)
	if err != nil {
		h.proxy.Logger.Warn("cooldown: could not read go version time",
			"module", module, "version", version, "error", err)
		http.Error(w, "failed to check cooldown", http.StatusBadGateway)
		return true, false
	}
	allowed := h.allowedAt(module, published)
	if !listed {
		return false, !allowed
	}
	if !allowed {
		h.refuseCooldown(w, module, version)
		return true, false
	}
	return false, false
}

// refuseModIfFound answers a request for the .mod of a version
// unknown_publish_time holds and whose .info upstream doesn't have: with
// 403 when upstream has the .mod, and otherwise with upstream's answer.
func (h *GoHandler) refuseModIfFound(w http.ResponseWriter, r *http.Request, escapedModule, module, version, rest string) {
	if _, err := h.fetchGoMetadata(r.Context(), escapedModule, module, "@v/"+rest); err != nil {
		h.writeGoMetadataError(w, err)
		return
	}
	h.refuseCooldown(w, module, version)
}

func (h *GoHandler) refuseCooldown(w http.ResponseWriter, module, version string) {
	h.proxy.Logger.Info("cooldown: withholding go module version", "module", module, "version", version)
	http.Error(w, errGoCooldown+": "+canonicalVersionPURL("golang", module, version), http.StatusForbidden)
}

// allowedVersions returns the listed versions of module that are out of
// cooldown, in their upstream order; see golang.FilterList.
func (h *GoHandler) allowedVersions(ctx context.Context, escapedModule, module string) ([]string, error) {
	body, err := h.fetchGoMetadata(ctx, escapedModule, module, "@v/list")
	if err != nil {
		return nil, err
	}
	return golang.FilterList(ctx, canonicalPackagePURL("golang", module), body, golang.CooldownOptions{
		Cooldown:    h.proxy.cooldown(),
		EvaluatedAt: time.Now(),
		PublishTime: func(ctx context.Context, version string) (time.Time, error) {
			published, _, err := h.publishTime(ctx, escapedModule, module, version)
			return published, err
		},
		OnWithheld: func(version string, published time.Time) {
			h.proxy.Logger.Info("cooldown: filtering go module version", "module", module, "version", version)
			h.recordWithheld(module, version, published)
		},
	})
}

// recordWithheld records a version the list filter held back. Publish times
// are stored under the escaped module path and downloads under the module
// path, so a module whose path has capitals, and the two differ, is skipped
// rather than given a second row for the same release.
func (h *GoHandler) recordWithheld(module, version string, published time.Time) {
	if escaped, err := gomodule.EscapePath(module); err != nil || escaped != module {
		return
	}
	h.proxy.recordWithheld("golang", module, version, published)
}

// serveCooldownList serves @v/list without versions in cooldown.
func (h *GoHandler) serveCooldownList(w http.ResponseWriter, r *http.Request, escapedModule, module string) {
	allowed, err := h.allowedVersions(r.Context(), escapedModule, module)
	if err != nil {
		h.writeGoMetadataError(w, err)
		return
	}
	w.Header().Set(headerContentType, "text/plain; charset=utf-8")
	_, _ = w.Write(golang.FormatList(allowed))
}

// serveCooldownInfo serves a .info, refusing it when the version it names is
// in cooldown. rest is the request after /@v/: an escaped version or a query
// such as a branch name, followed by .info.
func (h *GoHandler) serveCooldownInfo(w http.ResponseWriter, r *http.Request, escapedModule, module, rest string) {
	body, err := h.fetchGoMetadata(r.Context(), escapedModule, module, "@v/"+rest)
	if err != nil {
		h.writeGoMetadataError(w, err)
		return
	}
	if info, err := golang.ParseInfo(body); err == nil && info.Version != "" {
		if !h.allowedAt(module, info.Time) {
			h.recordWithheld(module, info.Version, info.Time)
			h.refuseCooldown(w, module, info.Version)
			return
		}
		if !info.Time.IsZero() {
			h.storePublishTime(module, info.Version, info.Time)
		}
	}
	w.Header().Set(headerContentType, contentTypeJSON)
	_, _ = w.Write(body)
}

// serveCooldownLatest serves @latest. When upstream's answer is in cooldown,
// it serves the newest listed version out of cooldown instead: the highest
// release, or else the highest pre-release, which is how the go command
// picks from a list.
func (h *GoHandler) serveCooldownLatest(w http.ResponseWriter, r *http.Request, escapedModule, module string) {
	body, err := h.fetchGoMetadata(r.Context(), escapedModule, module, "@latest")
	if err != nil {
		h.writeGoMetadataError(w, err)
		return
	}
	info, err := golang.ParseInfo(body)
	if err != nil || h.allowedAt(module, info.Time) {
		w.Header().Set(headerContentType, contentTypeJSON)
		_, _ = w.Write(body)
		return
	}

	allowed, err := h.allowedVersions(r.Context(), escapedModule, module)
	if err != nil {
		h.writeGoMetadataError(w, err)
		return
	}
	best := golang.Newest(allowed)
	if best == "" {
		h.refuseCooldown(w, module, info.Version)
		return
	}
	escapedVersion, err := gomodule.EscapeVersion(best)
	if err != nil {
		h.refuseCooldown(w, module, info.Version)
		return
	}
	h.serveCooldownInfo(w, r, escapedModule, module, escapedVersion+".info")
}

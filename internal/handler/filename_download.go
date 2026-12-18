package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/git-pkgs/registries/fetch"
)

type filenameDownload struct {
	ecosystem   string
	upstreamURL string
	suffix      string
	parseErr    string
	fetchErr    string
	parse       func(string) (name, version string)
	// publishTime reads a version's publish time from upstream metadata for
	// the download-time cooldown check.
	publishTime func(r *http.Request, name, version string) (time.Time, bool, bool, error)
}

func (p *Proxy) handleFilenameDownload(w http.ResponseWriter, r *http.Request, d filenameDownload) {
	filename := r.PathValue("filename")
	if filename == "" || !strings.HasSuffix(filename, d.suffix) {
		http.Error(w, "invalid filename", http.StatusBadRequest)
		return
	}

	name, version := d.parse(filename)
	if name == "" || version == "" {
		http.Error(w, d.parseErr, http.StatusBadRequest)
		return
	}

	p.Logger.Debug(d.ecosystem+" download request",
		"name", name, "version", version, "filename", filename)

	if p.withholdInCooldown(w, r, downloadVersion{
		ecosystem: d.ecosystem, policyName: name, storedName: name, version: version, cacheName: name, filename: filename,
		lookup: func() (time.Time, bool, bool, error) { return d.publishTime(r, name, version) },
	}) {
		return
	}

	downloadURL := d.upstreamURL + r.URL.Path
	req := ArtifactRequest{
		Ecosystem: d.ecosystem, Name: name, Version: version, Filename: filename, DownloadURL: downloadURL,
	}
	if p.probeArtifactHead(w, r, req, d.fetchErr) {
		return
	}
	result, err := p.StreamAcquire(r.Context(), req)
	if err != nil {
		p.serveArtifactError(w, err, d.fetchErr)
		return
	}

	ServeArtifactRequest(w, r, result)
}

func (p *Proxy) probeArtifactHead(w http.ResponseWriter, r *http.Request, req ArtifactRequest, fetchErr string) bool {
	if r.Method != http.MethodHead || !p.ProbeArtifactHeaders || p.DirectServe || (p.Scanners != nil && p.Scanners.Enabled()) {
		return false
	}
	return p.probeFilename(w, r, req, fetchErr)
}

func (p *Proxy) probeFilename(w http.ResponseWriter, r *http.Request, req ArtifactRequest, fetchErr string) bool {
	ctx := r.Context()
	prepared, err := p.prepare(ctx, req)
	if err != nil {
		p.serveArtifactError(w, err, fetchErr)
		return true
	}
	cached, err := p.checkCache(ctx, prepared.pkgPURL, prepared.versionPURL, req.Filename)
	if err != nil {
		p.serveArtifactError(w, err, fetchErr)
		return true
	}
	if cached != nil {
		ServeArtifactRequest(w, r, cached)
		return true
	}
	if err := p.upstreamHeld(req.DownloadURL); err != nil {
		p.serveArtifactError(w, err, fetchErr)
		return true
	}
	size, mediaType, err := p.Fetcher.Head(ctx, req.DownloadURL)
	// A registry can refuse HEAD and still serve the GET.
	var status *fetch.StatusError
	if errors.As(err, &status) || errors.Is(err, fetch.ErrUpstreamDown) {
		return false
	}
	if errors.Is(err, fetch.ErrNotFound) {
		err = ErrUpstreamNotFound
	}
	if err != nil {
		p.serveArtifactError(w, err, fetchErr)
		return true
	}
	if size >= 0 {
		w.Header().Set(headerContentLength, strconv.FormatInt(size, 10))
	}
	if mediaType != "" {
		w.Header().Set(headerContentType, mediaType)
	}
	w.WriteHeader(http.StatusOK)
	return true
}

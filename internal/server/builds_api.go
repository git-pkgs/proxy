package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/go-chi/chi/v5"
)

// Proof of concept: have an external builder build one hosted generic file.
//
// POST /api/builds asks for a file. The proxy passes the request to a
// configured builder together with an upload URL that is signed for that
// one build, and stores what the builder PUTs there as a hosted file, the
// way a push through /api/hosted is stored. The proxy builds nothing.

const (
	buildEcosystem      = "generic"
	buildNotifyTimeout  = 30 * time.Second
	buildRequestMaxBody = 1 << 20
	buildJobsKept       = 200
	buildIDBytes        = 12

	buildStatusRequested = "requested" // the builder has not accepted it yet
	buildStatusBuilding  = "building"  // accepted, waiting for the upload
	buildStatusDone      = "done"
	buildStatusFailed    = "failed"

	buildActionUpload = "upload"
	buildActionFail   = "fail"
)

// BuildRequest is the body of POST /api/builds.
type BuildRequest struct {
	Builder  string            `json:"builder"`
	Name     string            `json:"name"`
	Version  string            `json:"version"`
	Filename string            `json:"filename"`
	Params   map[string]string `json:"params,omitempty"`
}

// BuildJob is one requested build, as /api/builds reports it.
type BuildJob struct {
	ID string `json:"id"`
	BuildRequest
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	Size        int64     `json:"size,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
	FinishedAt  time.Time `json:"finished_at,omitzero"`
}

// BuilderNotification is what the proxy POSTs to a builder.
type BuilderNotification struct {
	ID        string            `json:"id"`
	Ecosystem string            `json:"ecosystem"`
	Name      string            `json:"name"`
	Version   string            `json:"version"`
	Filename  string            `json:"filename"`
	Params    map[string]string `json:"params,omitempty"`
	// UploadURL takes one PUT with the built file until ExpiresAt.
	UploadURL string `json:"upload_url"`
	// FailureURL takes a POST of {"error": "..."} when the build failed.
	FailureURL string    `json:"failure_url"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// BuildsAPIHandler serves /api/builds and the routes a builder answers on.
type BuildsAPIHandler struct {
	proxy          *handler.Proxy
	hosted         *HostedAPIHandler
	builders       map[string]config.BuilderConfig
	signingKey     []byte
	uploadBaseURL  string
	timeout        time.Duration
	maxUploadBytes int64
	client         *http.Client
	logger         *slog.Logger
	ctx            context.Context

	mu    sync.Mutex
	jobs  map[string]*BuildJob
	order []string
}

// NewBuildsAPIHandler creates the /api/builds handler. ctx ends the waits of
// builds that are still open when the server stops.
func NewBuildsAPIHandler(ctx context.Context, proxy *handler.Proxy, hosted *HostedAPIHandler, cfg *config.BuildingConfig, baseURL string, maxUploadBytes int64, logger *slog.Logger) *BuildsAPIHandler {
	builders := make(map[string]config.BuilderConfig, len(cfg.Builders))
	for _, b := range cfg.Builders {
		builders[b.Name] = b
	}
	uploadBase := cfg.UploadBaseURL
	if uploadBase == "" {
		uploadBase = baseURL
	}
	return &BuildsAPIHandler{
		proxy:          proxy,
		hosted:         hosted,
		builders:       builders,
		signingKey:     []byte(cfg.SigningKeyExpanded()),
		uploadBaseURL:  strings.TrimSuffix(uploadBase, "/"),
		timeout:        cfg.TimeoutDuration(),
		maxUploadBytes: maxUploadBytes,
		client:         &http.Client{Timeout: buildNotifyTimeout},
		logger:         logger,
		ctx:            ctx,
		jobs:           make(map[string]*BuildJob),
	}
}

// registerBuildRoutes mounts /api/builds. Asking for a build takes the
// hosted token. Reading a job is open, like listing hosted files. The two
// internal routes take the signature the proxy handed the builder.
func registerBuildRoutes(r chi.Router, h *BuildsAPIHandler, token string) {
	r.With(requireBearerToken(token)).Post("/api/builds", h.HandleCreate)
	r.Get("/api/builds/{id}", h.HandleGet)
	r.Put("/_internal/build-upload", h.HandleUpload)
	r.Post("/_internal/build-failed", h.HandleFailed)
}

// mountHostedAPI mounts /api/hosted when hosted.enabled is set, and with it
// /api/builds when building.enabled is set too: a built file is a hosted
// file, and asking for one takes the hosted token.
func (s *Server) mountHostedAPI(ctx context.Context, r chi.Router, proxy *handler.Proxy) {
	if !s.cfg.Hosted.Enabled {
		return
	}
	hosted := NewHostedAPIHandler(proxy, s.cfg.Hosted.MaxUploadBytes(), s.logger)
	registerHostedRoutes(r, hosted, s.cfg.Hosted.TokenExpanded())
	if !s.cfg.Building.Enabled {
		return
	}
	s.builds = NewBuildsAPIHandler(ctx, proxy, hosted, &s.cfg.Building, s.cfg.BaseURL, s.cfg.Hosted.MaxUploadBytes(), s.logger)
	registerBuildRoutes(r, s.builds, s.cfg.Hosted.TokenExpanded())
}

// HandleCreate handles POST /api/builds.
func (h *BuildsAPIHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	var req BuildRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, buildRequestMaxBody)).Decode(&req); err != nil {
		badRequest(w, "body must be a JSON build request")
		return
	}
	builder, ok := h.builders[req.Builder]
	if !ok {
		badRequest(w, fmt.Sprintf("unknown builder %q", req.Builder))
		return
	}
	target, err := handler.HostedTargetFor(buildEcosystem, req.Name, req.Version, req.Filename)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	if err := h.proxy.CheckPush(buildEcosystem, target); err != nil {
		h.hosted.pushError(w, err)
		return
	}

	job, created := h.open(req)
	w.Header().Set("Content-Type", "application/json")
	if !created {
		// The same file is already being built: report that build.
		writeJSON(w, job)
		return
	}
	go h.run(job.ID, builder)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, job)
}

// HandleGet handles GET /api/builds/{id}.
func (h *BuildsAPIHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	job, ok := h.snapshot(chi.URLParam(r, "id"))
	if !ok {
		notFound(w, "no such build")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, job)
}

// HandleUpload handles the builder's PUT of the built file.
func (h *BuildsAPIHandler) HandleUpload(w http.ResponseWriter, r *http.Request) {
	job, ok := h.signedJob(w, r, buildActionUpload)
	if !ok {
		return
	}
	wantSHA256 := r.URL.Query().Get("sha256")
	if wantSHA256 != "" && !validSHA256(wantSHA256) {
		badRequest(w, "sha256 must be 64 hex characters")
		return
	}
	target, err := handler.HostedTargetFor(buildEcosystem, job.Name, job.Version, job.Filename)
	if err != nil {
		badRequest(w, err.Error())
		return
	}
	body := bufio.NewReader(http.MaxBytesReader(w, r.Body, h.maxUploadBytes))
	if _, err := body.Peek(1); errors.Is(err, io.EOF) {
		badRequest(w, "request body is empty")
		return
	}
	pushed, err := h.proxy.PushLocalArtifact(r.Context(), buildEcosystem, target, body, r.Header.Get("Content-Type"), wantSHA256)
	if err != nil {
		// A refused upload ends the build: the builder got its one try.
		h.finish(job.ID, func(j *BuildJob) { j.Status, j.Error = buildStatusFailed, "upload refused: "+err.Error() })
		h.hosted.pushError(w, err)
		return
	}
	h.finish(job.ID, func(j *BuildJob) {
		j.Status, j.SHA256, j.Size = buildStatusDone, pushed.SHA256, pushed.Size
	})
	h.logger.Info("stored built file", "build", job.ID, "builder", job.Builder,
		"name", target.Name, "version", target.Version, "filename", target.Filename, "sha256", pushed.SHA256)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, HostedPushResponse{Ecosystem: buildEcosystem, Name: target.Name, HostedArtifact: pushed})
}

// HandleFailed handles the builder's report that the build failed.
func (h *BuildsAPIHandler) HandleFailed(w http.ResponseWriter, r *http.Request) {
	job, ok := h.signedJob(w, r, buildActionFail)
	if !ok {
		return
	}
	var report struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, buildRequestMaxBody)).Decode(&report)
	if report.Error == "" {
		report.Error = "the builder reported a failure without a reason"
	}
	h.finish(job.ID, func(j *BuildJob) { j.Status, j.Error = buildStatusFailed, report.Error })
	w.WriteHeader(http.StatusNoContent)
}

// signedJob returns the open build a signed builder request names, or
// answers the request itself.
func (h *BuildsAPIHandler) signedJob(w http.ResponseWriter, r *http.Request, action string) (BuildJob, bool) {
	q := r.URL.Query()
	id := q.Get("id")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || time.Now().Unix() > exp ||
		!hmac.Equal([]byte(q.Get("sig")), []byte(h.sign(action, id, exp))) {
		writeError(w, http.StatusForbidden, ErrCodeBadRequest, "invalid or expired signature")
		return BuildJob{}, false
	}
	job, ok := h.snapshot(id)
	if !ok {
		notFound(w, "no such build")
		return BuildJob{}, false
	}
	if job.Status != buildStatusRequested && job.Status != buildStatusBuilding {
		writeError(w, http.StatusConflict, ErrCodeConflict, "the build is already "+job.Status)
		return BuildJob{}, false
	}
	return job, true
}

func (h *BuildsAPIHandler) sign(action, id string, exp int64) string {
	mac := hmac.New(sha256.New, h.signingKey)
	_, _ = fmt.Fprintf(mac, "%s|%s|%d", action, id, exp)
	return hex.EncodeToString(mac.Sum(nil))
}

func (h *BuildsAPIHandler) signedURL(route, action, id string, exp int64) string {
	return fmt.Sprintf("%s%s?id=%s&exp=%d&sig=%s", h.uploadBaseURL, route, url.QueryEscape(id), exp, h.sign(action, id, exp))
}

// run hands the build to the builder and fails it when nothing was uploaded
// in time.
func (h *BuildsAPIHandler) run(id string, builder config.BuilderConfig) {
	job, _ := h.snapshot(id)
	expires := time.Now().Add(h.timeout)
	note := BuilderNotification{
		ID: id, Ecosystem: buildEcosystem,
		Name: job.Name, Version: job.Version, Filename: job.Filename, Params: job.Params,
		UploadURL:  h.signedURL("/_internal/build-upload", buildActionUpload, id, expires.Unix()),
		FailureURL: h.signedURL("/_internal/build-failed", buildActionFail, id, expires.Unix()),
		ExpiresAt:  expires.UTC(),
	}
	if err := h.notify(builder, note); err != nil {
		h.logger.Warn("builder did not take the build", "build", id, "builder", builder.Name, "error", err)
		h.finish(id, func(j *BuildJob) {
			j.Status, j.Error = buildStatusFailed, "builder did not take the build: "+err.Error()
		})
		return
	}
	h.update(id, func(j *BuildJob) {
		if j.Status == buildStatusRequested {
			j.Status = buildStatusBuilding
		}
	})

	timer := time.NewTimer(time.Until(expires))
	defer timer.Stop()
	select {
	case <-timer.C:
		h.finish(id, func(j *BuildJob) { j.Status, j.Error = buildStatusFailed, "no upload within "+h.timeout.String() })
	case <-h.ctx.Done():
	}
}

func (h *BuildsAPIHandler) notify(builder config.BuilderConfig, note BuilderNotification) error {
	body, err := json.Marshal(note)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, builder.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range builder.HeadersExpanded() {
		req.Header.Set(k, v)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 512)) //nolint:mnd // enough of an error body to read
		return fmt.Errorf("builder answered %d: %s", resp.StatusCode, strings.TrimSpace(string(text)))
	}
	return nil
}

// open returns the open build for the request's file, or starts one.
func (h *BuildsAPIHandler) open(req BuildRequest) (BuildJob, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range h.order {
		j := h.jobs[id]
		if (j.Status == buildStatusRequested || j.Status == buildStatusBuilding) &&
			j.Name == req.Name && j.Version == req.Version && j.Filename == req.Filename {
			return *j, false
		}
	}
	raw := make([]byte, buildIDBytes)
	_, _ = rand.Read(raw)
	job := &BuildJob{ID: hex.EncodeToString(raw), BuildRequest: req, Status: buildStatusRequested, RequestedAt: time.Now().UTC()}
	h.jobs[job.ID] = job
	h.order = append(h.order, job.ID)
	if len(h.order) > buildJobsKept {
		delete(h.jobs, h.order[0])
		h.order = h.order[1:]
	}
	return *job, true
}

func (h *BuildsAPIHandler) snapshot(id string) (BuildJob, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	job, ok := h.jobs[id]
	if !ok {
		return BuildJob{}, false
	}
	return *job, true
}

func (h *BuildsAPIHandler) update(id string, change func(*BuildJob)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if job, ok := h.jobs[id]; ok {
		change(job)
	}
}

// finish ends a build that is still open; a build ends once.
func (h *BuildsAPIHandler) finish(id string, change func(*BuildJob)) {
	h.update(id, func(j *BuildJob) {
		if j.Status == buildStatusDone || j.Status == buildStatusFailed {
			return
		}
		change(j)
		j.FinishedAt = time.Now().UTC()
	})
}

// PackageBuilds returns what the package page shows of a hosted package's
// builds: for each file its latest build, unless that one is done, newest
// first. A done build is left out because its file is listed as a version.
// It is nil-safe, so the page needn't know whether building is enabled.
func (h *BuildsAPIHandler) PackageBuilds(ecosystem, name string) []BuildJob {
	if h == nil || ecosystem != buildEcosystem {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []BuildJob
	seen := make(map[[2]string]bool)
	for i := len(h.order) - 1; i >= 0; i-- {
		j := h.jobs[h.order[i]]
		if j.Name != name {
			continue
		}
		file := [2]string{j.Version, j.Filename}
		if seen[file] {
			continue
		}
		seen[file] = true
		if j.Status != buildStatusDone {
			out = append(out, *j)
		}
	}
	return out
}

// Open reports whether the build is still waiting for its file.
func (j BuildJob) Open() bool {
	return j.Status == buildStatusRequested || j.Status == buildStatusBuilding
}

// anyOpen reports whether one of the builds is still open.
func anyOpen(builds []BuildJob) bool {
	for _, b := range builds {
		if b.Open() {
			return true
		}
	}
	return false
}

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
	"github.com/git-pkgs/proxy/internal/database"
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
	buildIDBytes        = 12
	// buildsKeptFor is how long a finished build stays in the database.
	buildsKeptFor = 30 * 24 * time.Hour

	buildStatusRequested = database.BuildRequested
	buildStatusBuilding  = database.BuildBuilding
	buildStatusDone      = database.BuildDone
	buildStatusFailed    = database.BuildFailed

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

	// expiresAt is when the builder's time to upload ends.
	expiresAt time.Time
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
	db             *database.DB
	hosted         *HostedAPIHandler
	builders       map[string]config.BuilderConfig
	signingKey     []byte
	uploadBaseURL  string
	timeout        time.Duration
	maxUploadBytes int64
	client         *http.Client
	logger         *slog.Logger
	ctx            context.Context

	// opening makes looking for an open build and recording a new one a
	// single step in this instance.
	opening sync.Mutex
}

// NewBuildsAPIHandler creates the /api/builds handler. Builds are kept in
// db, so their status outlasts a restart: a build stays open there until its
// file arrives or its time is up. ctx ends requests to builders that are
// under way when the server stops.
func NewBuildsAPIHandler(ctx context.Context, proxy *handler.Proxy, db *database.DB, hosted *HostedAPIHandler, cfg *config.BuildingConfig, baseURL string, maxUploadBytes int64, logger *slog.Logger) *BuildsAPIHandler {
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
		db:             db,
		hosted:         hosted,
		builders:       builders,
		signingKey:     []byte(cfg.SigningKeyExpanded()),
		uploadBaseURL:  strings.TrimSuffix(uploadBase, "/"),
		timeout:        cfg.TimeoutDuration(),
		maxUploadBytes: maxUploadBytes,
		client:         &http.Client{Timeout: buildNotifyTimeout},
		logger:         logger,
		ctx:            ctx,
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
	s.builds = NewBuildsAPIHandler(ctx, proxy, s.db, hosted, &s.cfg.Building, s.cfg.BaseURL, s.cfg.Hosted.MaxUploadBytes(), s.logger)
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

	job, created, err := h.open(req)
	if err != nil {
		h.logger.Error("failed to record build", "error", err)
		internalError(w, "failed to record the build")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !created {
		// The same file is already being built: report that build.
		writeJSON(w, job)
		return
	}
	go h.run(job, builder)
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
		h.fail(job.ID, "upload refused: "+err.Error())
		h.hosted.pushError(w, err)
		return
	}
	h.finish(job.ID, buildStatusDone, "", pushed.SHA256, pushed.Size)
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
	h.fail(job.ID, report.Error)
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

// run hands the build to the builder. Nothing waits for the upload here:
// a build whose time is up is failed by whoever looks at it next (expire).
func (h *BuildsAPIHandler) run(job BuildJob, builder config.BuilderConfig) {
	id, expires := job.ID, job.expiresAt
	note := BuilderNotification{
		ID: id, Ecosystem: buildEcosystem,
		Name: job.Name, Version: job.Version, Filename: job.Filename, Params: job.Params,
		UploadURL:  h.signedURL("/_internal/build-upload", buildActionUpload, id, expires.Unix()),
		FailureURL: h.signedURL("/_internal/build-failed", buildActionFail, id, expires.Unix()),
		ExpiresAt:  expires.UTC(),
	}
	if err := h.notify(builder, note); err != nil {
		h.logger.Warn("builder did not take the build", "build", id, "builder", builder.Name, "error", err)
		h.fail(id, "builder did not take the build: "+err.Error())
		return
	}
	if err := h.db.MarkBuildBuilding(id); err != nil {
		h.logger.Error("failed to record that the build started", "build", id, "error", err)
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
func (h *BuildsAPIHandler) open(req BuildRequest) (BuildJob, bool, error) {
	h.opening.Lock()
	defer h.opening.Unlock()
	now := time.Now()
	h.expire(now)
	existing, err := h.db.OpenBuild(req.Name, req.Version, req.Filename)
	if err != nil {
		return BuildJob{}, false, err
	}
	if existing != nil {
		return buildJobOf(*existing), false, nil
	}
	// A failed delete only leaves old rows for the next request.
	if err := h.db.DeleteBuildsFinishedBefore(now.Add(-buildsKeptFor)); err != nil {
		h.logger.Warn("failed to delete old builds", "error", err)
	}
	params := ""
	if len(req.Params) > 0 {
		encoded, err := json.Marshal(req.Params)
		if err != nil {
			return BuildJob{}, false, err
		}
		params = string(encoded)
	}
	raw := make([]byte, buildIDBytes)
	_, _ = rand.Read(raw)
	row := database.Build{
		ID: hex.EncodeToString(raw), Builder: req.Builder,
		Name: req.Name, Version: req.Version, Filename: req.Filename, Params: params,
		Status: buildStatusRequested, RequestedAtMS: now.UnixMilli(), ExpiresAtMS: now.Add(h.timeout).UnixMilli(),
	}
	if err := h.db.InsertBuild(row); err != nil {
		return BuildJob{}, false, err
	}
	return buildJobOf(row), true, nil
}

// expire fails the open builds whose time is up. It runs before every read
// instead of on a timer, so it doesn't matter whether the instance that
// asked for a build is still running.
func (h *BuildsAPIHandler) expire(now time.Time) {
	if err := h.db.FailExpiredBuilds(now, h.timeoutError()); err != nil {
		h.logger.Warn("failed to fail expired builds", "error", err)
	}
}

func (h *BuildsAPIHandler) timeoutError() string {
	return "no upload within " + h.timeout.String()
}

func (h *BuildsAPIHandler) snapshot(id string) (BuildJob, bool) {
	h.expire(time.Now())
	row, err := h.db.GetBuild(id)
	if err != nil {
		h.logger.Error("failed to read build", "build", id, "error", err)
		return BuildJob{}, false
	}
	if row == nil {
		return BuildJob{}, false
	}
	return buildJobOf(*row), true
}

// finish ends a build that is still open; a build ends once.
func (h *BuildsAPIHandler) finish(id, status, errText, sha256 string, size int64) {
	if _, err := h.db.FinishBuild(id, status, errText, sha256, size, time.Now()); err != nil {
		h.logger.Error("failed to record the end of a build", "build", id, "status", status, "error", err)
	}
}

func (h *BuildsAPIHandler) fail(id, errText string) {
	h.finish(id, buildStatusFailed, errText, "", 0)
}

// buildJobOf is a stored build as the API and the package page show it.
func buildJobOf(row database.Build) BuildJob {
	job := BuildJob{
		ID: row.ID,
		BuildRequest: BuildRequest{
			Builder: row.Builder, Name: row.Name, Version: row.Version, Filename: row.Filename,
		},
		Status: row.Status, Error: row.Error, SHA256: row.SHA256, Size: row.Size,
		RequestedAt: time.UnixMilli(row.RequestedAtMS).UTC(),
		expiresAt:   time.UnixMilli(row.ExpiresAtMS),
	}
	if row.Params != "" {
		_ = json.Unmarshal([]byte(row.Params), &job.Params)
	}
	if row.FinishedAtMS != 0 {
		job.FinishedAt = time.UnixMilli(row.FinishedAtMS).UTC()
	}
	return job
}

// PackageBuilds returns what the package page shows of a hosted package's
// builds: for each file its latest build, unless that one is done, newest
// first. A done build is left out because its file is listed as a version.
// It is nil-safe, so the page needn't know whether building is enabled.
func (h *BuildsAPIHandler) PackageBuilds(ecosystem, name string) []BuildJob {
	if h == nil || ecosystem != buildEcosystem {
		return nil
	}
	h.expire(time.Now())
	rows, err := h.db.PackageBuilds(name)
	if err != nil {
		h.logger.Error("failed to read builds", "name", name, "error", err)
		return nil
	}
	out := make([]BuildJob, 0, len(rows))
	for _, row := range rows {
		out = append(out, buildJobOf(row))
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

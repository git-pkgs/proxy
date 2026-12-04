package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/git-pkgs/proxy/internal/builder"
	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/database"
)

const builtFile = "built bytes"

// testBuilder is a builder that keeps what the proxy sent it and answers
// with status.
type testBuilder struct {
	*httptest.Server
	mu     sync.Mutex
	notes  []builder.Request
	header http.Header
	status int
}

func newTestBuilder(t *testing.T) *testBuilder {
	t.Helper()
	b := &testBuilder{status: http.StatusAccepted}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var note builder.Request
		_ = json.NewDecoder(r.Body).Decode(&note)
		b.mu.Lock()
		b.notes = append(b.notes, note)
		b.header = r.Header.Clone()
		status := b.status
		b.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(b.Close)
	return b
}

// note waits for the proxy's request to the builder.
func (b *testBuilder) note(t *testing.T) builder.Request {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		if len(b.notes) > 0 {
			defer b.mu.Unlock()
			return b.notes[0]
		}
		b.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the builder was not asked")
	return builder.Request{}
}

func (b *testBuilder) asked() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.notes)
}

func startBuildServer(t *testing.T, builder *testBuilder, timeout string) string {
	t.Helper()
	return startServerWith(t, func(cfg *config.Config) {
		cfg.Hosted = config.HostedConfig{Enabled: true, Token: testHostedToken}
		cfg.Building = config.BuildingConfig{
			Enabled: true, SigningKey: "build-key", Timeout: timeout,
			Builders: []config.BuilderConfig{{
				Name: "mac", URL: builder.URL, Headers: map[string]string{"X-Builder-Key": "secret"},
			}},
		}
	})
}

func send(t *testing.T, method, url, token, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, got
}

const ffmpegBuild = `{"builder":"mac","name":"ffmpeg","version":"abc123","filename":"ffmpeg-linux-arm64.tar.xz","params":{"platform":"linux/arm64"}}`

func requestBuild(t *testing.T, base string) BuildJob {
	t.Helper()
	status, body := send(t, http.MethodPost, base+"/api/builds", testHostedToken, ffmpegBuild)
	if status != http.StatusAccepted {
		t.Fatalf("POST /api/builds = %d %s, want 202", status, body)
	}
	var job BuildJob
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	return job
}

func buildJob(t *testing.T, base, id string) BuildJob {
	t.Helper()
	status, body := send(t, http.MethodGet, base+"/api/builds/"+id, "", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/builds/%s = %d %s", id, status, body)
	}
	var job BuildJob
	if err := json.Unmarshal(body, &job); err != nil {
		t.Fatal(err)
	}
	return job
}

func waitForBuildStatus(t *testing.T, base, id, want string) BuildJob {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var job BuildJob
	for time.Now().Before(deadline) {
		if job = buildJob(t, base, id); job.Status == want {
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("build is %q (%s), want %q", job.Status, job.Error, want)
	return job
}

func TestBuiltFileIsHostedAfterTheBuilderUploadsIt(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")

	job := requestBuild(t, base)
	note := builder.note(t)

	if note.ID != job.ID || note.Ecosystem != "generic" || note.Name != "ffmpeg" || note.Version != "abc123" ||
		note.Filename != "ffmpeg-linux-arm64.tar.xz" || note.Params["platform"] != "linux/arm64" {
		t.Errorf("builder got %+v, want the requested build", note)
	}
	if got := builder.header.Get("X-Builder-Key"); got != "secret" {
		t.Errorf("builder got header %q, want the configured one", got)
	}
	if !strings.HasPrefix(note.UploadURL, base+"/_internal/build-upload?") {
		t.Errorf("upload URL %q does not point at this proxy", note.UploadURL)
	}
	waitForBuildStatus(t, base, job.ID, buildStatusBuilding)

	// The builder holds no token: the signed URL is all it has.
	if status, body := send(t, http.MethodPut, note.UploadURL, "", builtFile); status != http.StatusCreated {
		t.Fatalf("upload = %d %s, want 201", status, body)
	}

	sum := sha256.Sum256([]byte(builtFile))
	done := buildJob(t, base, job.ID)
	if done.Status != buildStatusDone || done.SHA256 != hex.EncodeToString(sum[:]) || done.Size != int64(len(builtFile)) {
		t.Errorf("build = %+v, want done with the file's sha256 and size", done)
	}
	status, body := send(t, http.MethodGet, base+"/generic/hosted/ffmpeg/abc123/ffmpeg-linux-arm64.tar.xz", "", "")
	if status != http.StatusOK || string(body) != builtFile {
		t.Errorf("hosted file = %d %q, want the built bytes", status, body)
	}
}

func TestBuildNeedsTheHostedToken(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")

	for _, token := range []string{"", "wrong"} {
		if status, _ := send(t, http.MethodPost, base+"/api/builds", token, ffmpegBuild); status != http.StatusUnauthorized {
			t.Errorf("POST /api/builds with token %q = %d, want 401", token, status)
		}
	}
	if builder.asked() != 0 {
		t.Error("the builder was asked without a valid token")
	}
}

func TestBuildRequestRejections(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")

	for name, body := range map[string]string{
		"not JSON":        `ffmpeg`,
		"unknown builder": `{"builder":"other","name":"ffmpeg","version":"1","filename":"f.tar"}`,
		"no filename":     `{"builder":"mac","name":"ffmpeg","version":"1"}`,
		"path in name":    `{"builder":"mac","name":"a/b","version":"1","filename":"f.tar"}`,
		"dots in version": `{"builder":"mac","name":"ffmpeg","version":"..","filename":"f.tar"}`,
	} {
		if status, got := send(t, http.MethodPost, base+"/api/builds", testHostedToken, body); status != http.StatusBadRequest {
			t.Errorf("%s: POST /api/builds = %d %s, want 400", name, status, got)
		}
	}
	if builder.asked() != 0 {
		t.Error("the builder was asked for a refused request")
	}
}

func TestBuildOfAFileThatIsAlreadyHostedIsRefused(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	if status := putBody(t, base+"/api/hosted/generic/ffmpeg/abc123/ffmpeg-linux-arm64.tar.xz", testHostedToken, "pushed"); status != http.StatusCreated {
		t.Fatalf("push = %d, want 201", status)
	}

	if status, body := send(t, http.MethodPost, base+"/api/builds", testHostedToken, ffmpegBuild); status != http.StatusConflict {
		t.Errorf("POST /api/builds = %d %s, want 409", status, body)
	}
	if builder.asked() != 0 {
		t.Error("the builder was asked for a file that is already hosted")
	}
}

func TestSecondRequestForAnOpenBuildReportsThatBuild(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")

	first := requestBuild(t, base)
	builder.note(t)
	status, body := send(t, http.MethodPost, base+"/api/builds", testHostedToken, ffmpegBuild)
	var second BuildJob
	_ = json.Unmarshal(body, &second)

	if status != http.StatusOK || second.ID != first.ID {
		t.Errorf("second request = %d with build %q, want 200 with build %q", status, second.ID, first.ID)
	}
	waitForBuildStatus(t, base, first.ID, buildStatusBuilding)
	if builder.asked() != 1 {
		t.Errorf("the builder was asked %d times, want once", builder.asked())
	}
}

func TestUploadNeedsItsSignature(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	job := requestBuild(t, base)
	note := builder.note(t)
	other := requestOther(t, base)

	for name, target := range map[string]string{
		"no signature":             base + "/_internal/build-upload?id=" + job.ID,
		"changed signature":        note.UploadURL[:len(note.UploadURL)-1] + flipHex(note.UploadURL[len(note.UploadURL)-1:]),
		"another build's id":       strings.Replace(note.UploadURL, "id="+job.ID, "id="+other, 1),
		"the failure URL's sig":    strings.Replace(note.FailureURL, "build-failed", "build-upload", 1),
		"an expiry moved further":  moveExpiry(t, note.UploadURL),
		"an expiry in the past":    strings.Replace(note.UploadURL, "exp=", "exp=1&was=", 1),
		"a build that isn't there": strings.Replace(note.UploadURL, "id="+job.ID, "id=nope", 1),
	} {
		if status, body := send(t, http.MethodPut, target, "", builtFile); status != http.StatusForbidden {
			t.Errorf("%s: upload = %d %s, want 403", name, status, body)
		}
	}
	if status, _ := send(t, http.MethodGet, base+"/generic/hosted/ffmpeg/abc123/ffmpeg-linux-arm64.tar.xz", "", ""); status != http.StatusNotFound {
		t.Errorf("hosted file = %d after refused uploads, want 404", status)
	}
}

// requestOther asks for a second, different build and returns its id.
func requestOther(t *testing.T, base string) string {
	t.Helper()
	status, body := send(t, http.MethodPost, base+"/api/builds", testHostedToken,
		`{"builder":"mac","name":"other","version":"1","filename":"other.tar"}`)
	if status != http.StatusAccepted {
		t.Fatalf("second build = %d %s", status, body)
	}
	var job BuildJob
	_ = json.Unmarshal(body, &job)
	return job.ID
}

func flipHex(c string) string {
	if c == "0" {
		return "1"
	}
	return "0"
}

func moveExpiry(t *testing.T, signed string) string {
	t.Helper()
	_, rest, ok := strings.Cut(signed, "exp=")
	exp, _, _ := strings.Cut(rest, "&")
	if !ok || exp == "" {
		t.Fatalf("no exp in %q", signed)
	}
	return strings.Replace(signed, "exp="+exp, "exp="+exp+"0", 1)
}

func TestUploadIsTakenOnce(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	requestBuild(t, base)
	note := builder.note(t)
	if status, _ := send(t, http.MethodPut, note.UploadURL, "", builtFile); status != http.StatusCreated {
		t.Fatalf("first upload = %d, want 201", status)
	}

	if status, _ := send(t, http.MethodPut, note.UploadURL, "", "other bytes"); status != http.StatusConflict {
		t.Errorf("second upload = %d, want 409", status)
	}
	if _, body := send(t, http.MethodGet, base+"/generic/hosted/ffmpeg/abc123/ffmpeg-linux-arm64.tar.xz", "", ""); string(body) != builtFile {
		t.Errorf("hosted file = %q, want the first upload", body)
	}
}

func TestUploadWithAWrongSHA256FailsTheBuild(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	job := requestBuild(t, base)
	note := builder.note(t)

	status, _ := send(t, http.MethodPut, note.UploadURL+"&sha256="+strings.Repeat("0", 64), "", builtFile)

	if status != http.StatusBadRequest {
		t.Errorf("upload = %d, want 400", status)
	}
	if failed := buildJob(t, base, job.ID); failed.Status != buildStatusFailed || !strings.Contains(failed.Error, "upload refused") {
		t.Errorf("build = %+v, want failed by the refused upload", failed)
	}
}

func TestBuilderReportsAFailure(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	job := requestBuild(t, base)
	note := builder.note(t)

	if status, body := send(t, http.MethodPost, note.FailureURL, "", `{"error":"configure failed"}`); status != http.StatusNoContent {
		t.Fatalf("failure report = %d %s, want 204", status, body)
	}

	if failed := buildJob(t, base, job.ID); failed.Status != buildStatusFailed || failed.Error != "configure failed" {
		t.Errorf("build = %+v, want failed with the builder's reason", failed)
	}
	if status, _ := send(t, http.MethodPut, note.UploadURL, "", builtFile); status != http.StatusConflict {
		t.Errorf("upload after the failure = %d, want 409", status)
	}
}

func TestBuildFailsWhenTheBuilderRefusesIt(t *testing.T) {
	builder := newTestBuilder(t)
	builder.status = http.StatusServiceUnavailable
	base := startBuildServer(t, builder, "1m")

	job := requestBuild(t, base)

	failed := waitForBuildStatus(t, base, job.ID, buildStatusFailed)
	if !strings.Contains(failed.Error, "503") {
		t.Errorf("error = %q, want it to name the builder's answer", failed.Error)
	}
}

func TestBuildFailsWhenNothingIsUploadedInTime(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "50ms")

	job := requestBuild(t, base)
	note := builder.note(t)

	failed := waitForBuildStatus(t, base, job.ID, buildStatusFailed)
	if !strings.Contains(failed.Error, "no upload within") {
		t.Errorf("error = %q, want the timeout", failed.Error)
	}
	// The build is over, whether or not the signature's second has passed.
	if status, _ := send(t, http.MethodPut, note.UploadURL, "", builtFile); status != http.StatusConflict {
		t.Errorf("upload after the timeout = %d, want 409", status)
	}
}

func TestBuildRoutesFollowConfig(t *testing.T) {
	base := startHostedServer(t, config.HostedConfig{Enabled: true, Token: testHostedToken})

	if status, _ := send(t, http.MethodPost, base+"/api/builds", testHostedToken, ffmpegBuild); status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/builds with building off = %d, want no such route", status)
	}
}

func TestUnknownBuildIsNotFound(t *testing.T) {
	base := startBuildServer(t, newTestBuilder(t), "1m")

	if status, _ := send(t, http.MethodGet, base+"/api/builds/nope", "", ""); status != http.StatusNotFound {
		t.Errorf("GET /api/builds/nope = %d, want 404", status)
	}
}

// A correctly signed URL stops working when its expiry has passed, also for
// a build that is still open.
// newBuildsHandler is a handler on a database of its own, without a proxy:
// for what needs no HTTP.
func newBuildsHandler(t *testing.T) (*BuildsAPIHandler, *database.DB) {
	t.Helper()
	db, err := database.Create(filepath.Join(t.TempDir(), "builds.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := &config.BuildingConfig{Enabled: true, SigningKey: "build-key", Builders: []config.BuilderConfig{{Name: "mac", URL: "http://mac/build"}}}
	if err := cfg.Validate(true); err != nil {
		t.Fatal(err)
	}
	return NewBuildsAPIHandler(t.Context(), nil, db, nil, cfg, builder.NewSet(), "http://proxy", 0, slog.New(slog.NewTextHandler(io.Discard, nil))), db
}

// A read shows an open build past its time as failed without recording it,
// and leaves a build that ended in time as it ended.
func TestReadShowsOnlyAnOpenBuildPastItsTimeAsFailed(t *testing.T) {
	h, db := newBuildsHandler(t)
	past := time.Now().Add(-time.Hour)
	row := func(id, version, status string) database.Build {
		return database.Build{
			ID: id, Builder: "mac", Name: "ffmpeg", Version: version, Filename: "f.tar", Status: status,
			RequestedAtMS: past.Add(-time.Hour).UnixMilli(), ExpiresAtMS: past.UnixMilli(),
		}
	}
	for _, b := range []database.Build{row("open", "1", buildStatusBuilding), row("done", "2", buildStatusDone), row("failed", "3", buildStatusFailed)} {
		if b.Status == buildStatusFailed {
			b.Error = "configure failed"
		}
		if err := db.InsertBuild(b); err != nil {
			t.Fatal(err)
		}
	}

	open, _ := h.snapshot("open")
	if open.Status != buildStatusFailed || !strings.Contains(open.Error, "no upload within") || !open.FinishedAt.Equal(time.UnixMilli(past.UnixMilli())) {
		t.Errorf("open build past its time = %+v, want failed by the timeout at its expiry", open)
	}
	if stored, _ := db.GetBuild("open"); stored == nil || stored.Status != buildStatusBuilding {
		t.Errorf("stored build = %+v, want a read to leave it as it is", stored)
	}
	if done, _ := h.snapshot("done"); done.Status != buildStatusDone || done.Error != "" {
		t.Errorf("done build = %+v, want it done", done)
	}
	if failed, _ := h.snapshot("failed"); failed.Error != "configure failed" {
		t.Errorf("failed build = %+v, want its own reason", failed)
	}

	page := map[string]BuildJob{}
	for _, job := range h.PackageBuilds(buildEcosystem, "ffmpeg") {
		page[job.ID] = job
	}
	if len(page) != 2 || page["open"].Status != buildStatusFailed || page["failed"].Error != "configure failed" {
		t.Errorf("package page builds = %+v, want the timed-out and the failed build, both failed", page)
	}
}

func TestSignedURLExpires(t *testing.T) {
	h, _ := newBuildsHandler(t)
	job, _, err := h.open(BuildRequest{Builder: "mac", Name: "ffmpeg", Version: "1", Filename: "f.tar"})
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		exp  int64
		want int
	}{
		"a second ago": {time.Now().Unix() - 1, http.StatusForbidden},
		"in a minute":  {time.Now().Add(time.Minute).Unix(), http.StatusOK},
	} {
		signed := h.signedURL("/_internal/build-upload", buildActionUpload, job.ID, tc.exp)
		rec := httptest.NewRecorder()
		_, ok := h.signedJob(rec, httptest.NewRequest(http.MethodPut, signed, nil), buildActionUpload)
		if rec.Code != tc.want || ok != (tc.want == http.StatusOK) {
			t.Errorf("%s: signedJob = %d, %v; want %d", name, rec.Code, ok, tc.want)
		}
	}
}

func packagePage(t *testing.T, base, name string) (int, string) {
	t.Helper()
	status, body := send(t, http.MethodGet, base+"/ui/package/generic/"+name, "", "")
	return status, string(body)
}

func TestPackagePageShowsABuildThatIsOpen(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	if status, _ := packagePage(t, base, "ffmpeg"); status != http.StatusNotFound {
		t.Fatalf("package page before any build = %d, want 404", status)
	}

	job := requestBuild(t, base)
	note := builder.note(t)
	waitForBuildStatus(t, base, job.ID, buildStatusBuilding)

	// Nothing is stored for the package yet; the page shows the build.
	status, page := packagePage(t, base, "ffmpeg")
	if status != http.StatusOK {
		t.Fatalf("package page during the first build = %d, want 200", status)
	}
	for _, want := range []string{`data-build-status="building"`, "ffmpeg-linux-arm64.tar.xz", "version abc123", "mac ·", "window.location.reload"} {
		if !strings.Contains(page, want) {
			t.Errorf("package page lacks %q while the build is open", want)
		}
	}

	if status, _ := send(t, http.MethodPut, note.UploadURL, "", builtFile); status != http.StatusCreated {
		t.Fatalf("upload = %d, want 201", status)
	}

	// Built: the file is a version now, and the build is no longer listed.
	_, page = packagePage(t, base, "ffmpeg")
	if strings.Contains(page, `id="builds"`) || strings.Contains(page, "window.location.reload") {
		t.Error("package page still lists the build after its file was stored")
	}
	if !strings.Contains(page, "abc123") {
		t.Error("package page does not list the built version")
	}
}

func TestPackagePageShowsAFailedBuildUntilTheFileIsBuilt(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	requestBuild(t, base)
	failed := builder.note(t)
	send(t, http.MethodPost, failed.FailureURL, "", `{"error":"configure: <x264> not found"}`)

	_, page := packagePage(t, base, "ffmpeg")
	for _, want := range []string{`data-build-status="failed"`, "configure: &lt;x264&gt; not found"} {
		if !strings.Contains(page, want) {
			t.Errorf("package page lacks %q after the failed build", want)
		}
	}
	if strings.Contains(page, "window.location.reload") {
		t.Error("package page reloads although no build is open")
	}

	// A new build of the same file takes the failed one's place.
	second := requestBuild(t, base)
	waitForBuildStatus(t, base, second.ID, buildStatusBuilding)
	_, page = packagePage(t, base, "ffmpeg")
	if strings.Contains(page, `data-build-status="failed"`) || !strings.Contains(page, `data-build-status="building"`) {
		t.Error("package page should show only the new build of the file")
	}
}

func TestPackagePageShowsOnlyItsOwnBuilds(t *testing.T) {
	builder := newTestBuilder(t)
	base := startBuildServer(t, builder, "1m")
	requestBuild(t, base)
	requestOther(t, base)

	_, page := packagePage(t, base, "other")
	if strings.Contains(page, "ffmpeg-linux-arm64.tar.xz") || !strings.Contains(page, "other.tar") {
		t.Error("package page of one package lists another package's build")
	}
	if status, _ := send(t, http.MethodGet, base+"/ui/package/npm/ffmpeg", "", ""); status != http.StatusNotFound {
		t.Errorf("npm package of the same name = %d, want 404", status)
	}
}

func TestPackagePageWithoutBuildingHasNoBuilds(t *testing.T) {
	base := startHostedServer(t, config.HostedConfig{Enabled: true, Token: testHostedToken})
	if status := putBody(t, base+"/api/hosted/generic/ffmpeg/abc123/f.tar", testHostedToken, "pushed"); status != http.StatusCreated {
		t.Fatalf("push = %d, want 201", status)
	}

	status, page := packagePage(t, base, "ffmpeg")
	if status != http.StatusOK || strings.Contains(page, `id="builds"`) {
		t.Errorf("package page = %d, with builds section: %v; want 200 without", status, strings.Contains(page, `id="builds"`))
	}
}

// startBuildServerOn starts a proxy with building enabled on the database
// and storage in dir, and returns a function that stops it.
func startBuildServerOn(t *testing.T, dir string, builder *testBuilder, timeout string) (string, func()) {
	t.Helper()
	return startStoppableServer(t, func(cfg *config.Config) {
		cfg.Database.Path = filepath.Join(dir, "proxy.db")
		cfg.Storage.URL = "file://" + filepath.Join(dir, "artifacts")
		cfg.Hosted = config.HostedConfig{Enabled: true, Token: testHostedToken}
		cfg.Building = config.BuildingConfig{
			Enabled: true, SigningKey: "build-key", Timeout: timeout,
			Builders: []config.BuilderConfig{{Name: "mac", URL: builder.URL}},
		}
	})
}

// onProxy points a URL the stopped proxy signed at the proxy started after
// it, which listens on another port.
func onProxy(signed, was, now string) string {
	return now + strings.TrimPrefix(signed, was)
}

func TestOpenBuildOutlastsARestart(t *testing.T) {
	builder := newTestBuilder(t)
	dir := t.TempDir()
	first, stop := startBuildServerOn(t, dir, builder, "1m")
	job := requestBuild(t, first)
	note := builder.note(t)
	waitForBuildStatus(t, first, job.ID, buildStatusBuilding)
	stop()

	second, _ := startBuildServerOn(t, dir, builder, "1m")

	restarted := buildJob(t, second, job.ID)
	if restarted.Status != buildStatusBuilding || restarted.Params["platform"] != "linux/arm64" || !restarted.RequestedAt.Equal(job.RequestedAt.Truncate(time.Millisecond)) {
		t.Errorf("build after the restart = %+v, want it as it was: building, with its params and time", restarted)
	}
	if _, page := packagePage(t, second, "ffmpeg"); !strings.Contains(page, `data-build-status="building"`) {
		t.Error("package page after the restart does not show the open build")
	}

	// The builder finishes while the first proxy is gone and uploads to
	// the one that replaced it.
	if status, body := send(t, http.MethodPut, onProxy(note.UploadURL, first, second), "", builtFile); status != http.StatusCreated {
		t.Fatalf("upload after the restart = %d %s, want 201", status, body)
	}
	if done := buildJob(t, second, job.ID); done.Status != buildStatusDone || done.Size != int64(len(builtFile)) {
		t.Errorf("build = %+v, want done", done)
	}
	if builder.asked() != 1 {
		t.Errorf("the builder was asked %d times, want once: a restart must not ask again", builder.asked())
	}
}

func TestFailedBuildOutlastsARestart(t *testing.T) {
	builder := newTestBuilder(t)
	dir := t.TempDir()
	first, stop := startBuildServerOn(t, dir, builder, "1m")
	job := requestBuild(t, first)
	note := builder.note(t)
	send(t, http.MethodPost, note.FailureURL, "", `{"error":"configure failed"}`)
	stop()

	second, _ := startBuildServerOn(t, dir, builder, "1m")

	if failed := buildJob(t, second, job.ID); failed.Status != buildStatusFailed || failed.Error != "configure failed" || failed.FinishedAt.IsZero() {
		t.Errorf("build after the restart = %+v, want failed with its reason", failed)
	}
	if _, page := packagePage(t, second, "ffmpeg"); !strings.Contains(page, "configure failed") {
		t.Error("package page after the restart does not show the failed build")
	}
}

// The proxy that asked for the build fails it when its time is up. When
// that proxy has stopped, the next one to look at the build does.
func TestBuildWhoseProxyStoppedFailsWhenItsTimeIsUp(t *testing.T) {
	builder := newTestBuilder(t)
	dir := t.TempDir()
	first, stop := startBuildServerOn(t, dir, builder, "1s")
	job := requestBuild(t, first)
	note := builder.note(t)
	waitForBuildStatus(t, first, job.ID, buildStatusBuilding)
	stop()
	time.Sleep(time.Until(note.ExpiresAt) + 50*time.Millisecond)

	second, _ := startBuildServerOn(t, dir, builder, "1s")

	if failed := buildJob(t, second, job.ID); failed.Status != buildStatusFailed || !strings.Contains(failed.Error, "no upload within") {
		t.Errorf("build = %+v, want failed by the timeout", failed)
	}
	// The file can be asked for again.
	if again := requestBuild(t, second); again.ID == job.ID {
		t.Error("the new request reported the failed build")
	}
}

// A builder with a body template gets the build in that shape; here the one
// GitHub's workflow dispatch takes.
func TestBuilderWithABodyTemplateGetsTheBuildInItsShape(t *testing.T) {
	var mu sync.Mutex
	var got struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	var auth, contentType string
	ci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auth, contentType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ci.Close)
	t.Setenv("CI_TEST_TOKEN", "ci-token")
	base := startServerWith(t, func(cfg *config.Config) {
		cfg.Hosted = config.HostedConfig{Enabled: true, Token: testHostedToken}
		cfg.Building = config.BuildingConfig{
			Enabled: true, SigningKey: "build-key",
			Builders: []config.BuilderConfig{{
				Name: "mac", URL: ci.URL,
				Headers:     map[string]string{"Authorization": "Bearer ${CI_TEST_TOKEN}"},
				ContentType: "application/json; charset=utf-8",
				Body:        `{"ref":"main","inputs":{"version":{{json .Version}},"filename":{{json .Filename}},"platform":{{json .Params.platform}},"upload_url":{{json .UploadURL}}}}`,
			}},
		}
	})

	job := requestBuild(t, base)
	waitForBuildStatus(t, base, job.ID, buildStatusBuilding)

	mu.Lock()
	inputs, ref, sent, sentType := got.Inputs, got.Ref, auth, contentType
	mu.Unlock()
	if sentType != "application/json; charset=utf-8" {
		t.Errorf("CI got Content-Type %q, want the configured one", sentType)
	}
	if ref != "main" || inputs["version"] != "abc123" || inputs["filename"] != "ffmpeg-linux-arm64.tar.xz" || inputs["platform"] != "linux/arm64" {
		t.Errorf("CI got ref %q and inputs %v, want the build in the template's shape", ref, inputs)
	}
	if sent != "Bearer ci-token" {
		t.Errorf("CI got Authorization %q, want the configured token", sent)
	}
	// What the CI job would do with its input.
	if status, body := send(t, http.MethodPut, inputs["upload_url"], "", builtFile); status != http.StatusCreated {
		t.Fatalf("upload to the templated URL = %d %s, want 201", status, body)
	}
	if done := buildJob(t, base, job.ID); done.Status != buildStatusDone {
		t.Errorf("build = %+v, want done", done)
	}
}

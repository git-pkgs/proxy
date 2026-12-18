package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/git-pkgs/proxy/internal/database"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/mirror"
	"github.com/git-pkgs/proxy/internal/storage/backend"
	"github.com/git-pkgs/registries/fetch"
	"github.com/go-chi/chi/v5"
)

func setupMirrorAPI(t *testing.T) *MirrorAPIHandler {
	t.Helper()

	dbPath := t.TempDir() + "/test.db"
	db, err := database.Create(dbPath)
	if err != nil {
		t.Fatalf("creating database: %v", err)
	}
	if err := db.MigrateSchema(); err != nil {
		t.Fatalf("migrating schema: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	storeDir := t.TempDir()
	store, err := backend.OpenBucket(context.Background(), "file://"+storeDir)
	if err != nil {
		t.Fatalf("opening storage: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	fetcher := fetch.NewFetcher()
	resolver := fetch.NewResolver()
	proxy := handler.NewProxy(db.Records(), store, fetcher, resolver, logger)

	m := mirror.New(proxy, db, store, logger, 1)
	// Jobs are stopped and waited for before the database and directories
	// are removed.
	ctx, cancel := context.WithCancel(context.Background())
	js := mirror.NewJobStore(ctx, m)
	t.Cleanup(func() {
		cancel()
		js.Wait()
	})
	return NewMirrorAPIHandler(js)
}

func TestMirrorAPICreateJob(t *testing.T) {
	h := setupMirrorAPI(t)

	body, _ := json.Marshal(mirror.JobRequest{
		PURLs: []string{"pkg:npm/lodash@4.17.21"},
	})

	req := httptest.NewRequest("POST", "/api/mirror", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want %d", w.Code, http.StatusAccepted)
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp["id"] == "" {
		t.Error("expected non-empty job ID")
	}
}

func TestMirrorAPICreateJobFromInlineSBOM(t *testing.T) {
	h := setupMirrorAPI(t)

	body, err := json.Marshal(mirror.JobRequest{
		SBOM: json.RawMessage(`{
			"bomFormat":"CycloneDX",
			"specVersion":"1.4",
			"components":[{
				"type":"library",
				"name":"lodash",
				"version":"4.17.21",
				"purl":"pkg:npm/lodash@4.17.21"
			}]
		}`),
	})
	if err != nil {
		t.Fatalf("marshaling request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/mirror", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusAccepted, w.Body.String())
	}

	var resp map[string]string
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	if resp["id"] == "" {
		t.Error("expected non-empty job ID")
	}
}

func TestMirrorAPICreateJobRejectsPURLsAndSBOM(t *testing.T) {
	h := setupMirrorAPI(t)

	body, err := json.Marshal(mirror.JobRequest{
		PURLs: []string{"pkg:npm/lodash@4.17.21"},
		SBOM:  json.RawMessage(`{"bomFormat":"CycloneDX","components":[]}`),
	})
	if err != nil {
		t.Fatalf("marshaling request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/mirror", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestMirrorAPICreateOversizedBody(t *testing.T) {
	h := setupMirrorAPI(t)

	body := bytes.Repeat([]byte("x"), int(maxBodySize)+1)
	req := httptest.NewRequest("POST", "/api/mirror", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestMirrorAPICreateInvalidBody(t *testing.T) {
	h := setupMirrorAPI(t)

	req := httptest.NewRequest("POST", "/api/mirror", bytes.NewReader([]byte("not json")))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestMirrorAPICreateEmptyRequest(t *testing.T) {
	h := setupMirrorAPI(t)

	body, _ := json.Marshal(mirror.JobRequest{})
	req := httptest.NewRequest("POST", "/api/mirror", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestMirrorAPIGetNotFound(t *testing.T) {
	h := setupMirrorAPI(t)

	r := chi.NewRouter()
	r.Get("/api/mirror/{id}", h.HandleGet)

	req := httptest.NewRequest("GET", "/api/mirror/nonexistent", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestMirrorAPICancelNotFound(t *testing.T) {
	h := setupMirrorAPI(t)

	r := chi.NewRouter()
	r.Delete("/api/mirror/{id}", h.HandleCancel)

	req := httptest.NewRequest("DELETE", "/api/mirror/nonexistent", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestMirrorAPICreateAndGetJob(t *testing.T) {
	h := setupMirrorAPI(t)

	// Create a job
	body, _ := json.Marshal(mirror.JobRequest{
		PURLs: []string{"pkg:npm/lodash@4.17.21"},
	})
	createReq := httptest.NewRequest("POST", "/api/mirror", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	createW := httptest.NewRecorder()
	h.HandleCreate(createW, createReq)

	var createResp map[string]string
	_ = json.NewDecoder(createW.Body).Decode(&createResp)
	jobID := createResp["id"]

	// Get the job
	r := chi.NewRouter()
	r.Get("/api/mirror/{id}", h.HandleGet)

	getReq := httptest.NewRequest("GET", "/api/mirror/"+jobID, nil)
	getW := httptest.NewRecorder()
	r.ServeHTTP(getW, getReq)

	if getW.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", getW.Code, http.StatusOK)
	}

	var job mirror.Job
	if err := json.NewDecoder(getW.Body).Decode(&job); err != nil {
		t.Fatalf("decoding job: %v", err)
	}
	if job.ID != jobID {
		t.Errorf("job ID = %q, want %q", job.ID, jobID)
	}
}

// TestMirrorAPICreateRequiresJSON checks that only JSON requests start jobs.
// A page on another site can make a browser POST text/plain or form data
// without a CORS preflight, but not application/json.
func TestMirrorAPICreateRequiresJSON(t *testing.T) {
	h := setupMirrorAPI(t)
	body := `{"purls":["pkg:npm/lodash@4.17.21"],"x":"="}`

	for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		req := httptest.NewRequest(http.MethodPost, "/api/mirror", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.HandleCreate(w, req)
		if w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q: status = %d, want %d", contentType, w.Code, http.StatusUnsupportedMediaType)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/mirror", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	w := httptest.NewRecorder()
	h.HandleCreate(w, req)
	if w.Code != http.StatusAccepted {
		t.Errorf("application/json with charset: status = %d, want %d", w.Code, http.StatusAccepted)
	}
}

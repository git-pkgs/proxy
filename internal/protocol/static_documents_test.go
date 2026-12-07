package protocol

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/git-pkgs/proxy/internal/config"
	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/go-chi/chi/v5"
)

func TestNewRegistryPublishesItsStaticDocuments(t *testing.T) {
	previous := registries
	t.Cleanup(func() { registries = previous })
	registries = append(registries, registry{"example", "/example", func(b bindings) http.Handler {
		mux := handler.NewDocumentMux()
		mux.HandleDocument("/index", http.Header{"Content-Type": {"text/plain"}}, []byte(b.baseURL))
		mux.HandleFunc("GET /download", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
		return mux
	}})
	const base = "https://packages.example"
	responses := StaticDocuments(base)
	doc, ok := responses["/example/index"]
	if !ok || string(doc.Body) != base {
		t.Fatal("missing generated index")
	}
	if _, ok := responses["/example/download"]; ok {
		t.Fatal("generated a native download")
	}
	cfg := config.Default()
	request := func(tag string) *httptest.ResponseRecorder {
		r := chi.NewRouter()
		Mount(r, handler.NewProxy(nil, nil, nil, nil, nil), cfg, base, nil)
		req := httptest.NewRequest(http.MethodGet, "/example/index", nil)
		req.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	if w := request(""); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), doc.Body) {
		t.Fatal("generated and native documents differ")
	}
	if w := request(doc.ETag); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != doc.ETag {
		t.Fatal("native did not confirm the built document")
	}
	cfg.DisabledEcosystems = []string{"example"}
	if w := request(doc.ETag); w.Code != http.StatusNotFound {
		t.Fatalf("disabled registry returned %d", w.Code)
	}
}

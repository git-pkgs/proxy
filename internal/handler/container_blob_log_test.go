package handler

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContainerHandler_BlobFetchFailureLog(t *testing.T) {
	digest := sha256Digest([]byte("blob"))

	tests := []struct {
		name       string
		clientLeft bool
		want       []string
		notWant    string
	}{
		{
			name: "upstream failure",
			want: []string{"level=ERROR", `msg="failed to fetch blob"`, "name=homebrew/core/jq", "digest=" + digest},
		},
		{
			name:       "client left",
			clientLeft: true,
			want:       []string{"level=INFO", "name=homebrew/core/jq", "digest=" + digest},
			notWant:    "level=ERROR",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxy, _, _, fetcher := setupTestProxy(t)
			logs := &bytes.Buffer{}
			proxy.Logger = slog.New(slog.NewTextHandler(logs, nil))
			fetcher.fetchErr = fmt.Errorf("fetching: %w", context.Canceled)
			h := &ContainerHandler{proxy: proxy, registryURL: "https://registry.example.test"}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.clientLeft {
				fetcher.onFetch = cancel
			}
			r := httptest.NewRequest(http.MethodGet, "/homebrew/core/jq/blobs/"+digest, nil).WithContext(ctx)
			w := httptest.NewRecorder()
			h.Routes().ServeHTTP(w, r)

			if w.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusBadGateway, w.Body.String())
			}
			for _, want := range tt.want {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("logs missing %q:\n%s", want, logs.String())
				}
			}
			if tt.notWant != "" && strings.Contains(logs.String(), tt.notWant) {
				t.Errorf("logs contain %q:\n%s", tt.notWant, logs.String())
			}
		})
	}
}

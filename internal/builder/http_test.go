package builder

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// service is a build service that keeps the last request it got.
type service struct {
	*httptest.Server
	body   string
	header http.Header
	status int
	answer string
}

func newService(t *testing.T) *service {
	t.Helper()
	s := &service{status: http.StatusAccepted}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.body, s.header = string(raw), r.Header.Clone()
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, s.answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func request() Request {
	return Request{
		ID: "b1", Ecosystem: "generic", Name: "ffmpeg", Version: `7.1"rc`, Filename: "ffmpeg.tar.xz",
		Params:     map[string]string{"platform": "linux/arm64"},
		UploadURL:  "http://proxy/_internal/build-upload?id=b1&exp=9&sig=aa",
		FailureURL: "http://proxy/_internal/build-failed?id=b1&exp=9&sig=bb",
		ExpiresAt:  time.Date(2026, 12, 4, 7, 30, 0, 0, time.UTC),
	}
}

func newBuilder(t *testing.T, url string, opts HTTPOptions) *HTTPBuilder {
	t.Helper()
	b, err := NewHTTPBuilder("mac", url, opts)
	if err != nil {
		t.Fatalf("NewHTTPBuilder: %v", err)
	}
	return b
}

func TestHTTPBuilderSendsTheRequestAsJSON(t *testing.T) {
	svc := newService(t)
	b := newBuilder(t, svc.URL, HTTPOptions{Headers: map[string]string{"X-Builder-Key": "secret"}})

	if err := b.Build(context.Background(), request()); err != nil {
		t.Fatalf("Build: %v", err)
	}

	var got Request
	if err := json.Unmarshal([]byte(svc.body), &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", svc.body, err)
	}
	want := request()
	if got.ID != want.ID || got.Ecosystem != want.Ecosystem || got.Name != want.Name || got.Version != want.Version ||
		got.Filename != want.Filename || got.Params["platform"] != "linux/arm64" ||
		got.UploadURL != want.UploadURL || got.FailureURL != want.FailureURL || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Errorf("service got %+v, want %+v", got, want)
	}
	for _, field := range []string{`"upload_url"`, `"failure_url"`, `"expires_at"`, `"filename"`} {
		if !strings.Contains(svc.body, field) {
			t.Errorf("body lacks the field %s the contract names", field)
		}
	}
	if svc.header.Get("Content-Type") != "application/json" || svc.header.Get("X-Builder-Key") != "secret" {
		t.Errorf("headers = %v, want JSON and the configured header", svc.header)
	}
	if b.Name() != "mac" {
		t.Errorf("Name = %q", b.Name())
	}
}

func TestHTTPBuilderTakesAny2xxAsTaken(t *testing.T) {
	for status, taken := range map[int]bool{200: true, 202: true, 204: true, 301: false, 400: false, 401: false, 503: false} {
		svc := newService(t)
		svc.status, svc.answer = status, "queue is full"
		// A redirect is an answer, not somewhere to send the request again.
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		b := newBuilder(t, svc.URL, HTTPOptions{Client: client})

		err := b.Build(context.Background(), request())

		if taken != (err == nil) {
			t.Errorf("status %d: Build = %v, want taken=%v", status, err, taken)
		}
		if err != nil && (!strings.Contains(err.Error(), "queue is full") || !strings.Contains(err.Error(), `"mac"`)) {
			t.Errorf("status %d: error %q should name the builder and its answer", status, err)
		}
	}
}

func TestHTTPBuilderReportsAnUnreachableService(t *testing.T) {
	svc := newService(t)
	url := svc.URL
	svc.Close()
	b := newBuilder(t, url, HTTPOptions{})

	if err := b.Build(context.Background(), request()); err == nil || !strings.Contains(err.Error(), `calling builder "mac"`) {
		t.Errorf("Build = %v, want an error naming the builder", err)
	}
}

// A workflow dispatch as GitHub's API takes it.
const githubBody = `{"ref":"main","inputs":{"version":{{json .Version}},"filename":{{json .Filename}},"platform":{{json .Params.platform}},"upload_url":{{json .UploadURL}},"failure_url":{{json .FailureURL}}}}`

func TestBodyTemplateShapesTheRequest(t *testing.T) {
	svc := newService(t)
	b := newBuilder(t, svc.URL, HTTPOptions{Body: githubBody})

	if err := b.Build(context.Background(), request()); err != nil {
		t.Fatalf("Build: %v", err)
	}

	var got struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal([]byte(svc.body), &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", svc.body, err)
	}
	want := request()
	if got.Ref != "main" || got.Inputs["version"] != want.Version || got.Inputs["filename"] != want.Filename ||
		got.Inputs["platform"] != "linux/arm64" || got.Inputs["upload_url"] != want.UploadURL || got.Inputs["failure_url"] != want.FailureURL {
		t.Errorf("service got %+v, want the request in the template's shape", got)
	}
}

func TestBodyTemplateFunctions(t *testing.T) {
	t.Setenv("BUILDER_TEST_TOKEN", `to"ken`)
	svc := newService(t)
	b := newBuilder(t, svc.URL, HTTPOptions{
		Body: `{"token":{{json (env "BUILDER_TEST_TOKEN")}},"until":{{json (rfc3339 .ExpiresAt)}},"missing":{{json .Params.nope}},"params":{{json .Params}}}`,
	})

	if err := b.Build(context.Background(), request()); err != nil {
		t.Fatalf("Build: %v", err)
	}

	want := `{"token":"to\"ken","until":"2026-12-04T07:30:00Z","missing":"","params":{"platform":"linux/arm64"}}`
	if svc.body != want {
		t.Errorf("body = %s\n      want %s", svc.body, want)
	}
}

func TestBodyTemplateForAFormBody(t *testing.T) {
	svc := newService(t)
	b := newBuilder(t, svc.URL, HTTPOptions{
		Body:        `ref=main&variables[UPLOAD_URL]={{urlquery .UploadURL}}&variables[VERSION]={{urlquery .Version}}`,
		ContentType: "application/x-www-form-urlencoded",
	})

	if err := b.Build(context.Background(), request()); err != nil {
		t.Fatalf("Build: %v", err)
	}

	want := `ref=main&variables[UPLOAD_URL]=http%3A%2F%2Fproxy%2F_internal%2Fbuild-upload%3Fid%3Db1%26exp%3D9%26sig%3Daa&variables[VERSION]=7.1%22rc`
	if svc.body != want {
		t.Errorf("body = %s\n      want %s", svc.body, want)
	}
	if got := svc.header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q, want the configured one", got)
	}
}

func TestBodyTemplatesThatAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		body, contentType, want string
	}{
		"does not parse":      {`{"version":{{json .Version}`, "", "invalid body template"},
		"unknown function":    {`{"version":{{quote .Version}}}`, "", "invalid body template"},
		"unknown field":       {`{"version":{{json .Nope}}}`, "", "does not render"},
		"value not escaped":   {`{"version":"{{.Version}}"}`, "", "does not render JSON"},
		"not JSON at all":     {`version={{urlquery .Version}}`, "", "does not render JSON"},
		"JSON with a charset": {`version={{urlquery .Version}}`, "application/json; charset=utf-8", "does not render JSON"},
	} {
		_, err := NewHTTPBuilder("mac", "http://mac/build", HTTPOptions{Body: tc.body, ContentType: tc.contentType})
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `"mac"`) {
			t.Errorf("%s: NewHTTPBuilder = %v, want an error naming the builder and %q", name, err, tc.want)
		}
	}
	// Outside JSON the proxy can't tell what a valid body is.
	if err := CheckBody(`version={{.Version}}`, "text/plain"); err != nil {
		t.Errorf("non-JSON body with another content type refused: %v", err)
	}
}

func TestSetFindsBuildersByName(t *testing.T) {
	mac := newBuilder(t, "http://mac/build", HTTPOptions{})
	ci, err := NewHTTPBuilder("ci", "http://ci/build", HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}
	set := NewSet(mac, ci)

	if got, ok := set["ci"]; !ok || got.Name() != "ci" {
		t.Errorf(`Get("ci") = %v, %v`, got, ok)
	}
	if _, ok := set["other"]; ok {
		t.Error(`Get("other") found a builder`)
	}
}

package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/template"
	"time"
)

const (
	contentTypeJSON = "application/json"
	// errorBodyLimit is how much of a refusing builder's answer is kept.
	errorBodyLimit = 512
)

// HTTPBuilder adapts an external HTTP build service to the Builder
// interface. It POSTs the request and takes any 2xx answer as "taken"; the
// service builds on its own time, PUTs the file to upload_url, or POSTs
// {"error": "..."} to failure_url.
//
// Without a body template the request body is the Request as JSON:
//
//	{
//	  "id": "5f2c…", "ecosystem": "generic", "name": "ffmpeg",
//	  "version": "7.1", "filename": "ffmpeg-7.1-linux-arm64.tar.xz",
//	  "params": {"platform": "linux/arm64"},
//	  "upload_url": "https://proxy.internal/_internal/build-upload?id=…&exp=…&sig=…",
//	  "failure_url": "https://proxy.internal/_internal/build-failed?id=…&exp=…&sig=…",
//	  "expires_at": "2026-12-04T07:30:00Z"
//	}
//
// With a body template (see ParseBody) the body is whatever the template
// renders, so the request can take the shape of another system's API, such
// as a CI system's "run this workflow with these inputs".
type HTTPBuilder struct {
	name        string
	url         string
	headers     map[string]string
	body        *template.Template
	contentType string
	client      *http.Client
}

// HTTPOptions are the optional parts of an HTTPBuilder.
type HTTPOptions struct {
	// Headers are sent with every request, for authenticating to the
	// build service.
	Headers map[string]string
	// Body is a body template as ParseBody takes it. Empty sends the
	// Request as JSON.
	Body string
	// ContentType is the request's Content-Type. Default: application/json.
	ContentType string
	// Client defaults to http.DefaultClient.
	Client *http.Client
}

// NewHTTPBuilder creates an HTTPBuilder called name that POSTs build
// requests to url.
func NewHTTPBuilder(name, url string, opts HTTPOptions) (*HTTPBuilder, error) {
	b := &HTTPBuilder{name: name, url: url, headers: opts.Headers, contentType: opts.ContentType, client: opts.Client}
	if b.contentType == "" {
		b.contentType = contentTypeJSON
	}
	if b.client == nil {
		b.client = http.DefaultClient
	}
	if opts.Body != "" {
		if err := CheckBody(opts.Body, b.contentType); err != nil {
			return nil, fmt.Errorf("builder %q: %w", name, err)
		}
		b.body, _ = ParseBody(opts.Body)
	}
	return b, nil
}

// Name returns the builder's configured name.
func (b *HTTPBuilder) Name() string { return b.name }

// Build POSTs req to the configured URL.
func (b *HTTPBuilder) Build(ctx context.Context, req Request) error {
	body, err := b.render(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request for builder %q: %w", b.name, err)
	}
	httpReq.Header.Set("Content-Type", b.contentType)
	for k, v := range b.headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := b.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("calling builder %q: %w", b.name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
		return fmt.Errorf("builder %q answered %d: %s", b.name, resp.StatusCode, strings.TrimSpace(string(text)))
	}
	return nil
}

func (b *HTTPBuilder) render(req Request) ([]byte, error) {
	if b.body == nil {
		body, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("marshal build request: %w", err)
		}
		return body, nil
	}
	var out bytes.Buffer
	if err := b.body.Execute(&out, req); err != nil {
		return nil, fmt.Errorf("rendering the body for builder %q: %w", b.name, err)
	}
	return out.Bytes(), nil
}

// ParseBody parses a body template. It is a Go text/template over a Request
// (.ID, .Ecosystem, .Name, .Version, .Filename, .Params, .UploadURL,
// .FailureURL, .ExpiresAt) with these functions next to the built-in ones:
//
//	json    the value as a JSON literal, quotes included: {{json .Version}}
//	env     an environment variable: {{json (env "CI_TOKEN")}}
//	rfc3339 a time as text: {{json (rfc3339 .ExpiresAt)}}
//
// A value is not escaped unless the template says so: use json in a JSON
// body and the built-in urlquery in a form body. A parameter the request
// doesn't have renders as the empty string.
func ParseBody(text string) (*template.Template, error) {
	t, err := template.New("body").Option("missingkey=zero").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			out, err := json.Marshal(v)
			return string(out), err
		},
		"env":     os.Getenv,
		"rfc3339": func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	}).Parse(text)
	if err != nil {
		return nil, fmt.Errorf("invalid body template: %w", err)
	}
	return t, nil
}

// CheckBody reports what is wrong with a body template before a build needs
// it: that it doesn't parse, doesn't render, or, for a JSON content type,
// renders something that isn't JSON. It renders a sample request whose
// values hold characters that need escaping, so a template that leaves a
// value unescaped is caught here.
func CheckBody(text, contentType string) error {
	t, err := ParseBody(text)
	if err != nil {
		return err
	}
	sample := Request{
		ID: "0123456789abcdef", Ecosystem: "generic",
		Name: `na"me`, Version: `1.0"\`, Filename: `file".tar.xz`,
		Params:     map[string]string{"sample": `va"lue`},
		UploadURL:  "https://proxy.example/_internal/build-upload?id=0123&exp=1&sig=ab",
		FailureURL: "https://proxy.example/_internal/build-failed?id=0123&exp=1&sig=cd",
		ExpiresAt:  time.Unix(0, 0),
	}
	var out bytes.Buffer
	if err := t.Execute(&out, sample); err != nil {
		return fmt.Errorf("body template does not render: %w", err)
	}
	if contentType == "" || strings.HasPrefix(contentType, contentTypeJSON) {
		if !json.Valid(out.Bytes()) {
			return fmt.Errorf("body template does not render JSON; write values as {{json .Field}}, or set another content type")
		}
	}
	return nil
}

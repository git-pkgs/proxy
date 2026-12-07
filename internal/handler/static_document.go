package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

// StaticDocument is a fixed GET response. Its validator covers the protocol
// headers as well as the body, including for documents with an empty body.
type StaticDocument struct {
	Body    []byte      `json:"body"`
	Headers http.Header `json:"headers"`
	ETag    string      `json:"etag"`
}

func (d StaticDocument) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for name, values := range d.Headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.Header().Set(headerETag, d.ETag)
	if ifNoneMatchHits(r.Header.Get("If-None-Match"), d.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set(headerContentLength, strconv.Itoa(len(d.Body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead && len(d.Body) > 0 {
		_, _ = w.Write(d.Body)
	}
}

// DocumentMux exposes fixed documents alongside ordinary ServeMux routes.
type DocumentMux struct {
	*http.ServeMux
	Documents map[string]StaticDocument
}

func NewDocumentMux() *DocumentMux {
	return &DocumentMux{ServeMux: http.NewServeMux(), Documents: make(map[string]StaticDocument)}
}

func (m *DocumentMux) HandleDocument(path string, headers http.Header, body []byte) {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "{}") || strings.HasSuffix(path, "/") {
		panic("static documents require an exact literal path")
	}
	sum := sha256.New()
	_ = headers.Write(sum)
	_, _ = sum.Write([]byte("\r\n"))
	_, _ = sum.Write(body)
	doc := StaticDocument{Headers: headers, Body: body, ETag: `"static-` + hex.EncodeToString(sum.Sum(nil)) + `"`}
	m.Handle("GET "+path, doc)
	m.Documents[path] = doc
}

package enrichment

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// errHandlerAborted is returned for a request whose handler aborted the
// response, as net/http's server would have closed the connection.
var errHandlerAborted = errors.New("handler aborted the response")

// handlerTransport answers requests with handler, in this process. The
// response is buffered whole before it is returned.
type handlerTransport struct {
	handler http.Handler
}

func (t handlerTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	in := req.Clone(req.Context())
	if in.Body == nil {
		in.Body = http.NoBody
	}
	in.RequestURI = in.URL.RequestURI()
	w := &responseBuffer{header: make(http.Header)}
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered != http.ErrAbortHandler { //nolint:errorlint // sentinel compared as net/http does
				panic(recovered)
			}
			resp, err = nil, errHandlerAborted
		}
	}()
	t.handler.ServeHTTP(w, in)
	return w.response(req), nil
}

// responseBuffer is the http.ResponseWriter handlerTransport hands its
// handler.
type responseBuffer struct {
	header http.Header
	// sent is header as it was when the status was written.
	sent   http.Header
	status int
	body   bytes.Buffer
}

func (b *responseBuffer) Header() http.Header { return b.header }

func (b *responseBuffer) WriteHeader(status int) {
	if b.status != 0 {
		return
	}
	b.status = status
	b.sent = b.header.Clone()
}

func (b *responseBuffer) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

func (b *responseBuffer) response(req *http.Request) *http.Response {
	b.WriteHeader(http.StatusOK)
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", b.status, http.StatusText(b.status)),
		StatusCode:    b.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        b.sent,
		Body:          io.NopCloser(bytes.NewReader(b.body.Bytes())),
		ContentLength: int64(b.body.Len()),
		Request:       req,
	}
}

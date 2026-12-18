package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed static/*
var staticFiles embed.FS

// staticHandler returns an http.Handler that serves embedded static files.
// Asset URLs carry no version, so cached copies are revalidated by content
// ETag on every use.
func staticHandler() http.Handler {
	sub, _ := fs.Sub(staticFiles, "static")
	etags := staticETags(sub)
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etag, ok := etags[r.URL.Path]; ok {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}

// staticETags hashes every file in fsys, keyed by its path within fsys.
func staticETags(fsys fs.FS) map[string]string {
	etags := make(map[string]string)
	_ = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		etags[path] = `"` + hex.EncodeToString(sum[:16]) + `"`
		return nil
	})
	return etags
}

// faviconHandler serves the embedded icon at /favicon.ico, the path
// browsers request by default, so it no longer 404s (#1006). The icon is
// an SVG; browsers accept it at the .ico path when the content type says so.
func faviconHandler() http.Handler {
	data, _ := staticFiles.ReadFile("static/favicon.svg")
	etag := ""
	if len(data) > 0 {
		sum := sha256.Sum256(data)
		etag = `"` + hex.EncodeToString(sum[:16]) + `"`
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-cache")
		if etag != "" {
			w.Header().Set("ETag", etag)
			if ifNoneMatchMatches(r.Header.Values("If-None-Match"), etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		_, _ = w.Write(data)
	})
}

// ifNoneMatchMatches reports whether any If-None-Match header value matches
// etag under the weak comparison of RFC 9110 §13.1.2: a list of entity-tags
// (weak validators included) or "*" for any current representation. Commas
// inside a quoted entity-tag do not separate list entries.
func ifNoneMatchMatches(values []string, etag string) bool {
	for _, value := range values {
		for _, entry := range splitEntityTagList(value) {
			entry = strings.TrimSpace(entry)
			if entry == "*" || strings.TrimPrefix(entry, "W/") == etag {
				return true
			}
		}
	}
	return false
}

func splitEntityTagList(value string) []string {
	var entries []string
	start, quoted := 0, false
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				entries = append(entries, value[start:i])
				start = i + 1
			}
		}
	}
	return append(entries, value[start:])
}

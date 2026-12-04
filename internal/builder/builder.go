// Package builder is how the proxy hands a build to an external builder.
//
// The proxy builds nothing. For a build requested through /api/builds it
// tells a Builder which file is wanted and where to upload it, and stores
// what arrives at that upload URL as a hosted file. See HTTPBuilder for the
// built-in adapter, which does this over a small HTTP/JSON contract or, with
// a body template, in the shape another system's API wants, so a build
// service of one's own or a CI system can be attached without the proxy
// knowing either.
package builder

import (
	"context"
	"time"
)

// Request describes one file a builder is asked for.
type Request struct {
	// ID identifies the build at the proxy.
	ID        string            `json:"id"`
	Ecosystem string            `json:"ecosystem"`
	Name      string            `json:"name"`
	Version   string            `json:"version"`
	Filename  string            `json:"filename"`
	Params    map[string]string `json:"params,omitempty"`

	// UploadURL takes one PUT with the built file until ExpiresAt. It is
	// signed for this build; the builder needs no token of the proxy's.
	UploadURL string `json:"upload_url"`
	// FailureURL takes a POST of {"error": "..."} when the build failed.
	FailureURL string    `json:"failure_url"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// Builder is the extension point for external builders.
type Builder interface {
	// Name identifies this builder in build requests and logs.
	Name() string

	// Build hands req to the builder and returns once the builder has
	// taken it; it does not wait for the build. An error means the builder
	// did not take the build, and the proxy fails it.
	Build(ctx context.Context, req Request) error
}

// Set holds the configured builders by name.
type Set map[string]Builder

// NewSet returns the set of builders. A later builder replaces an earlier
// one with the same name.
func NewSet(builders ...Builder) Set {
	s := make(Set, len(builders))
	for _, b := range builders {
		s[b.Name()] = b
	}
	return s
}

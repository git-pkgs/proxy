package config

import (
	"fmt"
	"net/url"
	"time"

	buildercheck "github.com/git-pkgs/proxy/internal/builder"
)

const defaultBuildingTimeout = "30m"

// BuildingConfig configures builds requested through /api/builds: the proxy
// asks an external builder for one hosted file and stores what the builder
// uploads. The proxy itself builds nothing.
type BuildingConfig struct {
	// Enabled registers the /api/builds endpoints. Off by default. It needs
	// hosted.enabled, since a built file is stored as a hosted file and
	// requesting a build takes the hosted token.
	Enabled bool `json:"enabled" yaml:"enabled"`

	// SigningKey signs the upload URL a builder gets. Required when Enabled.
	// Supports ${VAR_NAME} expansion.
	SigningKey string `json:"signing_key" yaml:"signing_key"`

	// UploadBaseURL is the address builders use to reach this proxy.
	// Defaults to base_url.
	UploadBaseURL string `json:"upload_base_url" yaml:"upload_base_url"`

	// Timeout is how long a builder has to upload the file, in Go duration
	// syntax. Default: "30m".
	Timeout string `json:"timeout" yaml:"timeout"`

	// Builders are the external build services.
	Builders []BuilderConfig `json:"builders" yaml:"builders"`

	timeout time.Duration
}

// BuilderConfig is one external build service.
type BuilderConfig struct {
	// Name is what a build request names the builder by.
	Name string `json:"name" yaml:"name"`

	// URL is the endpoint the proxy POSTs build requests to.
	URL string `json:"url" yaml:"url"`

	// Headers are sent with every build request, for authenticating to the
	// builder. Values support ${VAR_NAME} expansion.
	Headers map[string]string `json:"headers" yaml:"headers"`

	// Body is a template for the request body, for a builder whose API
	// wants another shape than the proxy's own JSON, such as a CI system's
	// "run this workflow with these inputs". Empty sends the build request
	// as JSON. See builder.ParseBody for what a template can use.
	Body string `json:"body" yaml:"body"`

	// ContentType is the request's Content-Type. Default: application/json.
	ContentType string `json:"content_type" yaml:"content_type"`
}

// SigningKeyExpanded returns SigningKey with ${VAR_NAME} references expanded.
func (b *BuildingConfig) SigningKeyExpanded() string {
	return expandEnv(b.SigningKey)
}

// TimeoutDuration returns the parsed Timeout. Validate must run first.
func (b *BuildingConfig) TimeoutDuration() time.Duration {
	return b.timeout
}

// HeadersExpanded returns Headers with ${VAR_NAME} references expanded.
func (b *BuilderConfig) HeadersExpanded() map[string]string {
	out := make(map[string]string, len(b.Headers))
	for k, v := range b.Headers {
		out[k] = expandEnv(v)
	}
	return out
}

// Validate checks the build settings, applying the default timeout if unset.
func (b *BuildingConfig) Validate(hostedEnabled bool) error {
	if b.Timeout == "" {
		b.Timeout = defaultBuildingTimeout
	}
	timeout, err := time.ParseDuration(b.Timeout)
	if err != nil || timeout <= 0 {
		return fmt.Errorf("invalid building.timeout %q: must be a positive duration such as \"30m\"", b.Timeout)
	}
	b.timeout = timeout

	if !b.Enabled {
		return nil
	}
	if !hostedEnabled {
		return fmt.Errorf("building.enabled needs hosted.enabled: a built file is stored as a hosted file")
	}
	if b.SigningKeyExpanded() == "" {
		return fmt.Errorf("building.signing_key is required when building.enabled is true")
	}
	if len(b.Builders) == 0 {
		return fmt.Errorf("building.builders is empty: building.enabled needs at least one builder")
	}
	seen := make(map[string]bool, len(b.Builders))
	for _, builder := range b.Builders {
		if builder.Name == "" {
			return fmt.Errorf("a building.builders entry has no name")
		}
		if seen[builder.Name] {
			return fmt.Errorf("building.builders names %q twice", builder.Name)
		}
		seen[builder.Name] = true
		u, err := url.Parse(builder.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("invalid building.builders url %q for %q: must be an http or https URL", builder.URL, builder.Name)
		}
		if builder.Body != "" {
			if err := buildercheck.CheckBody(builder.Body, builder.ContentType); err != nil {
				return fmt.Errorf("invalid building.builders body for %q: %w", builder.Name, err)
			}
		}
	}
	return nil
}

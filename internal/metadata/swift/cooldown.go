package swift

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/git-pkgs/cooldown"
)

// Ecosystem is the ecosystem cooldown is evaluated for.
const Ecosystem = "swift"

// CooldownPolicy evaluates version age at the caller's supplied time.
type CooldownPolicy interface {
	Enabled() bool
	Evaluate(ecosystem, packagePURL string, publishedAt, evaluatedAt time.Time) cooldown.Decision
}

// CooldownOptions supplies the policy and publish times for FilterReleases.
// EvaluatedAt is used as given; the transformation never reads the clock.
type CooldownOptions struct {
	Cooldown    CooldownPolicy
	EvaluatedAt time.Time
	// PublishTime returns a release's publish time, the zero time when the
	// upstream records none. It is called from the newest release back,
	// only as far as releases can be in cooldown, so a caller can look
	// times up lazily. An error ends the filter.
	PublishTime func(version string) (time.Time, error)
	// Exempt reports the releases cooldown lets through whatever their age
	// (cooldown.exempt). Their times are not read. Nil exempts none.
	Exempt func(version string) bool
	// OnWithheld is called synchronously for each release cooldown holds
	// back, with its publish time.
	OnWithheld func(version string, publishedAt time.Time)
}

// PublishedAt reads publishedAt from a release's metadata: the time the
// registry recorded the release, which the specification makes optional.
// It is the zero time when the upstream doesn't send it. The publisher's
// own metadata.originalPublicationTime is not used.
func PublishedAt(body []byte) (time.Time, error) {
	var metadata struct {
		PublishedAt string `json:"publishedAt"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		return time.Time{}, fmt.Errorf("parsing release metadata: %w", err)
	}
	if metadata.PublishedAt == "" {
		return time.Time{}, nil
	}
	published, err := time.Parse(time.RFC3339, metadata.PublishedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing publishedAt: %w", err)
	}
	return published, nil
}

// FilterReleases removes releases in cooldown from a package's release
// list and returns the versions it removed. A document without a releases
// object, and everything when no enabled policy is set, is returned
// unchanged.
//
// The list has no times, so releases are checked from the highest version
// down to the first stable release that is old enough. A prerelease that is
// old enough doesn't end the walk: one can linger above a stable line that
// still gets releases. A release without a time ends it: an upstream that
// doesn't record the newest release's time records none. Releases marked
// with a problem and versions that aren't semantic versions are left as
// they are.
func FilterReleases(packagePURL string, body []byte, o CooldownOptions) ([]byte, map[string]bool, error) {
	var metadata map[string]any
	if err := json.Unmarshal(body, &metadata); err != nil {
		return nil, nil, err
	}
	releases, ok := metadata["releases"].(map[string]any)
	if !ok || o.Cooldown == nil || !o.Cooldown.Enabled() {
		return body, nil, nil
	}

	removed := map[string]bool{}
	for _, r := range newestFirst(releases) {
		v := r.name
		if o.Exempt != nil && o.Exempt(v) {
			// Kept, and the walk goes on: an exempt release says nothing
			// about the age of the ones below it.
			continue
		}
		var published time.Time
		if o.PublishTime != nil {
			var err error
			if published, err = o.PublishTime(v); err != nil {
				return nil, nil, fmt.Errorf("reading time of %s: %w", v, err)
			}
		}
		if published.IsZero() {
			break
		}
		if o.Cooldown.Evaluate(Ecosystem, packagePURL, published, o.EvaluatedAt).Allowed {
			if r.version.Prerelease() != "" {
				continue
			}
			break
		}
		removed[v] = true
		if o.OnWithheld != nil {
			o.OnWithheld(v, published)
		}
	}
	if len(removed) == 0 {
		return body, nil, nil
	}
	for v := range removed {
		delete(releases, v)
	}
	filtered, err := json.Marshal(metadata)
	if err != nil {
		return nil, nil, err
	}
	return filtered, removed, nil
}

// release is a listed release and its parsed version.
type release struct {
	name    string
	version *semver.Version
}

// newestFirst returns the available releases whose versions are semantic
// versions, highest first.
func newestFirst(releases map[string]any) []release {
	var sorted []release
	for name, value := range releases {
		if entry, ok := value.(map[string]any); ok && entry["problem"] != nil {
			continue
		}
		if v, err := semver.StrictNewVersion(name); err == nil {
			sorted = append(sorted, release{name, v})
		}
	}
	slices.SortFunc(sorted, func(a, b release) int { return b.version.Compare(a.version) })
	return sorted
}

// WithoutLatestVersion drops the latest-version link from a release list's
// Link header value when it points at a removed release. The link is
// optional, and the release list itself still says which releases there
// are.
func WithoutLatestVersion(value string, removed map[string]bool) string {
	if value == "" || len(removed) == 0 {
		return value
	}
	var kept []string
	for _, link := range strings.Split(value, ",") {
		target, params, _ := strings.Cut(strings.TrimSpace(link), ";")
		if hasRel(params, "latest-version") && removed[linkedVersion(target)] {
			continue
		}
		kept = append(kept, strings.TrimSpace(link))
	}
	return strings.Join(kept, ", ")
}

// linkedVersion returns the release a Link target, <URL>, points at: the
// last path segment of the URL, without the .json the release document can
// also be requested with.
func linkedVersion(target string) string {
	parsed, err := url.Parse(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(target), "<"), ">"))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(path.Base(parsed.Path), ".json")
}

func hasRel(params, rel string) bool {
	for _, param := range strings.Split(params, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "rel") {
			continue
		}
		if slices.Contains(strings.Fields(strings.Trim(strings.TrimSpace(value), `"`)), rel) {
			return true
		}
	}
	return false
}

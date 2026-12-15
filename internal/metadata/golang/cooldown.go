package golang

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/git-pkgs/cooldown"
	"golang.org/x/sync/errgroup"
)

// Ecosystem is the ecosystem cooldown is evaluated for.
const Ecosystem = "golang"

// InfoFetchLimit bounds the PublishTime calls FilterList makes at once.
const InfoFetchLimit = 8

// CooldownPolicy evaluates version age at the caller's supplied time.
type CooldownPolicy interface {
	Enabled() bool
	Evaluate(ecosystem, packagePURL string, publishedAt, evaluatedAt time.Time) cooldown.Decision
}

// CooldownOptions supplies the policy and publish times for FilterList.
// EvaluatedAt is used as given; the transformation never reads the clock.
type CooldownOptions struct {
	Cooldown    CooldownPolicy
	EvaluatedAt time.Time
	// PublishTime returns a version's time, the zero time when the
	// upstream has none. It is called once for each listed version, up to
	// InfoFetchLimit at a time, so it must be safe to call concurrently.
	// An error ends the filter, and ctx is cancelled for the calls still
	// running.
	PublishTime func(ctx context.Context, version string) (time.Time, error)
	// Exempt reports the versions cooldown lets through whatever their age
	// (cooldown.exempt). Their times are not read. Nil exempts none.
	Exempt func(version string) bool
	// OnWithheld is called for each version cooldown holds back, with its
	// publish time, in list order after every time has been read.
	OnWithheld func(version string, publishedAt time.Time)
}

func (o CooldownOptions) enabled() bool {
	return o.Cooldown != nil && o.Cooldown.Enabled()
}

// allowed reports whether a version of packagePURL published at publishedAt
// is out of cooldown. A version without a time is, as is every version when
// no enabled policy is set.
func (o CooldownOptions) allowed(packagePURL string, publishedAt time.Time) bool {
	if publishedAt.IsZero() || !o.enabled() {
		return true
	}
	return o.Cooldown.Evaluate(Ecosystem, packagePURL, publishedAt, o.EvaluatedAt).Allowed
}

// FilterList returns the versions of an @v/list document that are out of
// cooldown, in its order. The list has no times, so each version's time is
// read through PublishTime; if one can't be read the filter fails rather
// than let the version through, as it does when PublishTime is nil. With no
// enabled policy every version is returned and no time is read.
func FilterList(ctx context.Context, packagePURL string, list []byte, o CooldownOptions) ([]string, error) {
	versions := ListVersions(list)
	if !o.enabled() {
		return versions, nil
	}
	if o.PublishTime == nil {
		return nil, errors.New("filtering go version list: no PublishTime to read version times with")
	}

	times := make([]time.Time, len(versions))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(InfoFetchLimit)
	for i, v := range versions {
		if o.Exempt != nil && o.Exempt(v) {
			continue // a version without a time is allowed
		}
		g.Go(func() error {
			published, err := o.PublishTime(gctx, v)
			if err != nil {
				return fmt.Errorf("reading time of %s: %w", v, err)
			}
			times[i] = published
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	allowed := versions[:0]
	for i, v := range versions {
		if o.allowed(packagePURL, times[i]) {
			allowed = append(allowed, v)
		} else if o.OnWithheld != nil {
			o.OnWithheld(v, times[i])
		}
	}
	return allowed, nil
}

package handler

import "time"

// By default cooldown lets through a version whose publish time the upstream
// doesn't give. An upstream that drops publish times, such as another caching
// proxy, would then turn cooldown off without anyone noticing, so
// HoldUnknownPublishTime treats such a version as in cooldown instead. The
// decision is the policy's (see recordingCooldown): a handler passes the zero
// time for a version it found no time for.

// unknownTimeEcosystems are the ecosystems whose handlers hold back versions
// without a publish time when HoldUnknownPublishTime is set. The others let
// them through either way.
var unknownTimeEcosystems = map[string]bool{
	"golang": true, "maven": true, "npm": true, "pypi": true,
}

// holdsUnknownTime reports whether cooldown holds back a version of
// packagePURL whose publish time is unknown: HoldUnknownPublishTime is set,
// the ecosystem supports it, and the package isn't exempt from cooldown.
func (p *Proxy) holdsUnknownTime(ecosystem, packagePURL string) bool {
	return p.HoldUnknownPublishTime && p.Cooldown != nil && unknownTimeEcosystems[ecosystem] &&
		p.Cooldown.For(ecosystem, packagePURL) > 0
}

// unknownTimeHeld reports whether cooldown holds back a version of the
// package whose publish time couldn't be found.
func (p *Proxy) unknownTimeHeld(ecosystem, name string) bool {
	policy := p.cooldown()
	return policy != nil && !policy.IsAllowed(ecosystem, canonicalPackagePURL(ecosystem, name), time.Time{})
}

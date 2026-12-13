package handler

import "github.com/git-pkgs/proxy/internal/packageurl"

// cooldownExempt reports whether cooldown.exempt names a version of the
// package, so cooldown lets it through whatever its age. name is in the
// form CooldownPackagePURL takes for ecosystem, as for cooldown.
func (p *Proxy) cooldownExempt(ecosystem, name, version string) bool {
	if p.CooldownExempt.Empty() || version == "" {
		return false
	}
	return p.cooldownExemptPURL(packageurl.WithVersionString(CooldownPackagePURL(ecosystem, name), version))
}

// cooldownExemptPURL is cooldownExempt for a versioned PURL the caller
// built. A version the denylist names is never exempt: an exemption lifts
// cooldown only, so the version stays withheld by cooldown wherever a path
// doesn't check the denylist itself.
func (p *Proxy) cooldownExemptPURL(versionPURL string) bool {
	if p.CooldownExempt.Empty() || versionPURL == "" || !p.CooldownExempt.Denied(versionPURL) {
		return false
	}
	return p.Denylist.Empty() || !p.Denylist.Denied(versionPURL)
}

// cooldownExemption returns cooldownExempt for ecosystem, or nil when
// nothing is exempt, so a metadata filter asks only when there is something
// to find.
func (p *Proxy) cooldownExemption(ecosystem string) func(name, version string) bool {
	if p.CooldownExempt.Empty() {
		return nil
	}
	return func(name, version string) bool {
		return p.cooldownExempt(ecosystem, name, version)
	}
}

// packageExemption is cooldownExemption for the versions of one package.
func (p *Proxy) packageExemption(ecosystem, name string) func(version string) bool {
	exempt := p.cooldownExemption(ecosystem)
	if exempt == nil {
		return nil
	}
	return func(version string) bool { return exempt(name, version) }
}

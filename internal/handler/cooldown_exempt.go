package handler

// Versions in cooldown.exempt are let through cooldown whatever their age,
// such as a release that fixes a vulnerability. Only cooldown is lifted: the
// denylist still applies to them. Every check that withholds a version for
// its age asks cooldownExempt first, or is given cooldownExemption's func.

// cooldownExempt reports whether cooldown.exempt names a version of the
// package. name is in the form canonicalVersionPURL takes for ecosystem, as
// for the denylist.
func (p *Proxy) cooldownExempt(ecosystem, name, version string) bool {
	if p.CooldownExempt.Empty() || version == "" {
		return false
	}
	return p.CooldownExempt.Denied(canonicalVersionPURL(ecosystem, name, version))
}

// cooldownExemptPURL is cooldownExempt for a versioned PURL the caller built,
// for ecosystems whose PURLs canonicalVersionPURL doesn't make, such as
// Swift's.
func (p *Proxy) cooldownExemptPURL(versionPURL string) bool {
	return !p.CooldownExempt.Empty() && p.CooldownExempt.Denied(versionPURL)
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

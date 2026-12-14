package handler

import "fmt"

// DeniedError is ErrVersionDenied for a version the denylist names, with the
// reason its entry gives, if any, so a client that is refused learns why
// without asking the operator.
type DeniedError struct {
	PURL   string
	Reason string
}

func (e *DeniedError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("%s: %s", ErrVersionDenied, e.PURL)
	}
	return fmt.Sprintf("%s: %s (reason: %s)", ErrVersionDenied, e.PURL, e.Reason)
}

func (e *DeniedError) Unwrap() error { return ErrVersionDenied }

func (p *Proxy) versionDenied(ecosystem, name, version string) bool {
	if p.Denylist.Empty() {
		return false
	}
	return p.Denylist.Denied(canonicalVersionPURL(ecosystem, name, version))
}

// denial returns a DeniedError for versionPURL when the denylist names it,
// and nil otherwise.
func (p *Proxy) denial(versionPURL string) error {
	return p.denialAs(versionPURL, versionPURL)
}

// versionDenial is denial for the canonical PURL of an ecosystem's version.
func (p *Proxy) versionDenial(ecosystem, name, version string) error {
	return p.denial(canonicalVersionPURL(ecosystem, name, version))
}

// denialAs returns a DeniedError naming reported when the denylist names
// any of checked, and nil otherwise. Callers that check a version under more
// than one PURL report the one their other errors name.
func (p *Proxy) denialAs(reported string, checked ...string) error {
	for _, versionPURL := range checked {
		if reason, denied := p.Denylist.Reason(versionPURL); denied {
			return &DeniedError{PURL: reported, Reason: reason}
		}
	}
	return nil
}

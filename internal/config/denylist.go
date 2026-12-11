package config

import (
	"encoding/json"

	"github.com/git-pkgs/proxy/internal/denylist"
	"gopkg.in/yaml.v3"
)

// DenylistConfig identifies package versions that must not be served.
type DenylistConfig struct {
	Packages []DenylistEntry `json:"packages" yaml:"packages"`
}

// DenylistEntry is a denied version as a PURL, or with Vers a VERS range of
// the versions of a package PURL, and optionally the reason it is denied,
// such as an advisory ID or a link. Clients refused the version are shown
// the reason.
type DenylistEntry struct {
	PURL   string `json:"purl" yaml:"purl"`
	Vers   string `json:"vers,omitempty" yaml:"vers,omitempty"`
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`
}

// UnmarshalYAML accepts a bare PURL as well as the object form.
func (e *DenylistEntry) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return node.Decode(&e.PURL)
	}
	type plain DenylistEntry
	return node.Decode((*plain)(e))
}

// UnmarshalJSON accepts a bare PURL as well as the object form.
func (e *DenylistEntry) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &e.PURL); err == nil {
		return nil
	}
	type plain DenylistEntry
	return json.Unmarshal(data, (*plain)(e))
}

// Entries returns the configured entries in the denylist package's form.
func (c DenylistConfig) Entries() []denylist.Entry {
	if len(c.Packages) == 0 {
		return nil
	}
	entries := make([]denylist.Entry, len(c.Packages))
	for i, p := range c.Packages {
		entries[i] = denylist.Entry{PURL: p.PURL, Vers: p.Vers, Reason: p.Reason}
	}
	return entries
}

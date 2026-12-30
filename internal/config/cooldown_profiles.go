package config

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/git-pkgs/cooldown"
	"github.com/git-pkgs/purl"
)

var cooldownProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Policy builds the policy for this URL's cooldown settings.
func (c *CooldownConfig) Policy() (*cooldown.Policy, error) {
	patterns, err := c.NormalizedPackagePatterns()
	if err != nil {
		return nil, err
	}
	return cooldown.NewPolicy(&cooldown.Config{
		Default: c.Default, Ecosystems: c.Ecosystems, Packages: c.NormalizedPackages(),
	}, patterns)
}

// The cooldown library reads an unparsable duration as 0, which disables cooldown.
func (c *CooldownConfig) validateTopLevelDurations() error {
	if err := errors.Join(c.overrideErrors()...); err != nil {
		return fmt.Errorf("cooldown: %w", err)
	}
	return nil
}

// versionedPackageKeys reports cooldown.packages keys that name a version.
// Overrides are looked up by package, so such a key would never match.
func (c *CooldownConfig) versionedPackageKeys() []error {
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(c.Packages)) {
		if p, err := purl.Parse(key); err == nil && p.Version != "" {
			errs = append(errs, fmt.Errorf("invalid packages.%s: overrides apply to every version of a package; list single versions in cooldown.exempt", key))
		}
	}
	return errs
}

// ValidateProfiles checks names and policies before they become routes.
func (c *CooldownConfig) ValidateProfiles() error {
	for _, name := range slices.Sorted(maps.Keys(c.Profiles)) {
		profile := c.Profiles[name]
		if !cooldownProfileName.MatchString(name) {
			return fmt.Errorf("invalid cooldown profile name %q: use lowercase letters, digits, hyphens or underscores", name)
		}
		if len(profile.Profiles) > 0 {
			return fmt.Errorf("cooldown.profiles.%s cannot contain profiles", name)
		}
		if len(profile.Exempt) > 0 {
			return fmt.Errorf("cooldown.profiles.%s.exempt: set exemptions in cooldown.exempt, which applies to every profile", name)
		}
		if err := profile.validateProfileDurations(); err != nil {
			return fmt.Errorf("cooldown.profiles.%s: %w", name, err)
		}
		if _, err := profile.Policy(); err != nil {
			return fmt.Errorf("cooldown.profiles.%s: %w", name, err)
		}
	}
	return nil
}

func (c *CooldownConfig) validateProfileDurations() error {
	if errs := c.overrideErrors(); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// overrideErrors reports versioned package keys and durations that don't
// parse or are negative.
func (c *CooldownConfig) overrideErrors() []error {
	errs := c.versionedPackageKeys()
	values := map[string]string{"default": c.Default}
	for group, overrides := range map[string]map[string]string{
		"ecosystems": c.Ecosystems, "packages": c.Packages, "package_patterns": c.PackagePatterns,
	} {
		for key, value := range overrides {
			values[group+"."+key] = value
		}
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
		if key == "default" && value == "" {
			continue
		}
		duration, err := cooldown.ParseDuration(value)
		if err != nil {
			errs = append(errs, fmt.Errorf("invalid %s: %w", key, err))
		} else if duration < 0 {
			errs = append(errs, fmt.Errorf("invalid %s: duration must be non-negative", key))
		}
	}
	return errs
}

// Reload keeps routes mounted at startup, including profiles omitted by next.
func (c CooldownConfig) Reload(next CooldownConfig) CooldownConfig {
	profiles := maps.Clone(c.Profiles)
	for name := range profiles {
		if cfg, ok := next.Profiles[name]; ok {
			profiles[name] = cfg
		}
	}
	next.Profiles = profiles
	return next
}

func (c CooldownConfig) SamePolicy(other CooldownConfig) bool {
	return c.Default == other.Default && maps.Equal(c.Ecosystems, other.Ecosystems) &&
		maps.Equal(c.Packages, other.Packages) && maps.Equal(c.PackagePatterns, other.PackagePatterns) &&
		maps.EqualFunc(c.Profiles, other.Profiles, CooldownConfig.SamePolicy)
}

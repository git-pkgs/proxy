package mirror

import (
	"context"
	"fmt"
	"strings"

	"github.com/git-pkgs/proxy/internal/packageurl"
	"github.com/git-pkgs/purl"
	"github.com/git-pkgs/registries"
	"github.com/git-pkgs/sbom"
)

// PackageVersion identifies a specific package version to mirror.
type PackageVersion struct {
	Ecosystem string
	Name      string
	Version   string
	// Namespace is the PURL namespace of apk and deb packages, which Name
	// leaves out. It picks the upstream.apk repository, or the Debian
	// archive.
	Namespace string
	// Qualifiers are the PURL qualifiers. Images use repository_url, tag and
	// arch; PyPI uses file_name, and conda subdir, build and type, to select
	// which files of the version are mirrored. Julia uses uuid to identify
	// the package.
	Qualifiers map[string]string
	// Platforms limit which platforms of an image index are mirrored.
	Platforms []string
	// Repository is the named repository of upstream.repositories the item
	// is mirrored from; empty for the default upstreams.
	Repository string
	// variants, when set, limit the files of a version that are mirrored to
	// those of these variants (see fileEcosystem.variants).
	variants map[string]bool
	// release holds the file metadata already read while selecting this version.
	release *registries.Version
	// fileURL, when set, is the one file to mirror, cached as cacheFilename
	// and checked against digest when there is one. A refresh finds it in
	// a repository index.
	fileURL, cacheFilename, digest string
	// listedOnly marks a git repository named by a package URL other than
	// pkg:git, which is mirrored only when an upstream.git repos list names
	// it.
	listedOnly bool
}

func (pv PackageVersion) String() string {
	if pv.Repository != "" {
		return fmt.Sprintf("pkg:%s/%s@%s from repository %s", pv.Ecosystem, pv.Name, pv.Version, pv.Repository)
	}
	return fmt.Sprintf("pkg:%s/%s@%s", pv.Ecosystem, pv.Name, pv.Version)
}

// Source produces PackageVersion items for mirroring.
type Source interface {
	Enumerate(ctx context.Context, fn func(PackageVersion) error) error
}

// PURLSource yields packages from PURL strings.
// Versioned PURLs produce a single item. Unversioned PURLs produce one item
// per version Versions lists, or only the newest with Latest.
type PURLSource struct {
	PURLs []string
	// Versions lists the versions of unversioned PURLs. Nil lists them from
	// the public registries.
	Versions VersionLister
	// Latest mirrors only the newest version of unversioned PURLs.
	Latest bool
	// Platforms limit which platforms of container images are mirrored.
	Platforms []string
	// Disabled reports whether disabled_ecosystems turns off an ecosystem.
	// Its unversioned PURLs aren't listed from the upstream: each yields
	// one item, which Mirror refuses.
	Disabled func(ecosystem string) bool
	// Repository is the named repository every item is mirrored from, and
	// Versions lists from. Unversioned PURLs of an ecosystem it can't be
	// mirrored in aren't listed: each yields one item, which Mirror refuses.
	Repository string
}

func (s *PURLSource) Enumerate(ctx context.Context, fn func(PackageVersion) error) error {
	versions := s.Versions
	if versions == nil {
		versions = RegistryVersions{}
	}
	if s.Repository != "" {
		emit := fn
		fn = func(pv PackageVersion) error {
			pv.Repository = s.Repository
			return emit(pv)
		}
	}

	for _, purlStr := range s.PURLs {
		p, err := purl.Parse(purlStr)
		if err != nil {
			return fmt.Errorf("parsing PURL %q: %w", purlStr, err)
		}
		if err := s.enumeratePURL(ctx, versions, p, fn); err != nil {
			return err
		}
	}
	return nil
}

// enumeratePURL calls fn for each item p names.
func (s *PURLSource) enumeratePURL(ctx context.Context, versions VersionLister, p *purl.PURL, fn func(PackageVersion) error) error {
	if location, version, ok := forgeGitRepository(p); ok {
		return fn(PackageVersion{Ecosystem: "git", Name: location, Version: version, listedOnly: true})
	}

	ecosystem, name, qualifiers := mirrorTarget(p)
	var namespace string
	if ecosystem == "alpine" || ecosystem == "deb" {
		namespace = p.Namespace
	}

	// Images are never expanded to all tags, and conda packages without
	// a channel aren't listed; both fail when they are mirrored. A Git
	// repository without a commit is mirrored as a whole.
	if p.Version != "" || isImageEcosystem(ecosystem) || ecosystem == "git" || (ecosystem == "conda" && !strings.Contains(name, "/")) {
		pv := PackageVersion{Ecosystem: ecosystem, Name: name, Version: p.Version, Namespace: namespace, Qualifiers: qualifiers}
		if isImageEcosystem(ecosystem) {
			pv.Qualifiers = p.Qualifiers.Map()
		}
		if takesPlatforms(ecosystem) {
			pv.Platforms = s.Platforms
		}
		return fn(pv)
	}

	// A turned-off ecosystem's upstream isn't asked for versions, nor a
	// repository for an ecosystem it isn't mirrored in; the one unversioned
	// item fails in Mirror.
	if (s.Disabled != nil && s.Disabled(ecosystem)) || (s.Repository != "" && ecosystem != repositoryEcosystem) {
		return fn(PackageVersion{Ecosystem: ecosystem, Name: name, Namespace: namespace, Qualifiers: qualifiers})
	}

	// Unversioned: enumerate all versions, or the newest
	_, hasFiles := fileEcosystems[ecosystem]
	if lister, ok := versions.(ReleaseLister); ok && !s.Latest && (hasFiles || ecosystem == "composer") {
		releases, err := lister.ListReleases(ctx, ecosystem, name)
		if err != nil {
			return fmt.Errorf("fetching versions for %s/%s: %w", ecosystem, name, err)
		}
		for i := range releases {
			pv := PackageVersion{Ecosystem: ecosystem, Name: name, Version: releases[i].Number, Qualifiers: qualifiers, release: &releases[i]}
			if err := fn(pv); err != nil {
				return err
			}
		}
		return nil
	}
	listed, err := s.listVersions(ctx, versions, ecosystem, name)
	if err != nil {
		return fmt.Errorf("fetching versions for %s/%s: %w", ecosystem, name, err)
	}
	for _, v := range listed {
		pv := PackageVersion{Ecosystem: ecosystem, Name: name, Version: v, Namespace: namespace, Qualifiers: qualifiers}
		if takesPlatforms(ecosystem) {
			pv.Platforms = s.Platforms
		}
		if err := fn(pv); err != nil {
			return err
		}
	}
	return nil
}

func (s *PURLSource) listVersions(ctx context.Context, versions VersionLister, ecosystem, name string) ([]string, error) {
	if !s.Latest {
		return versions.ListVersions(ctx, ecosystem, name)
	}
	var latest string
	if finder, ok := versions.(LatestFinder); ok {
		v, err := finder.LatestVersion(ctx, ecosystem, name)
		if err != nil {
			return nil, err
		}
		latest = v
	} else {
		listed, err := versions.ListVersions(ctx, ecosystem, name)
		if err != nil {
			return nil, err
		}
		all := make([]registries.Version, len(listed))
		for i, v := range listed {
			all[i] = registries.Version{Number: v}
		}
		if v := registries.SelectLatestVersion(all, purl.EcosystemToPURLType(ecosystem), ""); v != nil {
			latest = v.Number
		}
	}
	if latest == "" {
		return nil, nil
	}
	return []string{latest}, nil
}

// mirrorTarget returns the ecosystem, name and file qualifiers a PURL is
// mirrored under.
func mirrorTarget(p *purl.PURL) (ecosystem, name string, qualifiers map[string]string) {
	ecosystem, name = packageurl.HandlerPackage(p)
	qualifiers = fileQualifiers(ecosystem, p.Qualifiers.Map())
	switch ecosystem {
	case "julia":
		qualifiers = map[string]string{"uuid": p.Qualifier("uuid")}
	case "alpine":
		qualifiers = map[string]string{"arch": p.Qualifier("arch"), "distro": p.Qualifier("distro")}
	case "rpm", "deb":
		qualifiers = map[string]string{"arch": p.Qualifier("arch"), "distro": p.Qualifier("distro"), "epoch": p.Qualifier("epoch")}
	}
	return ecosystem, name, qualifiers
}

// SBOMSource extracts package versions from CycloneDX or SPDX SBOM data.
type SBOMSource struct {
	Data []byte
	Name string
	// Versions lists the versions of unversioned PURLs. Nil lists them from
	// the public registries.
	Versions VersionLister
	// Latest mirrors only the newest version of unversioned PURLs.
	Latest bool
	// Platforms limit which platforms of container images are mirrored.
	Platforms []string
	// Disabled reports whether disabled_ecosystems turns off an ecosystem.
	// Its unversioned PURLs aren't listed from the upstream: each yields
	// one item, which Mirror refuses.
	Disabled func(ecosystem string) bool
	// Repository is the named repository the packages are mirrored from.
	Repository string
}

func (s *SBOMSource) Enumerate(ctx context.Context, fn func(PackageVersion) error) error {
	purls, err := s.extractPURLs()
	if err != nil {
		if s.Name != "" {
			return fmt.Errorf("parsing SBOM %s: %w", s.Name, err)
		}
		return fmt.Errorf("parsing SBOM: %w", err)
	}

	inner := &PURLSource{PURLs: purls, Versions: s.Versions, Latest: s.Latest, Platforms: s.Platforms, Disabled: s.Disabled, Repository: s.Repository}
	return inner.Enumerate(ctx, fn)
}

func (s *SBOMSource) extractPURLs() ([]string, error) {
	doc, err := sbom.Parse(s.Data)
	if err != nil {
		return nil, err
	}
	var purls []string
	// A package listed more than once is mirrored once.
	seen := make(map[string]bool)
	for _, p := range doc.Packages {
		for _, ref := range p.ExternalRefs {
			if ref.Type != "purl" || ref.Locator == "" {
				continue
			}
			locator := ref.Locator
			if p.Version != "" {
				parsed, err := purl.Parse(locator)
				if err != nil {
					return nil, fmt.Errorf("parsing PURL %q: %w", locator, err)
				}
				if parsed.Version == "" {
					locator = parsed.WithVersion(p.Version).String()
				}
			}
			if seen[locator] {
				continue
			}
			seen[locator] = true
			purls = append(purls, locator)
		}
	}
	if len(purls) == 0 {
		return nil, fmt.Errorf("SBOM contains no package URLs")
	}
	return purls, nil
}

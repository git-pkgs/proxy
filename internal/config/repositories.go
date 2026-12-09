package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// RepositoryUpstreams are the upstreams of a named repository in
// upstream.repositories, by the key upstream itself takes for them, such as
// cargo and cargo_download.
//
// upstream.repositories is meant to become the one shape for named
// upstreams: the maps that name upstreams today (debian_repositories,
// maven_repositories, apk, helm, ...) can move into it as entries for their
// ecosystem. For now an entry serves only the ecosystems in
// RepositoryEcosystems.
type RepositoryUpstreams map[string]string

// RepositoryEcosystem is an ecosystem a named repository can serve: the key
// of its metadata upstream, and of its download upstream.
type RepositoryEcosystem struct {
	Key, DownloadKey string
}

// RepositoryEcosystems are the ecosystems upstream.repositories serves. A
// repository names both upstreams of an ecosystem: the defaults point at the
// public registry, which a named repository is there to stand beside.
var RepositoryEcosystems = []RepositoryEcosystem{
	{Key: "cargo", DownloadKey: "cargo_download"},
	{Key: "pypi", DownloadKey: "pypi_download"},
}

// repositoryName is what a repository name can be. It is a path segment
// under /repo/ and part of cache keys, so it is kept plain.
var repositoryName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (u *UpstreamConfig) validateRepositories() error {
	known := map[string]bool{}
	var keys []string
	for _, eco := range RepositoryEcosystems {
		known[eco.Key], known[eco.DownloadKey] = true, true
		keys = append(keys, eco.Key, eco.DownloadKey)
	}
	for _, name := range slices.Sorted(maps.Keys(u.Repositories)) {
		repo := u.Repositories[name]
		field := "upstream.repositories." + name
		if !repositoryName.MatchString(name) {
			return fmt.Errorf("invalid upstream.repositories name %q: use lowercase letters, digits, hyphens or underscores", name)
		}
		if len(repo) == 0 {
			return fmt.Errorf("%s names no upstream", field)
		}
		for _, key := range slices.Sorted(maps.Keys(repo)) {
			if !known[key] {
				return fmt.Errorf("%s.%s: named repositories serve only %s so far", field, key, strings.Join(keys, ", "))
			}
			if err := validateAbsoluteURL(field+"."+key, repo[key]); err != nil {
				return err
			}
		}
		for _, eco := range RepositoryEcosystems {
			_, hasIndex := repo[eco.Key]
			_, hasDownload := repo[eco.DownloadKey]
			if hasIndex != hasDownload {
				return fmt.Errorf("%s: set both %s and %s", field, eco.Key, eco.DownloadKey)
			}
		}
	}
	return nil
}

package config

import (
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// RepositoryUpstreams are the upstreams of a named repository in
// upstream.repositories. Each key is the one upstream itself takes for the
// ecosystem, such as cargo and cargo_download, or names the map of upstream
// it stands in for, such as maven for upstream.maven_repositories.
type RepositoryUpstreams struct {
	// URLs are the upstream URLs by key.
	URLs map[string]string
	// OCIMirrors, GenericArtifacts, GenericPaths and Git are the
	// repository's upstream.oci_mirrors, upstream.generic_artifacts,
	// upstream.generic_paths and upstream.git entries.
	OCIMirrors       []string
	GenericArtifacts []string
	GenericPaths     []string
	Git              *GitUpstream
}

// RepositoryEcosystem is an ecosystem a named repository serves at
// /repo/{name}/: the key of its metadata upstream, and of its download
// upstream.
type RepositoryEcosystem struct {
	Key, DownloadKey string
}

// RepositoryEcosystems are the ecosystems upstream.repositories serves at
// /repo/{name}/. A repository names both upstreams of an ecosystem: the
// defaults point at the public registry, which a named repository is there
// to stand beside.
var RepositoryEcosystems = []RepositoryEcosystem{
	{Key: "cargo", DownloadKey: "cargo_download"},
	{Key: "pypi", DownloadKey: "pypi_download"},
}

// repositoryMap is a named map of upstream that an entry's key stands in
// for. Its ecosystem serves the entry where it serves the map's, and checks
// the name by the map's rules.
type repositoryMap struct {
	key, field string
	urls       func(*UpstreamConfig) *map[string]string
}

var repositoryMaps = []repositoryMap{
	{"apk", "upstream.apk", func(u *UpstreamConfig) *map[string]string { return &u.APK }},
	{"arch", "upstream.arch", func(u *UpstreamConfig) *map[string]string { return &u.Arch }},
	{"debian", "upstream.debian_repositories", func(u *UpstreamConfig) *map[string]string { return &u.DebianRepositories }},
	{"freebsd", "upstream.freebsd", func(u *UpstreamConfig) *map[string]string { return &u.FreeBSD }},
	{"generic", "upstream.generic", func(u *UpstreamConfig) *map[string]string { return &u.Generic }},
	{"helm", "upstream.helm", func(u *UpstreamConfig) *map[string]string { return &u.Helm }},
	{"maven", "upstream.maven_repositories", func(u *UpstreamConfig) *map[string]string { return &u.MavenRepositories }},
	{"oci", "upstream.oci", func(u *UpstreamConfig) *map[string]string { return &u.OCI }},
}

// repositoryList is a key of an entry that takes a list, and the map of
// upstream it stands in for.
type repositoryList struct {
	key, field string
	list       func(*RepositoryUpstreams) *[]string
	lists      func(*UpstreamConfig) *map[string][]string
}

var repositoryLists = []repositoryList{
	{"generic_artifacts", "upstream.generic_artifacts",
		func(r *RepositoryUpstreams) *[]string { return &r.GenericArtifacts },
		func(u *UpstreamConfig) *map[string][]string { return &u.GenericArtifacts }},
	{"generic_paths", "upstream.generic_paths",
		func(r *RepositoryUpstreams) *[]string { return &r.GenericPaths },
		func(u *UpstreamConfig) *map[string][]string { return &u.GenericPaths }},
	{"oci_mirrors", "upstream.oci_mirrors",
		func(r *RepositoryUpstreams) *[]string { return &r.OCIMirrors },
		func(u *UpstreamConfig) *map[string][]string { return &u.OCIMirrors }},
}

// repositoryGitKey is the key that stands in for upstream.git.
const repositoryGitKey = "git"

// repositoryName is what the name of a repository served at /repo/{name}/
// can be. It is a path segment there and part of cache keys, so it is kept
// plain.
var repositoryName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// UnmarshalYAML reads a list for the list keys, a URL or an object for git,
// and a URL for every other key.
func (r *RepositoryUpstreams) UnmarshalYAML(node *yaml.Node) error {
	var raw map[string]yaml.Node
	if err := node.Decode(&raw); err != nil {
		return err
	}
	return readRepository(r, raw, func(value yaml.Node, into any) error { return value.Decode(into) })
}

// UnmarshalJSON reads an entry as UnmarshalYAML does.
func (r *RepositoryUpstreams) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	return readRepository(r, raw, func(value json.RawMessage, into any) error {
		if git, ok := into.(*GitUpstream); ok && strings.HasPrefix(string(value), `"`) {
			return json.Unmarshal(value, &git.URL)
		}
		return json.Unmarshal(value, into)
	})
}

func readRepository[V any](r *RepositoryUpstreams, raw map[string]V, decode func(V, any) error) error {
	*r = RepositoryUpstreams{}
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		var err error
		if l, ok := findRepositoryList(key); ok {
			err = decode(raw[key], l.list(r))
		} else if key == repositoryGitKey {
			r.Git = &GitUpstream{}
			err = decode(raw[key], r.Git)
		} else {
			var value string
			if err = decode(raw[key], &value); err == nil {
				if r.URLs == nil {
					r.URLs = make(map[string]string)
				}
				r.URLs[key] = value
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}
	return nil
}

func findRepositoryList(key string) (repositoryList, bool) {
	i := slices.IndexFunc(repositoryLists, func(l repositoryList) bool { return l.key == key })
	if i < 0 {
		return repositoryList{}, false
	}
	return repositoryLists[i], true
}

// MarshalJSON writes the entry with the keys it is read with.
func (r RepositoryUpstreams) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(r.URLs))
	for key, value := range r.URLs {
		out[key] = value
	}
	for _, l := range repositoryLists {
		if list := *l.list(&r); list != nil {
			out[l.key] = list
		}
	}
	if r.Git != nil {
		out[repositoryGitKey] = r.Git
	}
	return json.Marshal(out)
}

// Has reports whether the entry sets key.
func (r RepositoryUpstreams) Has(key string) bool {
	if _, ok := r.URLs[key]; ok {
		return true
	}
	if l, ok := findRepositoryList(key); ok {
		return *l.list(&r) != nil
	}
	return key == repositoryGitKey && r.Git != nil
}

// applyRepositories adds the entries of upstream.repositories to the maps
// their keys stand in for, which the ecosystems are served from. The first
// call notes the maps that hold entries of their own, for Warnings.
func (u *UpstreamConfig) applyRepositories() error {
	if !u.repositoriesApplied {
		u.repositoriesApplied = true
		u.standaloneMaps = u.mapsBesideRepositories()
	}
	for _, name := range slices.Sorted(maps.Keys(u.Repositories)) {
		repo := u.Repositories[name]
		for _, m := range repositoryMaps {
			if value, ok := repo.URLs[m.key]; ok {
				if err := addRepositoryEntry(m.urls(u), m.field, name, m.key, value); err != nil {
					return err
				}
			}
		}
		for _, l := range repositoryLists {
			if list := *l.list(&repo); list != nil {
				if err := addRepositoryEntry(l.lists(u), l.field, name, l.key, list); err != nil {
					return err
				}
			}
		}
		if repo.Git != nil {
			if err := addRepositoryEntry(&u.Git, "upstream.git", name, repositoryGitKey, *repo.Git); err != nil {
				return err
			}
		}
	}
	return nil
}

// addRepositoryEntry sets the map's entry name to value; an equal entry is
// one an earlier call added.
func addRepositoryEntry[V any](entries *map[string]V, field, name, key string, value V) error {
	if *entries == nil {
		*entries = make(map[string]V)
	}
	if existing, ok := (*entries)[name]; ok && !reflect.DeepEqual(existing, value) {
		return fmt.Errorf("%s.%s and upstream.repositories.%s.%s are both set: keep the second", field, name, name, key)
	}
	(*entries)[name] = value
	return nil
}

// mapsBesideRepositories returns the maps holding an entry that
// upstream.repositories doesn't.
func (u *UpstreamConfig) mapsBesideRepositories() []string {
	var fields []string
	for _, m := range repositoryMaps {
		if u.holdsOwnEntry(maps.Keys(*m.urls(u)), m.key) {
			fields = append(fields, m.field)
		}
	}
	for _, l := range repositoryLists {
		if u.holdsOwnEntry(maps.Keys(*l.lists(u)), l.key) {
			fields = append(fields, l.field)
		}
	}
	if u.holdsOwnEntry(maps.Keys(u.Git), repositoryGitKey) {
		fields = append(fields, "upstream.git")
	}
	return fields
}

func (u *UpstreamConfig) holdsOwnEntry(names iter.Seq[string], key string) bool {
	for name := range names {
		if !u.Repositories[name].Has(key) {
			return true
		}
	}
	return false
}

// repositoryWarnings returns a warning for each map whose entries can move
// into upstream.repositories.
func (u *UpstreamConfig) repositoryWarnings() []string {
	var warnings []string
	for _, field := range u.standaloneMaps {
		key := strings.TrimPrefix(field, "upstream.")
		for _, m := range repositoryMaps {
			if m.field == field {
				key = m.key
			}
		}
		warnings = append(warnings, fmt.Sprintf("%s can move into upstream.repositories: give each entry as upstream.repositories.{name}.%s", field, key))
	}
	return warnings
}

func (u *UpstreamConfig) validateRepositories() error {
	known := map[string]bool{repositoryGitKey: true}
	for _, eco := range RepositoryEcosystems {
		known[eco.Key], known[eco.DownloadKey] = true, true
	}
	for _, m := range repositoryMaps {
		known[m.key] = true
	}
	for _, l := range repositoryLists {
		known[l.key] = true
	}
	for _, name := range slices.Sorted(maps.Keys(u.Repositories)) {
		repo := u.Repositories[name]
		field := "upstream.repositories." + name
		if len(repo.URLs) == 0 && repo.Git == nil && repo.OCIMirrors == nil && repo.GenericArtifacts == nil && repo.GenericPaths == nil {
			return fmt.Errorf("%s names no upstream", field)
		}
		for _, key := range slices.Sorted(maps.Keys(repo.URLs)) {
			if !known[key] {
				return fmt.Errorf("%s.%s: unknown key, use one of %s", field, key, strings.Join(slices.Sorted(maps.Keys(known)), ", "))
			}
			if err := validateAbsoluteURL(field+"."+key, repo.URLs[key]); err != nil {
				return err
			}
		}
		servedAtRepo := false
		for _, eco := range RepositoryEcosystems {
			_, hasIndex := repo.URLs[eco.Key]
			_, hasDownload := repo.URLs[eco.DownloadKey]
			if hasIndex != hasDownload {
				return fmt.Errorf("%s: set both %s and %s", field, eco.Key, eco.DownloadKey)
			}
			servedAtRepo = servedAtRepo || hasIndex
		}
		if servedAtRepo && !repositoryName.MatchString(name) {
			return fmt.Errorf("invalid upstream.repositories name %q: an entry served at /repo/{name}/ takes lowercase letters, digits, hyphens or underscores", name)
		}
	}
	return nil
}

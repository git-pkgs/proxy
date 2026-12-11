package npm

import "github.com/Masterminds/semver/v3"

func (h *transformer) applyDenylistFiltering(metadata, versions map[string]any) {
	if h.Denied == nil {
		return
	}
	for version := range versions {
		if h.denied(version) {
			delete(versions, version)
		}
	}
	times, _ := metadata["time"].(map[string]any)
	for key := range times {
		// The time map also says when the package was created and last
		// modified, which a range without bounds would contain.
		if key != "created" && key != "modified" && h.denied(key) {
			delete(times, key)
		}
	}
	tags, _ := metadata["dist-tags"].(map[string]any)
	for tag, value := range tags {
		version, _ := value.(string)
		if !h.denied(version) {
			continue
		}
		delete(tags, tag)
		// Custom tags describe publisher intent; do not retarget them. For
		// latest, use the highest remaining stable version, even in abbreviated
		// packuments without publication timestamps.
		if tag == "latest" {
			if latest := newestStableNPMVersion(versions); latest != "" {
				tags[tag] = latest
			}
		}
	}
}

// denied reports whether the denylist names version.
func (h *transformer) denied(version string) bool {
	return h.Denied != nil && h.Denied(version)
}

func newestStableNPMVersion(versions map[string]any) string {
	var best *semver.Version
	result := ""
	for version := range versions {
		parsed, err := semver.StrictNewVersion(version)
		if err != nil || parsed.Prerelease() != "" {
			continue
		}
		if best == nil || parsed.GreaterThan(best) || (parsed.Equal(best) && version > result) {
			best, result = parsed, version
		}
	}
	return result
}

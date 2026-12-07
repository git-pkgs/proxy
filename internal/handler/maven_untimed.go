package handler

import (
	"sync"
	"time"
)

// Under unknown_publish_time: hold, the Maven metadata filter looks up the
// time of every listed version, and a version without one is never stored,
// so each filtered maven-metadata.xml would send a HEAD request per such
// version. untimedVersions remembers for a while that a version had no time,
// so requests for the metadata can't make the proxy send them over and over.
// It is only used while such versions are held: remembering longer only
// keeps them held longer, while with allow it could let through a version
// whose .pom gained a time meanwhile.

// mavenUntimedTTL is how long a version found without a time is remembered.
const mavenUntimedTTL = 5 * time.Minute

// mavenUntimedMax bounds how many versions are remembered at once.
const mavenUntimedMax = 10000

// untimedVersions maps a repository's cache prefix and a version's .pom URL
// to whether the upstream has the .pom, for versions whose .pom gave no time.
type untimedVersions struct {
	mu      sync.Mutex
	entries map[string]untimedVersion
}

type untimedVersion struct {
	found   bool
	expires time.Time
}

// get returns whether the .pom at key was found, and whether it is
// remembered at now.
func (c *untimedVersions) get(key string, now time.Time) (found, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !now.Before(e.expires) {
		return false, false
	}
	return e.found, true
}

// put remembers the .pom at key as giving no time, and whether it was found.
// When full, expired entries are dropped, and if none were, all of them.
func (c *untimedVersions) put(key string, found bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]untimedVersion)
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= mavenUntimedMax {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= mavenUntimedMax {
			clear(c.entries)
		}
	}
	c.entries[key] = untimedVersion{found: found, expires: now.Add(mavenUntimedTTL)}
}

func (c *untimedVersions) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

package handler

import (
	"maps"
	"sync"
	"time"

	"github.com/git-pkgs/proxy/internal/database"
)

// recordWithheld stores the publish time of a version a cooldown filter held
// back, so the package page can list it with when it becomes available,
// also for a package nobody has downloaded yet. name is the package name as
// the ecosystem's downloads store it, so both land on the same package row.
// A version without a package name, a version or a known time is skipped,
// and a failed write is only logged: the metadata is served either way.
func (p *Proxy) recordWithheld(ecosystem, name, version string, publishedAt time.Time) {
	p.recordWithheldWith(ecosystem, name, version, publishedAt, false)
}

// recordWithheldPyPI is recordWithheld for a PyPI release, whose time is its
// newest file's: a later time replaces the stored one.
func (p *Proxy) recordWithheldPyPI(name, version string, publishedAt time.Time) {
	p.recordWithheldWith("pypi", name, version, publishedAt, true)
}

func (p *Proxy) recordWithheldWith(ecosystem, name, version string, publishedAt time.Time, newest bool) {
	if p.DB == nil || name == "" || version == "" || publishedAt.IsZero() {
		return
	}
	packagePURL, versionPURL, err := packagePURLStrings(ecosystem, name, version)
	if err != nil {
		return
	}
	pkg := &database.Package{PURL: packagePURL, Ecosystem: ecosystem, Name: name}
	p.writeWithheld(pkg, versionPURL, publishedAt, newest)
}

// writeWithheld stores a withheld version unless this process stored it with
// the same publish time lately: a filter that isn't behind the rewrite cache
// reports every version it holds back on every request.
func (p *Proxy) writeWithheld(pkg *database.Package, versionPURL string, publishedAt time.Time, newest bool) {
	recorded := &p.sharedProxy().recordedWithheld
	key := versionPURL + "\x00" + publishedAt.UTC().Format(time.RFC3339Nano)
	record := p.DB.RecordWithheldVersion
	if newest {
		record = p.DB.RecordWithheldVersionNewest
		key += "\x00newest"
	}
	if recorded.has(key, p.clock()) {
		return
	}
	if err := record(pkg, versionPURL, publishedAt); err != nil {
		p.Logger.Warn("cooldown: failed to record withheld version",
			"ecosystem", pkg.Ecosystem, "name", pkg.Name, "purl", versionPURL, "error", err)
		return
	}
	// Remembered only once stored, so a request that arrives while a write
	// that goes on to fail is under way makes its own.
	recorded.add(key, p.clock())
}

const (
	// withheldRecordInterval is how long a withheld version this process has
	// written is not written again. A row removed from the database in the
	// meantime is written back after it.
	withheldRecordInterval = 10 * time.Minute
	maxRecordedWithheld    = 10000
)

// recordedWithheld remembers the withheld versions written lately, each with
// the publish time it was written with, so a later time is written at once.
type recordedWithheld struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// has reports whether key was written within the interval.
func (r *recordedWithheld) has(key string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.until[key]
	return ok && now.Before(until)
}

// add remembers that key was written at now. When full it drops the entries
// whose interval is over, and everything if that frees nothing.
func (r *recordedWithheld) add(key string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.until == nil {
		r.until = make(map[string]time.Time)
	}
	if len(r.until) >= maxRecordedWithheld {
		maps.DeleteFunc(r.until, func(_ string, until time.Time) bool { return !now.Before(until) })
		if len(r.until) >= maxRecordedWithheld {
			clear(r.until)
		}
	}
	r.until[key] = now.Add(withheldRecordInterval)
}

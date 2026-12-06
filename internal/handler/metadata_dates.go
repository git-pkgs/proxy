package handler

import (
	"time"
)

// metadataDate returns the Last-Modified to serve a package's metadata with,
// as rewritten for proxyURL into the representation with the given ETag, or
// zero for none, in which case If-Modified-Since is not evaluated.
//
// The database dates the representation so that replicas sharing it agree;
// see database.ClaimMetadataDate. A package's first date is later than the
// second this process started. Without a database, or when it fails, nothing
// is dated.
func (p *Proxy) metadataDate(ecosystem, proxyURL, name, etag string) time.Time {
	if p.DB == nil || etag == "" {
		return time.Time{}
	}
	date, err := p.DB.ClaimMetadataDate(ecosystem, proxyURL, name, etag, p.clock(), p.started)
	if err != nil {
		p.Logger.Warn("failed to date rewritten metadata", "ecosystem", ecosystem, "name", name, "error", err)
		return time.Time{}
	}
	return date
}

// clock reads the time metadata is dated by.
func (p *Proxy) clock() time.Time {
	if p.now == nil {
		return time.Now()
	}
	return p.now()
}

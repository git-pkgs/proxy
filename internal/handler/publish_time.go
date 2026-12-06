package handler

import "time"

// storedPublishTime returns the publish time the database holds for a
// version, and false when it holds none or can't be read. Callers then look
// the time up upstream, so a database error never lets a version through on
// its own.
func (p *Proxy) storedPublishTime(versionPURL string) (time.Time, bool) {
	if p.DB == nil {
		return time.Time{}, false
	}
	published, ok, err := p.DB.VersionPublishedAt(versionPURL)
	if err != nil {
		return time.Time{}, false
	}
	return published, ok
}

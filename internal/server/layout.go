package server

import (
	"fmt"
	"net/http"
	"time"
)

// BuildInfo identifies the running proxy binary.
type BuildInfo struct {
	Version string
	Commit  string
}

// Layout carries shared fields consumed by the base template. It is embedded
// in every page data struct so templates can access canonical URL and build
// information alongside the page's own fields.
type Layout struct {
	BuildInfo     BuildInfo
	UIBaseURL     string
	CanonicalPath string
	// CacheDelete shows the controls for deleting cached artifacts.
	CacheDelete bool
	// Projects shows the project inventory pages.
	Projects bool
	// Git shows the page listing the git cache's repositories.
	Git bool
	// Uptime is how long this proxy has been running, nil when unknown.
	Uptime *Uptime
}

// Uptime says how long the proxy has been running: For in words, Since as
// the UTC start time.
type Uptime struct {
	For   string
	Since string
}

// uptime reports how long the server has been running, or nil for a server
// that New didn't make.
func (s *Server) uptime() *Uptime {
	if s.started.IsZero() {
		return nil
	}
	return &Uptime{
		For:   formatUptime(time.Since(s.started)),
		Since: s.started.UTC().Format("2006-01-02 15:04 MST"),
	}
}

// formatUptime renders d in its two largest units, rounded down: "3d 4h",
// "4h 12m", "12m".
func formatUptime(d time.Duration) string {
	const day = 24 * time.Hour
	days := int64(d / day)
	hours := int64(d % day / time.Hour)
	minutes := int64(d % time.Hour / time.Minute)
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return "under a minute"
	}
}

func (s *Server) layoutFor(r *http.Request) Layout {
	return Layout{
		BuildInfo:     s.buildInfo,
		UIBaseURL:     s.cfg.UIBaseURL,
		CanonicalPath: r.URL.Path,
		CacheDelete:   s.cfg.CacheDelete,
		Projects:      s.cfg.Projects.Enabled,
		Git:           s.git != nil,
		Uptime:        s.uptime(),
	}
}

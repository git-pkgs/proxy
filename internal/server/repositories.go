package server

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/git-pkgs/proxy/internal/handler"
	"github.com/git-pkgs/proxy/internal/protocol"
)

// mountRepositories mounts each named repository of upstream.repositories
// that serves an ecosystem there at /repo/{name}/ on r, which is served at
// baseURL: the server's root, or a cooldown profile's /cooldown/{profile}/,
// so a profile's policy applies to its repositories too.
func (s *Server) mountRepositories(r chi.Router, proxy *handler.Proxy, baseURL string) {
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Upstream.Repositories)) {
		if !s.cfg.Upstream.Repositories[name].ServedAtRepo() {
			continue
		}
		prefix := "/repo/" + name
		repo := chi.NewRouter()
		protocol.MountRepository(repo, proxy, s.cfg, name, strings.TrimRight(baseURL, "/")+prefix)
		r.Mount(prefix, http.StripPrefix(prefix, repo))
	}
}

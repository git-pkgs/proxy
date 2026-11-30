package config

import (
	"strings"
	"testing"
	"time"
)

func TestMetadataRefreshWait(t *testing.T) {
	for name, tc := range map[string]struct {
		wait, maxAge         string
		cacheMetadata        bool
		wantWait, wantMaxAge time.Duration
		wantErr              string
	}{
		"unset waits for upstream":       {cacheMetadata: true},
		"max age alone changes nothing":  {maxAge: "1h", cacheMetadata: true},
		"zero serves at once":            {wait: "0s", cacheMetadata: true, wantMaxAge: 24 * time.Hour},
		"wait with the default max age":  {wait: "200ms", cacheMetadata: true, wantWait: 200 * time.Millisecond, wantMaxAge: 24 * time.Hour},
		"wait with a max age":            {wait: "1s", maxAge: "2h", cacheMetadata: true, wantWait: time.Second, wantMaxAge: 2 * time.Hour},
		"a max age of zero turns it off": {wait: "1s", maxAge: "0s", cacheMetadata: true, wantWait: time.Second},
		"needs cache_metadata":           {wait: "1s", wantErr: "metadata_refresh_wait requires cache_metadata"},
		"negative wait":                  {wait: "-1s", cacheMetadata: true, wantErr: "metadata_refresh_wait"},
		"unparsable wait":                {wait: "soon", cacheMetadata: true, wantErr: "metadata_refresh_wait"},
		"unparsable max age":             {maxAge: "long", cacheMetadata: true, wantErr: "metadata_stale_max_age"},
		"negative max age":               {wait: "1s", maxAge: "-1h", cacheMetadata: true, wantErr: "metadata_stale_max_age"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Default()
			cfg.CacheMetadata = tc.cacheMetadata
			cfg.MetadataRefreshWait, cfg.MetadataStaleMaxAge = tc.wait, tc.maxAge
			err := cfg.Validate()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Validate = %v, want an error naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if wait, maxAge := cfg.ParseMetadataRefreshWait(); wait != tc.wantWait || maxAge != tc.wantMaxAge {
				t.Errorf("ParseMetadataRefreshWait = %v, %v; want %v, %v", wait, maxAge, tc.wantWait, tc.wantMaxAge)
			}
		})
	}
}

func TestMetadataRefreshWaitFromEnv(t *testing.T) {
	t.Setenv("PROXY_METADATA_REFRESH_WAIT", "50ms")
	t.Setenv("PROXY_METADATA_STALE_MAX_AGE", "3h")
	cfg := Default()
	cfg.CacheMetadata = true
	cfg.LoadFromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if wait, maxAge := cfg.ParseMetadataRefreshWait(); wait != 50*time.Millisecond || maxAge != 3*time.Hour {
		t.Errorf("ParseMetadataRefreshWait = %v, %v", wait, maxAge)
	}
}

package config

import (
	"strings"
	"testing"
	"time"
)

func validBuilding() BuildingConfig {
	return BuildingConfig{
		Enabled: true, SigningKey: "key",
		Builders: []BuilderConfig{{Name: "mac", URL: "http://mac.lan:8091/build"}},
	}
}

func TestBuildingValidate(t *testing.T) {
	b := validBuilding()
	if err := b.Validate(true); err != nil {
		t.Fatalf("valid building config refused: %v", err)
	}
	if got := b.TimeoutDuration(); got != 30*time.Minute {
		t.Errorf("default timeout = %v, want 30m", got)
	}

	off := BuildingConfig{}
	if err := off.Validate(false); err != nil {
		t.Errorf("building left off refused: %v", err)
	}
}

func TestBuildingValidateRejections(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*BuildingConfig)
		hosted bool
		want   string
	}{
		"hosted off":      {func(*BuildingConfig) {}, false, "hosted.enabled"},
		"no signing key":  {func(b *BuildingConfig) { b.SigningKey = "" }, true, "signing_key"},
		"no builders":     {func(b *BuildingConfig) { b.Builders = nil }, true, "builders"},
		"unnamed builder": {func(b *BuildingConfig) { b.Builders[0].Name = "" }, true, "no name"},
		"name twice":      {func(b *BuildingConfig) { b.Builders = append(b.Builders, b.Builders[0]) }, true, "twice"},
		"url scheme":      {func(b *BuildingConfig) { b.Builders[0].URL = "ftp://mac/build" }, true, "http or https"},
		"url host":        {func(b *BuildingConfig) { b.Builders[0].URL = "http:///build" }, true, "http or https"},
		"timeout":         {func(b *BuildingConfig) { b.Timeout = "soon" }, true, "building.timeout"},
		"timeout zero":    {func(b *BuildingConfig) { b.Timeout = "0s" }, true, "building.timeout"},
		"body template":   {func(b *BuildingConfig) { b.Builders[0].Body = `{"v":"{{.Version}}"}` }, true, `body for "mac"`},
	} {
		b := validBuilding()
		tc.change(&b)
		err := b.Validate(tc.hosted)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Validate = %v, want an error naming %q", name, err, tc.want)
		}
	}
}

func TestBuilderHeadersAreExpanded(t *testing.T) {
	t.Setenv("BUILDER_KEY", "s3cret")
	b := BuilderConfig{Headers: map[string]string{"Authorization": "Bearer ${BUILDER_KEY}"}}

	if got := b.HeadersExpanded()["Authorization"]; got != "Bearer s3cret" {
		t.Errorf("header = %q, want the variable expanded", got)
	}
}

func TestBuildingValidateTakesABodyTemplate(t *testing.T) {
	b := validBuilding()
	b.Builders[0].Body = `{"ref":"main","inputs":{"version":{{json .Version}}}}`
	if err := b.Validate(true); err != nil {
		t.Errorf("JSON body template refused: %v", err)
	}

	b.Builders[0].Body = `version={{urlquery .Version}}`
	b.Builders[0].ContentType = "application/x-www-form-urlencoded"
	if err := b.Validate(true); err != nil {
		t.Errorf("form body template with its content type refused: %v", err)
	}
}

func TestLoadFromEnvBuilding(t *testing.T) {
	cfg := Default()
	t.Setenv("PROXY_BUILDING_ENABLED", "true")
	t.Setenv("PROXY_BUILDING_SIGNING_KEY", "env-key")
	t.Setenv("PROXY_BUILDING_UPLOAD_BASE_URL", "http://proxy.internal:8080")
	t.Setenv("PROXY_BUILDING_TIMEOUT", "45m")

	cfg.LoadFromEnv()

	want := BuildingConfig{Enabled: true, SigningKey: "env-key", UploadBaseURL: "http://proxy.internal:8080", Timeout: "45m"}
	got := cfg.Building
	if got.Enabled != want.Enabled || got.SigningKey != want.SigningKey || got.UploadBaseURL != want.UploadBaseURL || got.Timeout != want.Timeout {
		t.Errorf("Building = %+v, want %+v", got, want)
	}
}

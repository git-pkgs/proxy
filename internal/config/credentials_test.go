package config

import (
	"maps"
	"testing"
)

func TestRotatedAuthKeepsScopeBoundaries(t *testing.T) {
	before := map[string]AuthConfig{
		"https://basic.example":   {Type: "basic", Username: "user", Password: "old"},
		"https://header.example":  {Type: "header", HeaderName: "X-Key", HeaderValue: "old"},
		"https://renamed.example": {Type: "header", HeaderName: "X-Old", HeaderValue: "old"},
		"https://removed.example": {Type: "bearer", Token: "old"},
		"https://changed.example": {Type: "basic", Username: "user", Password: "old"},
		"https://ecr.example":     {Type: "ecr", Region: "us-east-1"},
	}
	next := map[string]AuthConfig{
		"https://basic.example":   {Type: "basic", Username: "new-user", Password: "new"},
		"https://header.example":  {Type: "header", HeaderName: "X-Key", HeaderValue: "new"},
		"https://renamed.example": {Type: "header", HeaderName: "X-New", HeaderValue: "new"},
		"https://added.example":   {Type: "bearer", Token: "new"},
		"https://changed.example": {Type: "bearer", Token: "new"},
		"https://ecr.example":     {Type: "ecr", Region: "us-west-2"},
	}
	upstream := UpstreamConfig{Auth: maps.Clone(before)}
	got, changed := upstream.RotatedAuth(next)
	if !changed || !maps.Equal(upstream.Auth, before) {
		t.Fatal("expected a new credential snapshot")
	}
	want := maps.Clone(before)
	for _, scope := range []string{"https://basic.example", "https://header.example"} {
		want[scope] = next[scope]
	}
	if !maps.Equal(got, want) {
		t.Fatal("rotation must only change credentials within existing scopes")
	}
	upstream.Auth = got
	if _, changed := upstream.RotatedAuth(next); changed {
		t.Fatal("pending restart changes triggered another rotation")
	}
}

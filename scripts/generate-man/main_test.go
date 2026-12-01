package main

import (
	"testing"
	"time"
)

func TestBuildDateUsesSourceDateEpoch(t *testing.T) {
	t.Setenv("SOURCE_DATE_EPOCH", "1764547200")
	got, err := buildDate()
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("buildDate() = %v, want %v", got, want)
	}
}

func TestBuildDateRejectsInvalidEpoch(t *testing.T) {
	t.Setenv("SOURCE_DATE_EPOCH", "yesterday")
	if _, err := buildDate(); err == nil {
		t.Fatal("expected an error for a non-numeric SOURCE_DATE_EPOCH")
	}
}

func TestBuildDateDefaultsToNow(t *testing.T) {
	t.Setenv("SOURCE_DATE_EPOCH", "")
	before := time.Now().UTC()
	got, err := buildDate()
	if err != nil {
		t.Fatal(err)
	}
	if got.Before(before) || got.Location() != time.UTC {
		t.Fatalf("buildDate() = %v, want a UTC time at or after %v", got, before)
	}
}

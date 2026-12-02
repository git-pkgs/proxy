package storage

import "testing"

func TestIsFetchDir(t *testing.T) {
	for range 10 {
		if id := NewFetchID(); !IsFetchDir(id) {
			t.Errorf("IsFetchDir(%q) = false for a fetch id", id)
		}
	}
	for _, name := range []string{"1.0.0", "0123456789abcde", "0123456789abcdef0", "0123456789ABCDEF", "0123456789abcdeg", ""} {
		if IsFetchDir(name) {
			t.Errorf("IsFetchDir(%q) = true", name)
		}
	}
}

package gem

import (
	"bytes"
	"slices"
	"testing"
)

func TestRewriteVersions(t *testing.T) {
	infoRaw := []byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n2.0.0-java |checksum:c\n3.0.0 |checksum:d\n")
	infoFiltered := []byte("---\n1.0.0 |checksum:a\n3.0.0 |checksum:d\n")
	allOutRaw := []byte("---\n0.1.0 |checksum:z\n")
	rawMD5 := IndexMD5(infoRaw)
	filteredMD5 := IndexMD5(infoFiltered)
	goneMD5 := IndexMD5(allOutRaw)
	betaMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:e\n"))

	versionsBody := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"alpha 1.0.0,2.0.0,-2.0.0,2.0.0-java,3.0.0 " + rawMD5 + "\n" +
		"beta 1.0.0 " + betaMD5 + "\n" +
		"allgone 0.1.0 " + goneMD5 + "\n")

	overrides := map[string]FilteredIndex{
		"alpha": {
			SourceMD5: rawMD5,
			MD5:       filteredMD5,
			Withheld: map[string]struct{}{
				"2.0.0":      {},
				"2.0.0-java": {},
			},
		},
		"allgone": {
			SourceMD5: goneMD5,
			MD5:       IndexMD5([]byte("---\n")),
			Withheld: map[string]struct{}{
				"0.1.0": {},
			},
		},
	}

	got, skipped := RewriteVersions(versionsBody, overrides)
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want empty", skipped)
	}
	want := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"alpha 1.0.0,3.0.0 " + filteredMD5 + "\n" +
		"beta 1.0.0 " + betaMD5 + "\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRewriteVersionsNoOverridesReturnsInput(t *testing.T) {
	body := []byte("created_at: 2026-01-01T00:00:00Z\n---\nalpha 1.0.0 abc\n")

	if got, skipped := RewriteVersions(body, nil); !bytes.Equal(got, body) || len(skipped) != 0 {
		t.Fatalf("nil overrides returned (%q, %v)", got, skipped)
	}

	got, skipped := RewriteVersions(body, map[string]FilteredIndex{
		"missing": {SourceMD5: "111", MD5: "222", Withheld: map[string]struct{}{"1.0.0": {}}},
	})
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want empty", skipped)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("unmatched overrides changed body: %q", got)
	}
}

func TestRewriteVersionsAppendedDeltas(t *testing.T) {
	h1MD5 := IndexMD5([]byte("---\n1.0.0 |checksum:a\n2.0.0 |checksum:b\n"))
	rawFinalMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:a\n3.0.0 |checksum:c\n"))
	filteredMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:a\n"))

	body := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"delta 1.0.0,2.0.0 " + h1MD5 + "\n" +
		"delta 3.0.0,-2.0.0 " + rawFinalMD5 + "\n")

	t.Run("later row retained keeps historical checksum on earlier row", func(t *testing.T) {
		got, skipped := RewriteVersions(body, map[string]FilteredIndex{
			"delta": {
				SourceMD5: rawFinalMD5,
				MD5:       filteredMD5,
				Withheld:  map[string]struct{}{"2.0.0": {}},
			},
		})
		if len(skipped) != 0 {
			t.Fatalf("skipped = %v", skipped)
		}
		want := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
			"delta 1.0.0 " + h1MD5 + "\n" +
			"delta 3.0.0 " + filteredMD5 + "\n")
		if !bytes.Equal(got, want) {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("later row omitted moves filtered checksum to earlier retained row", func(t *testing.T) {
		got, skipped := RewriteVersions(body, map[string]FilteredIndex{
			"delta": {
				SourceMD5: rawFinalMD5,
				MD5:       filteredMD5,
				Withheld: map[string]struct{}{
					"2.0.0": {},
					"3.0.0": {},
				},
			},
		})
		if len(skipped) != 0 {
			t.Fatalf("skipped = %v", skipped)
		}
		want := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
			"delta 1.0.0 " + filteredMD5 + "\n")
		if !bytes.Equal(got, want) {
			t.Fatalf("got:\n%s\nwant:\n%s", got, want)
		}
	})
}

func TestRewriteVersionsSourceMD5MismatchSkipsGem(t *testing.T) {
	alphaMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:a\n"))
	betaRawMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:b\n2.0.0 |checksum:c\n"))
	betaFilteredMD5 := IndexMD5([]byte("---\n1.0.0 |checksum:b\n"))

	body := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"alpha 1.0.0,2.0.0 " + alphaMD5 + "\n" +
		"beta 1.0.0,2.0.0 " + betaRawMD5 + "\n")

	got, skipped := RewriteVersions(body, map[string]FilteredIndex{
		"alpha": {
			SourceMD5: "drifted",
			MD5:       "filtered",
			Withheld:  map[string]struct{}{"2.0.0": {}},
		},
		"beta": {
			SourceMD5: betaRawMD5,
			MD5:       betaFilteredMD5,
			Withheld:  map[string]struct{}{"2.0.0": {}},
		},
	})
	if !slices.Equal(skipped, []string{"alpha"}) {
		t.Fatalf("skipped = %v, want [alpha]", skipped)
	}
	want := []byte("created_at: 2026-01-01T00:00:00Z\n---\n" +
		"alpha 1.0.0,2.0.0 " + alphaMD5 + "\n" +
		"beta 1.0.0 " + betaFilteredMD5 + "\n")
	if !bytes.Equal(got, want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

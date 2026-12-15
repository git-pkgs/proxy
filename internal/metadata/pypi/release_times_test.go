package pypi

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// decodedReleaseTimes reads release times by decoding the document with
// encoding/json, which ReleaseTimes is checked against.
func decodedReleaseTimes(body []byte) (map[string]time.Time, error) {
	var metadata struct {
		Releases map[string][]struct {
			UploadTime string `json:"upload_time_iso_8601"`
		} `json:"releases"`
	}
	var mismatch *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &metadata); err != nil && !errors.As(err, &mismatch) {
		return nil, err
	}
	if metadata.Releases == nil {
		return nil, errors.New("no releases")
	}
	times := make(map[string]time.Time, len(metadata.Releases))
	for version, files := range metadata.Releases {
		var newest time.Time
		for _, file := range files {
			if t, err := time.Parse(time.RFC3339, file.UploadTime); err == nil && t.After(newest) {
				newest = t
			}
		}
		times[version] = newest
	}
	return times, nil
}

// esc is a JSON unicode escape for the code point with the given hex digits.
func esc(hex string) string { return "\\" + "u" + hex }

var releaseTimesSeeds = []string{
	jsonDocument,
	`{"releases":{}}`, `{"releases":null}`, `{"releases":[]}`, `{"info":{}}`, `[]`, `not json`, `{"releases":{"1.0":[`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z"},{"upload_time_iso_8601":"2024-01-02T10:00:00.5+01:00"}]}}`,
	`{"releases":{"1.0":[42,null,"x",[],{"upload_time_iso_8601":5},{"upload_time_iso_8601":null},{"upload_time_iso_8601":"nope"}]}}`,
	`{"releases":{"1.0":"not a list","2.0":null,"3.0":{},"4.0":7}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z","upload_time_iso_8601":"2023-01-01T10:00:00Z"}]}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z","upload_time_iso_8601":5}]}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z"}],"1.0":[]}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z"}]},"releases":{"2.0":[]}}`,
	`{"releases":{"1.0":[]},"releases":null}`, `{"releases":{"1.0":[]},"releases":5}`, `{"releases":null,"releases":{"1.0":[]}}`,
	// Names and a time written with unicode escapes.
	`{"re` + esc("006c") + `eases":{"1` + esc("002e") + `0":[{"upload_time_iso` + esc("005f") + `8601":"2024-01-01T10:00:00` + esc("005a") + `"}]}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z"}]}} trailing`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z"}]},"urls":[{"x":tru}]}`,
	` { "releases" : { "1.0" : [ { "upload_time_iso_8601" : "2024-01-01T10:00:00Z" } ] } } `,
	`{"releases":{},"summary":"Releases"}`, `{"Releases":{"1.0":[]}}`, `{"releases":{"1.0":[{"Upload_Time_ISO_8601":"2024-01-01T10:00:00Z"}]}}`,
	`{"releases":{"1.0":[{"upload_time_iso_8601":"2024-01-01T10:00:00Z\u0000"}]},"x":"\q"}`, `{"releases":`,
}

// foldedName reports whether a well-formed body has an object member named
// like one ReleaseTimes looks for but spelled in another case, which
// encoding/json matches and ReleaseTimes, like the registries, does not.
func foldedName(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	var inObject []bool // per open container
	key := false        // the next string token is a member name
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '{' || v == '[' {
				inObject = append(inObject, v == '{')
			} else {
				inObject = inObject[:len(inObject)-1]
			}
		case string:
			if key {
				for _, name := range []string{"releases", "upload_time_iso_8601"} {
					if v != name && strings.EqualFold(v, name) {
						return true
					}
				}
				key = false
				continue
			}
		}
		key = len(inObject) > 0 && inObject[len(inObject)-1]
	}
}

// checkReleaseTimes compares ReleaseTimes with decoding. They must agree on
// whether a document can be read at all, and on every time, except where
// decoding matched a name in another case or replaced bytes that aren't
// UTF-8 in a version name, which ReleaseTimes keeps.
func checkReleaseTimes(t *testing.T, body []byte) {
	t.Helper()
	if json.Valid(body) && foldedName(body) {
		_, _ = ReleaseTimes(body)
		return
	}
	got, err := ReleaseTimes(body)
	want, wantErr := decodedReleaseTimes(body)
	if (err != nil) != (wantErr != nil) {
		t.Fatalf("ReleaseTimes(%q) error = %v, decoding gives %v", body, err, wantErr)
	}
	if utf8.Valid(body) && !maps.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("ReleaseTimes(%q) = %v, decoding gives %v", body, got, want)
	}
}

func TestReleaseTimesMatchesDecoding(t *testing.T) {
	for _, body := range releaseTimesSeeds {
		checkReleaseTimes(t, []byte(body))
	}
	for _, path := range strings.Fields(os.Getenv("PYPI_PROJECT_JSON_FILES")) {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		checkReleaseTimes(t, body)
		times, _ := ReleaseTimes(body)
		t.Logf("%s: %d releases", path, len(times))
	}
}

func FuzzReleaseTimesMatchesDecoding(f *testing.F) {
	for _, body := range releaseTimesSeeds {
		f.Add([]byte(body))
	}
	f.Fuzz(checkReleaseTimes)
}

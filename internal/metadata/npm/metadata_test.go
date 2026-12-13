package npm

import (
	"encoding/json"
	"fmt"
	"github.com/git-pkgs/cooldown"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestNPMRewriteMetadataKeepsUpstreamBytes checks that only tarball URLs
// change: everything else, including numbers encoding/json would round
// through float64 and characters it would HTML-escape, is copied verbatim.
func TestNPMRewriteMetadataKeepsUpstreamBytes(t *testing.T) {
	options := Options{ProxyURL: "http://proxy"}
	input := `{"name":"demo","_big":12345678901234567890,"readme":"<b>&</b>",` +
		`"versions":{"1.0.0":{"version":"1.0.0","dist":{"shasum":"s","tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz","integrity":"i"}}}}`

	out, _, err := Rewrite("demo", []byte(input), options)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(input, "https://registry.npmjs.org/demo/-/demo-1.0.0.tgz", "http://proxy/npm/demo/-/demo-1.0.0.tgz", 1)
	if string(out) != want {
		t.Errorf("rewrite =\n%s\nwant\n%s", out, want)
	}
}

func TestNPMRewriteMetadataUnusualEntries(t *testing.T) {
	options := Options{ProxyURL: "http://proxy"}
	input := `{
		"versions": {
			"1.0.0": "not an object",
			"2.0.0": {"dist": "no object either"},
			"3.0.0": {"dist": {"tarball": 7}},
			"4.0.0": {"dist": {"tarball": "https://registry.npmjs.org/demo/-/renamed.tgz"}},
			"5.0.0": {"dist": {}}
		}
	}`
	out, _, err := Rewrite("demo", []byte(input), options)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	for v, want := range map[string]string{
		"1.0.0": `"not an object"`,
		"2.0.0": `{"dist": "no object either"}`,
		"3.0.0": `{"dist": {"tarball": 7}}`,
		"4.0.0": `{"dist": {"tarball": "http://proxy/npm/demo/-/demo-4.0.0.tgz"}}`,
		"5.0.0": `{"dist": {}}`,
	} {
		if got := string(doc.Versions[v]); got != want {
			t.Errorf("%s = %s, want %s", v, got, want)
		}
	}
}

func TestNPMRewriteMetadataInvalidJSON(t *testing.T) {
	options := Options{ProxyURL: "http://proxy"}
	for _, input := range []string{
		`{"versions": {}`, `[1]`, `{"versions": {}} trailing`,
		`{"versions":{"1.0.0":{"dist":[}}}`,
		`{"versions":{"1.0.0":{"engines":tru}}}`,
		`{"versions":{"1.0.0":{"size":01}}}`,
		`{"versions":{"1.0.0":{"a":1 "b":2}}}`,
		`{"name":"a\qb","versions":{}}`,
		"{\"readme\":\"a\nb\",\"versions\":{}}",
		`{"versions":{},"maintainers":[{"name":"a"},]}`,
	} {
		if _, _, err := Rewrite("demo", []byte(input), options); err == nil {
			t.Errorf("%s: expected an error", input)
		}
	}
}

func TestNPMRewriteMetadataNoVersions(t *testing.T) {
	options := Options{ProxyURL: "http://proxy"}
	input := `{"name":"demo","versions":[]}`
	out, _, err := Rewrite("demo", []byte(input), options)
	if err != nil || string(out) != input {
		t.Errorf("rewrite = %s, %v; want input unchanged", out, err)
	}

	options.Denied = deny("1.0.0")
	if _, _, err := Rewrite("demo", []byte(input), options); err == nil {
		t.Error("expected an error when a denylisted package has no versions object")
	}
}

// TestNPMRewriteMetadataCooldownAndDenylist runs both filters together and
// checks that versions, their time entries and the tags pointing at them are
// all removed, with latest moved to the newest version left.
func TestNPMRewriteMetadataCooldownAndDenylist(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	ts := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339) }

	options := Options{ProxyURL: "http://proxy", EvaluatedAt: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
	options.Cooldown = &cooldown.Config{Default: "3d"}
	options.Denied = deny("2.0.0")

	version := func(v string) string {
		return fmt.Sprintf(`%q:{"version":%q,"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-%s.tgz"}}`, v, v, v)
	}
	input := `{"name":"demo",` +
		`"dist-tags":{"latest":"3.0.0","beta":"2.0.0","next":"1.0.0"},` +
		`"versions":{` + version("1.0.0") + `,` + version("2.0.0") + `,` + version("3.0.0") + `},` +
		`"time":{"created":"` + ts(1000*time.Hour) + `","1.0.0":"` + ts(900*time.Hour) + `","2.0.0":"` + ts(800*time.Hour) + `","3.0.0":"` + ts(time.Hour) + `"}}`

	out, _, err := Rewrite("demo", []byte(input), options)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		DistTags map[string]string          `json:"dist-tags"`
		Versions map[string]json.RawMessage `json:"versions"`
		Time     map[string]string          `json:"time"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if len(doc.Versions) != 1 || doc.Versions["1.0.0"] == nil {
		t.Errorf("versions = %v, want only 1.0.0", doc.Versions)
	}
	if _, ok := doc.Time["2.0.0"]; ok {
		t.Error("time still lists denylisted 2.0.0")
	}
	if _, ok := doc.Time["3.0.0"]; ok {
		t.Error("time still lists 3.0.0, which is inside cooldown")
	}
	if _, ok := doc.Time["created"]; !ok {
		t.Error("time lost its created entry")
	}
	want := map[string]string{"latest": "1.0.0", "next": "1.0.0"}
	if fmt.Sprint(doc.DistTags) != fmt.Sprint(want) {
		t.Errorf("dist-tags = %v, want %v", doc.DistTags, want)
	}
	if !strings.Contains(string(doc.Versions["1.0.0"]), "http://proxy/npm/demo/-/demo-1.0.0.tgz") {
		t.Errorf("1.0.0 tarball not rewritten: %s", doc.Versions["1.0.0"])
	}
}

// TestNPMRewriteMetadataDuplicateKeys checks that a repeated top-level key
// cannot smuggle an unfiltered copy of the versions past the filters.
func TestNPMRewriteMetadataDuplicateKeys(t *testing.T) {
	options := Options{ProxyURL: "http://proxy", EvaluatedAt: time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)}
	options.Denied = deny("2.0.0")
	input := `{"versions":{"2.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-2.0.0.tgz"}}},` +
		`"versions":{"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz"}},"2.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-2.0.0.tgz"}}}}`
	out, _, err := Rewrite("demo", []byte(input), options)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "2.0.0") || strings.Count(string(out), `"versions"`) != 1 {
		t.Errorf("rewrite = %s", out)
	}
}

// TestNPMRewriteMetadataDuplicateDist checks that the last dist member of a
// version entry is the one rewritten, the one JSON.parse keeps.
func TestNPMRewriteMetadataDuplicateDist(t *testing.T) {
	input := `{"versions":{"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/first.tgz"},` +
		`"name":"demo","dist":{"tarball":"https://registry.npmjs.org/demo/-/second.tgz"}}}}`
	out, _, err := Rewrite("demo", []byte(input), Options{ProxyURL: "http://proxy"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"versions":{"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/first.tgz"},` +
		`"name":"demo","dist":{"tarball":"http://proxy/npm/demo/-/demo-1.0.0.tgz"}}}}`
	if string(out) != want {
		t.Errorf("rewrite = %s\nwant %s", out, want)
	}
}

func TestAbbreviated(t *testing.T) {
	for body, want := range map[string]bool{
		`{"name":"demo","modified":"2024-01-01T00:00:00Z","versions":{}}`:           true,
		`{"name":"demo","modified":"2024-01-01T00:00:00Z","time":{},"versions":{}}`: false,
		`{"name":"demo","versions":{}}`:                                             false,
		`["modified"]`:                                                              false,
		`{"modified":`:                                                              false,
		// A malformed value doesn't hide which format the document is in.
		`{"name":"demo","versions":{"1.0.0":{"deprecated":tru}},"modified":"2024-01-01T00:00:00Z"}`:           true,
		`{"name":"demo","versions":{"1.0.0":{"deprecated":tru}},"time":{},"modified":"2024-01-01T00:00:00Z"}`: false,
	} {
		if got := Abbreviated([]byte(body)); got != want {
			t.Errorf("Abbreviated(%s) = %v, want %v", body, got, want)
		}
	}
}

// TestNPMRewriteAttestationsURL checks that dist.attestations.url points at
// the proxy whichever order dist lists its members in, and that nothing else
// in dist changes.
func TestNPMRewriteAttestationsURL(t *testing.T) {
	options := Options{ProxyURL: "http://proxy"}
	tests := []struct{ name, version, dist, want string }{
		{"demo", "1.0.0",
			`{"tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz","attestations":{"url":"https://registry.npmjs.org/-/npm/v1/attestations/demo@1.0.0","provenance":{"predicateType":"p"}}}`,
			`{"tarball":"http://proxy/npm/demo/-/demo-1.0.0.tgz","attestations":{"url":"http://proxy/npm/-/npm/v1/attestations/demo@1.0.0","provenance":{"predicateType":"p"}}}`},
		{"@scope/demo", "2.0.0-rc.1",
			`{"attestations":{"provenance":{},"url":"https://registry.npmjs.org/-/npm/v1/attestations/@scope%2fdemo@2.0.0-rc.1"},"tarball":"https://registry.npmjs.org/@scope/demo/-/demo-2.0.0-rc.1.tgz"}`,
			`{"attestations":{"provenance":{},"url":"http://proxy/npm/-/npm/v1/attestations/@scope%2Fdemo@2.0.0-rc.1"},"tarball":"http://proxy/npm/@scope/demo/-/demo-2.0.0-rc.1.tgz"}`},
		{"demo", "3.0.0",
			`{"attestations":{"url":7}}`,
			`{"attestations":{"url":7}}`},
	}
	for _, tt := range tests {
		input := `{"versions":{"` + tt.version + `":{"dist":` + tt.dist + `}}}`
		out, _, err := Rewrite(tt.name, []byte(input), options)
		if err != nil {
			t.Fatal(err)
		}
		want := `{"versions":{"` + tt.version + `":{"dist":` + tt.want + `}}}`
		if string(out) != want {
			t.Errorf("%s@%s: rewrite =\n%s\nwant\n%s", tt.name, tt.version, out, want)
		}
	}
}

// TestNPMRewriteCooldownDropsTags checks that cooldown, like the denylist,
// drops a tag other than latest that names a version it withholds, in both
// the in-memory and the streamed rewrite.
func TestNPMRewriteCooldownDropsTags(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	ts := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339) }
	options := Options{ProxyURL: "http://proxy", EvaluatedAt: now, Cooldown: &cooldown.Config{Default: "3d"}}
	input := `{"name":"demo",` +
		`"dist-tags":{"latest":"3.0.0","next":"3.0.0","legacy":"1.0.0"},` +
		`"versions":{"1.0.0":{},"2.0.0":{},"3.0.0":{}},` +
		`"time":{"1.0.0":"` + ts(900*time.Hour) + `","2.0.0":"` + ts(800*time.Hour) + `","3.0.0":"` + ts(time.Hour) + `"}}`

	rewrite := map[string]func() ([]byte, []string, error){
		"memory": func() ([]byte, []string, error) { return Rewrite("demo", []byte(input), options) },
		"stream": func() ([]byte, []string, error) { return rewriteStream("demo", []byte(input), options) },
	}
	for name, run := range rewrite {
		t.Run(name, func(t *testing.T) {
			out, _, err := run()
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				DistTags map[string]string `json:"dist-tags"`
			}
			if err := json.Unmarshal(out, &doc); err != nil {
				t.Fatalf("output is not JSON: %v\n%s", err, out)
			}
			want := map[string]string{"latest": "2.0.0", "legacy": "1.0.0"}
			if fmt.Sprint(doc.DistTags) != fmt.Sprint(want) {
				t.Errorf("dist-tags = %v, want %v", doc.DistTags, want)
			}
		})
	}
}

// TestNPMRewriteCooldownRetargetsLatest checks where latest goes when cooldown
// withholds the version it names: to the highest remaining version no newer
// than it, of its major and stability, as npm and pnpm pick when their own
// release-age cutoff holds latest back, in both the in-memory and the
// streamed rewrite.
func TestNPMRewriteCooldownRetargetsLatest(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	ts := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339) }
	options := Options{ProxyURL: "http://proxy", EvaluatedAt: now, Cooldown: &cooldown.Config{Default: "3d"}}
	const day = 24 * time.Hour

	cases := []struct {
		name   string
		latest string
		// Each version with its age; under three days it is withheld.
		versions map[string]time.Duration
		denied   []string
		want     string
	}{
		{
			name:   "a prerelease published before the stable latest stays a prerelease",
			latest: "8.4.0",
			versions: map[string]time.Duration{
				"8.3.8": 20 * day, "8.4.0-beta.1": 10 * day, "8.4.0-beta.2": day, "8.4.0": 4 * time.Hour,
			},
			want: "8.3.8",
		},
		{
			name:   "a backport to an older major published after the stable latest",
			latest: "4.18.0",
			versions: map[string]time.Duration{
				"4.17.21": 30 * day, "3.10.2": 5 * day, "4.18.0": day,
			},
			want: "4.17.21",
		},
		{
			name:   "a higher major that latest did not name",
			latest: "4.18.0",
			versions: map[string]time.Duration{
				"4.17.21": 30 * day, "5.0.0": 10 * day, "4.18.0": day,
			},
			want: "4.17.21",
		},
		{
			name:   "a prerelease of the major ranks above a lower major",
			latest: "1.0.0",
			versions: map[string]time.Duration{
				"0.0.1": 90 * day, "1.0.0-beta.4": 10 * day, "1.0.0": day,
			},
			want: "1.0.0-beta.4",
		},
		{
			name:   "a lower major when nothing of the major is left",
			latest: "2.0.0",
			versions: map[string]time.Duration{
				"1.5.0": 90 * day, "2.0.0": day,
			},
			want: "1.5.0",
		},
		{
			name:   "a prerelease latest moves to an earlier prerelease of its major",
			latest: "2.0.0-rc.2",
			versions: map[string]time.Duration{
				"1.9.0": 90 * day, "2.0.0-rc.1": 10 * day, "2.0.0-rc.2": day,
			},
			want: "2.0.0-rc.1",
		},
		{
			name:   "a denied version is passed over, not left for the denylist to replace",
			latest: "4.18.0",
			versions: map[string]time.Duration{
				"4.17.20": 40 * day, "4.17.21": 30 * day, "5.0.0": 10 * day, "4.18.0": day,
			},
			denied: []string{"4.17.21"},
			want:   "4.17.20",
		},
		{
			name:   "nothing left at or below latest",
			latest: "1.0.0",
			versions: map[string]time.Duration{
				"1.0.0": day,
			},
			want: "",
		},
	}

	for _, c := range cases {
		var versions, times []string
		for version, age := range c.versions {
			versions = append(versions, `"`+version+`":{}`)
			times = append(times, `"`+version+`":"`+ts(age)+`"`)
		}
		slices.Sort(versions)
		slices.Sort(times)
		input := `{"name":"demo","dist-tags":{"latest":"` + c.latest + `"},` +
			`"versions":{` + strings.Join(versions, ",") + `},` +
			`"time":{` + strings.Join(times, ",") + `}}`
		opts := options
		if len(c.denied) > 0 {
			opts.Denied = deny(c.denied...)
		}
		rewrite := map[string]func() ([]byte, []string, error){
			"memory": func() ([]byte, []string, error) { return Rewrite("demo", []byte(input), opts) },
			"stream": func() ([]byte, []string, error) { return rewriteStream("demo", []byte(input), opts) },
		}
		for name, run := range rewrite {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				out, _, err := run()
				if err != nil {
					t.Fatal(err)
				}
				var doc struct {
					DistTags map[string]string `json:"dist-tags"`
				}
				if err := json.Unmarshal(out, &doc); err != nil {
					t.Fatalf("output is not JSON: %v\n%s", err, out)
				}
				if got := doc.DistTags["latest"]; got != c.want {
					t.Errorf("latest = %q, want %q", got, c.want)
				}
			})
		}
	}
}

// deny returns a Denied callback naming versions.
func deny(versions ...string) func(string) bool {
	return func(version string) bool { return slices.Contains(versions, version) }
}

// An exempt version stays, with latest still naming it; the denylist still
// wins over an exemption.
func TestNPMRewriteKeepsExemptVersions(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	ts := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339) }
	options := Options{ProxyURL: "http://proxy", EvaluatedAt: now, Cooldown: &cooldown.Config{Default: "3d"}}
	options.Denied = deny("2.0.0")
	options.Exempt = func(v string) bool { return v == "2.0.0" || v == "3.0.0" }

	version := func(v string) string {
		return fmt.Sprintf(`%q:{"version":%q,"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-%s.tgz"}}`, v, v, v)
	}
	input := `{"name":"demo","dist-tags":{"latest":"3.0.0"},` +
		`"versions":{` + version("1.0.0") + `,` + version("2.0.0") + `,` + version("3.0.0") + `,` + version("3.0.1") + `},` +
		`"time":{"1.0.0":"` + ts(900*time.Hour) + `","2.0.0":"` + ts(2*time.Hour) + `","3.0.0":"` + ts(time.Hour) + `","3.0.1":"` + ts(time.Minute) + `"}}`
	out, kept, err := Rewrite("demo", []byte(input), options)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(kept)
	if want := []string{"1.0.0", "3.0.0"}; !slices.Equal(kept, want) {
		t.Errorf("kept = %v, want %v", kept, want)
	}
	var doc struct {
		DistTags map[string]string `json:"dist-tags"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.DistTags["latest"] != "3.0.0" {
		t.Errorf("latest = %q, want the exempt 3.0.0", doc.DistTags["latest"])
	}
}

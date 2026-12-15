package pypi

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

var simpleJSONOptions = Options{ProxyURL: "https://proxy.example", DownloadURL: "https://files.example"}

var simpleJSONSeeds = []string{
	`{"meta":{"api-version":"1.1"},"name":"demo","versions":["1.0.0","2.0.0","3.0"],"files":[` +
		`{"filename":"demo-1.0.0.tar.gz","url":"https://files.example/packages/aa/demo-1.0.0.tar.gz","hashes":{"sha256":"ab"},"size":12345678901234567890,"yanked":false},` +
		`{"filename":"demo-2.0.0-py3-none-any.whl","url":"https://files.example/packages/bb/demo-2.0.0-py3-none-any.whl","upload-time":"2024-01-01T00:00:00Z"},` +
		`{"filename":"demo-3.0.tar.gz","url":"https://other.example/packages/cc/demo-3.0.tar.gz"}]}`,
	` { "files" : [ { "url" : "https://files.example/packages/a b<c>&d.tar.gz" , "filename" : "demo-2.0.tar.gz" } ] , "versions" : [ "2.0" , 2 , null ] } `,
	`{"files":[]}`, `{"files":null}`, `{"files":{}}`, `{"versions":["1.0"]}`, `[]`, `{"files":[`, `not json`, `{"files":[]} trailing`,
	`{"files":[42,null,"x",[],{"filename":7,"url":8},{"filename":"demo-2.0.0.tar.gz"},{"url":"https://files.example/packages/x"}]}`,
	`{"files":[{"filename":"demo-2.0.0.tar.gz","url":"https:\/\/files.example\/packages\/a` + esc("0026") + `b"}],"versions":["2` + esc("002e") + `0.0","1.0"]}`,
	`{"files":[{"filename":"demo-2` + esc("002e") + `0.0.tar.gz","url":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-2.0.0.tar.gz","url":"https://files.example/packages/"},{"url":"https://files.example/packages"}],"versions":"2.0.0"}`,
	`{"files":[{"url":"https://files.example/packages/a","x":tru}]}`, `{"files":[{"filename":"demo-2.0.0.tar.gz"}],"name":"a<b"}`,
	`{"files":[{"hashes":{"url":"a","url":"b","URL":"c"},"url":"https://files.example/packages/a"}],"name":"a","name":"b"}`,
}

// unusualSimpleJSON are documents a client could read differently from the
// filter if they were copied through: see errUnusualDocument.
var unusualSimpleJSON = []string{
	`{"files":[{"filename":"demo-1.0.tar.gz","filename":"demo-2.0.0.tar.gz","url":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-2.0.0.tar.gz","filename":5,"url":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","url":"https://files.example/packages/a","url":"https://files.example/packages/b"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","url":"https://files.example/packages/a","url":5}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","Filename":"demo-2.0.0.tar.gz"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","URL":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","` + esc("0055") + `rl":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-2.0.0.tar.gz"}],"files":[{"filename":"demo-1.0.tar.gz","url":"https://files.example/packages/a"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz"}],"Files":[{"filename":"demo-2.0.0.tar.gz"}]}`,
	`{"Files":[{"filename":"demo-2.0.0.tar.gz"}],"files":[{"filename":"demo-1.0.tar.gz"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz"}],"file` + "ſ" + `":[{"filename":"demo-2.0.0.tar.gz"}]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz"}],"fi` + esc("006c") + `es":[{"filename":"demo-2.0.0.tar.gz"}]}`,
	`{"versions":["2.0.0"],"files":[],"versions":["1.0","2.0.0"]}`, `{"versions":["1.0"],"files":[],"VERSIONS":["2.0.0"]}`,
	`{"files":[{"filename":"demo-1.0.tar.gz","note":"` + esc("d800") + `"}]}`, `{"files":[{"filename":"demo-1.0.tar.gz","note":"` + esc("DBFF") + `"}]}`,
	"{\"files\":[{\"filename\":\"demo-1.0.tar.gz\",\"url\":\"https://files.example/packages/a\xff\"}]}",
}

// ambiguousNames reports whether the document, read by a decoder that takes
// either of two members or matches names in any case, could give a different
// files, versions, filename or url than the one a strict decoder takes.
func ambiguousNames(doc []byte) bool {
	return ambiguousValue(json.NewDecoder(bytes.NewReader(doc)), []string{"files", "versions"}, true)
}

// ambiguousValue reads one value and reports whether an object in it has two
// members named like one of watch: the value itself, or the elements of the
// array it is. root is whether the value is the document.
func ambiguousValue(dec *json.Decoder, watch []string, root bool) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	found := false
	switch tok {
	case json.Delim('['):
		for dec.More() {
			found = ambiguousValue(dec, watch, false) || found
		}
	case json.Delim('{'):
		seen := map[string]int{}
		for dec.More() {
			tok, _ := dec.Token()
			key, _ := tok.(string)
			for _, name := range watch {
				if strings.EqualFold(key, name) {
					seen[name]++
					found = found || seen[name] > 1
				}
			}
			var inFiles []string
			if root && key == "files" {
				inFiles = []string{"filename", "url"}
			}
			found = ambiguousValue(dec, inFiles, false) || found
		}
	default:
		return false
	}
	_, _ = dec.Token() // the closing bracket
	return found
}

func checkSimpleJSON(t *testing.T, body []byte, filtered map[string]bool) {
	t.Helper()
	got, err := RewriteSimpleJSON(body, filtered, simpleJSONOptions)
	want, wantErr := rewriteSimpleJSONDecoded(body, filtered, simpleJSONOptions)
	if (err != nil) != (wantErr != nil) {
		// A number float64 can't hold is refused by decoding alone.
		if err == nil && strings.Contains(wantErr.Error(), "number") {
			return
		}
		t.Fatalf("RewriteSimpleJSON(%q) error = %v, decoding gives %v", body, err, wantErr)
	}
	if err != nil {
		return
	}
	var gotDoc, wantDoc any
	if err := json.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("RewriteSimpleJSON(%q) = %q, which is not JSON: %v", body, got, err)
	}
	if err := json.Unmarshal(want, &wantDoc); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotDoc, wantDoc) {
		t.Errorf("RewriteSimpleJSON(%q)\n   = %s\nwant %s", body, got, want)
	}
	// The decoding rewrite writes repeated spellings as it always has; the
	// in-place one must not copy any through.
	if _, err := rewriteSimpleJSONInPlace(body, filtered, simpleJSONOptions); err == nil && ambiguousNames(got) {
		t.Errorf("RewriteSimpleJSON(%q) = %s, with a filtered member a client could read two ways", body, got)
	}
}

func TestRewriteSimpleJSONMatchesDecoding(t *testing.T) {
	for doc, want := range map[string]bool{
		`{"files":[],"Files":[]}`:                                                       true,
		`{"files":[{"url":1,"URL":2}]}`:                                                 true,
		`{"versions":[],"files":[{"filename":1}],"versions":[]}`:                        true,
		`{"files":[{"url":1,"hashes":{"url":1,"URL":2}}],"meta":{"files":1,"Files":2}}`: false,
	} {
		if ambiguousNames([]byte(doc)) != want {
			t.Errorf("ambiguousNames(%s) = %v, want %v", doc, !want, want)
		}
	}
	for _, body := range append(simpleJSONSeeds, unusualSimpleJSON...) {
		checkSimpleJSON(t, []byte(body), nil)
		checkSimpleJSON(t, []byte(body), map[string]bool{"2.0": true})
	}
	for _, pair := range strings.Fields(os.Getenv("PYPI_SIMPLE_JSON_FILES")) {
		path, version, _ := strings.Cut(pair, "=")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rewriteSimpleJSONInPlace(body, nil, simpleJSONOptions); err != nil {
			t.Errorf("%s is not rewritten in place: %v", path, err)
		}
		checkSimpleJSON(t, body, nil)
		checkSimpleJSON(t, body, map[string]bool{version: true})
	}
}

// TestRewriteSimpleJSONDecodesUnusualDocuments checks that a document with a
// repeated or differently spelled member the filter reads, or text that
// isn't plain UTF-8, is written by decoding it, each member once.
func TestRewriteSimpleJSONDecodesUnusualDocuments(t *testing.T) {
	filtered := map[string]bool{"2.0": true}
	for _, body := range unusualSimpleJSON {
		if _, err := rewriteSimpleJSONInPlace([]byte(body), filtered, simpleJSONOptions); !errors.Is(err, errUnusualDocument) {
			t.Errorf("%q: in-place rewrite gave %v, want errUnusualDocument", body, err)
		}
		got, err := RewriteSimpleJSON([]byte(body), filtered, simpleJSONOptions)
		want, wantErr := rewriteSimpleJSONDecoded([]byte(body), filtered, simpleJSONOptions)
		if err != nil || wantErr != nil || !bytes.Equal(got, want) {
			t.Errorf("RewriteSimpleJSON(%q) = %s, %v\ndecoding gives %s, %v", body, got, err, want, wantErr)
		}
	}
	for _, body := range simpleJSONSeeds {
		if _, err := rewriteSimpleJSONInPlace([]byte(body), filtered, simpleJSONOptions); errors.Is(err, errUnusualDocument) {
			t.Errorf("%q is not rewritten in place", body)
		}
	}
}

// TestRewriteSimpleJSONKeepsUpstreamBytes checks that everything but the
// rewritten URLs and the filtered entries is passed on as upstream wrote it.
func TestRewriteSimpleJSONKeepsUpstreamBytes(t *testing.T) {
	in := `{"meta":{"api-version":"1.1"},"name":"demo","versions":["1.0","2.0"],"files":[` +
		`{"filename":"demo-1.0.tar.gz","url":"https://files.example/packages/aa/demo-1.0.tar.gz","size":12345678901234567890,"yanked":false},` +
		`{"filename":"demo-2.0.tar.gz","url":"https://files.example/packages/bb/demo-2.0.tar.gz?a=1&b=<2>","hashes":{"sha256":"ab"}}]}`
	want := `{"meta":{"api-version":"1.1"},"name":"demo","versions":["1.0","2.0"],"files":[` +
		`{"filename":"demo-1.0.tar.gz","url":"https://proxy.example/pypi/packages/packages/aa/demo-1.0.tar.gz","size":12345678901234567890,"yanked":false},` +
		`{"filename":"demo-2.0.tar.gz","url":"https://proxy.example/pypi/packages/packages/bb/demo-2.0.tar.gz?a=1&b=<2>","hashes":{"sha256":"ab"}}]}`
	out, err := RewriteSimpleJSON([]byte(in), nil, simpleJSONOptions)
	if err != nil || string(out) != want {
		t.Errorf("RewriteSimpleJSON = %s, %v\nwant %s", out, err, want)
	}

	want = `{"meta":{"api-version":"1.1"},"name":"demo","versions":["1.0"],"files":[` +
		`{"filename":"demo-1.0.tar.gz","url":"https://proxy.example/pypi/packages/packages/aa/demo-1.0.tar.gz","size":12345678901234567890,"yanked":false}]}`
	out, err = RewriteSimpleJSON([]byte(in), map[string]bool{"2.0": true}, simpleJSONOptions)
	if err != nil || string(out) != want {
		t.Errorf("filtered RewriteSimpleJSON = %s, %v\nwant %s", out, err, want)
	}
}

func FuzzRewriteSimpleJSONMatchesDecoding(f *testing.F) {
	for _, body := range append(simpleJSONSeeds, unusualSimpleJSON...) {
		f.Add([]byte(body), true)
		f.Add([]byte(body), false)
	}
	f.Fuzz(func(t *testing.T, body []byte, filter bool) {
		var filtered map[string]bool
		if filter {
			filtered = map[string]bool{"2.0": true}
		}
		checkSimpleJSON(t, body, filtered)
	})
}

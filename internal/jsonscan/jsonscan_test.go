package jsonscan

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

func TestLookupJSONString(t *testing.T) {
	doc := []byte(`{
		"name": "demo",
		"versions": {
			"1.0.0": {"dist": {"tarball": "https://example.com/a.tgz", "shasum": "x"}},
			"2.0.0": {"readme": "a } tricky \" string ] with {brackets}", "dist": {"tarball": "https://example.com/b.tgz"}},
			"3.0.0": "not an object",
			"4.0.0": {"dist": {"tarball": 42}}
		},
		"time": {"1.0.0": "2020-01-01T00:00:00Z", "1.0.0": "2021-01-01T00:00:00Z"},
		"n": -1.5e3, "t": true, "z": null, "list": [1, {"a": []}, "]"]
	}`)

	cases := []struct {
		path   []string
		want   string
		wantOK bool
	}{
		{[]string{"versions", "1.0.0", "dist", "tarball"}, "https://example.com/a.tgz", true},
		{[]string{"versions", "2.0.0", "dist", "tarball"}, "https://example.com/b.tgz", true},
		{[]string{"versions", "3.0.0", "dist", "tarball"}, "", false},
		{[]string{"versions", "4.0.0", "dist", "tarball"}, "", false},
		{[]string{"versions", "9.9.9", "dist", "tarball"}, "", false},
		{[]string{"time", "1.0.0"}, "2021-01-01T00:00:00Z", true}, // last duplicate wins
		{[]string{"name"}, "demo", true},
		{[]string{"name", "x"}, "", false},
	}
	for _, c := range cases {
		got, ok, err := LookupString(doc, c.path...)
		if err != nil || ok != c.wantOK || got != c.want {
			t.Errorf("lookup %v = %q, %v, %v; want %q, %v", c.path, got, ok, err, c.want, c.wantOK)
		}
	}
}

func TestLookupJSONEscapedKey(t *testing.T) {
	doc := []byte(`{"versions": {"1.0.0": {"dist": {"tarball": "u"}}}}`)
	got, ok, err := LookupString(doc, "versions", "1.0.0", "dist", "tarball")
	if err != nil || !ok || got != "u" {
		t.Errorf("lookup = %q, %v, %v", got, ok, err)
	}
}

func TestLookupJSONMalformed(t *testing.T) {
	for _, doc := range []string{
		`{"versions": {"1.0.0": {"dist": `,
		`{"versions" {}}`,
		`{"versions": {"a": 1 "b": 2}}`,
		`{"a": "unterminated}`,
		`{"a": [1, 2}`,
	} {
		_, _, err := LookupString([]byte(doc), "versions", "1.0.0", "dist", "tarball")
		if !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", doc, err)
		}
	}
}

func TestForEachJSONMemberOffsets(t *testing.T) {
	doc := []byte(` { "a" : 1 , "b":{"c":[true,null]} ,"d":"x\"y" } `)
	var got [][2]string
	err := EachMember(doc, func(m Member) error {
		got = append(got, [2]string{string(m.Key(doc)), string(m.Value(doc))})
		return nil
	})
	want := [][2]string{{`"a"`, `1`}, {`"b"`, `{"c":[true,null]}`}, {`"d"`, `"x\"y"`}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("members = %v, %v", got, err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("member %d = %v, want %v", i, got[i], want[i])
		}
	}

	if err := EachMember([]byte(`[1]`), func(Member) error { return nil }); !errors.Is(err, ErrNotObject) {
		t.Errorf("array: err = %v, want ErrNotObject", err)
	}
	if err := EachMember([]byte(`{}`), func(Member) error { t.Error("called for empty object"); return nil }); err != nil {
		t.Errorf("empty object: err = %v", err)
	}
}

func TestEachKeyLoose(t *testing.T) {
	keys := func(doc string) ([]string, error) {
		var got []string
		err := EachKeyLoose([]byte(doc), func(key []byte) { got = append(got, string(key)) })
		return got, err
	}
	for doc, want := range map[string][]string{
		`{}`: nil,
		`{ "a" : 1 , "b":{"c":[true,{"x":"}"}]} ,"d":"x\"y" }`:                       {`"a"`, `"b"`, `"d"`},
		`{"a":tru,"b":[1,],"c":{"x":01,"y":"\q"},"d":{"k" 1},"e":"ctl` + "\n" + `"}`: {`"a"`, `"b"`, `"c"`, `"d"`, `"e"`},
		`{"a":[}}`: {`"a"`},
	} {
		if got, err := keys(doc); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: keys = %v, %v; want %v", doc, got, err, want)
		}
	}
	if _, err := keys(`[1]`); !errors.Is(err, ErrNotObject) {
		t.Errorf("array: err = %v, want ErrNotObject", err)
	}
	for _, doc := range []string{`{"a":1`, `{"a":[}`, `{"a":"unterminated}`, `{"a":{"b":1}`, `{"a" 1}`, `{a:1}`, `{"a":1 "b":2}`, `{"a":`, `{"a`} {
		if _, err := keys(doc); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", doc, err)
		}
	}
}

func TestWalkArrayNested(t *testing.T) {
	doc := []byte(` [ 1 , [ "a]" , [ ] ] , {"k":[2]} , "x" ] tail`)
	var got []string
	var visit func(start int) (int, error)
	visit = func(start int) (int, error) {
		if doc[start] == '[' {
			return WalkArray(doc, start, visit)
		}
		end, err := SkipValue(doc, start)
		if err == nil {
			got = append(got, string(doc[start:end]))
		}
		return end, err
	}
	end, err := WalkArray(doc, 0, visit)
	if err != nil || string(doc[end:]) != " tail" {
		t.Fatalf("end = %d, %v", end, err)
	}
	if want := []string{`1`, `"a]"`, `{"k":[2]}`, `"x"`}; !slices.Equal(got, want) {
		t.Errorf("elements = %v, want %v", got, want)
	}
	for _, bad := range []string{`{}`, `[1`, `[1,`, `[1,]`, `[,1]`, `[1 2]`, `[`} {
		doc = []byte(bad)
		if _, err := WalkArray(doc, 0, visit); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", bad, err)
		}
	}
}

func TestWalkObjectNested(t *testing.T) {
	doc := []byte(` { "a" : 1 , "b":{"c":[true,{"x":"}"}], "d" : {} } ,"e":"x\"y" } tail`)
	var got []string
	var visit func(keyStart, keyEnd, valStart int) (int, error)
	visit = func(keyStart, keyEnd, valStart int) (int, error) {
		got = append(got, string(doc[keyStart:keyEnd]))
		if doc[valStart] == '{' {
			return WalkObject(doc, valStart, visit)
		}
		return SkipValue(doc, valStart)
	}
	end, err := WalkObject(doc, 0, visit)
	if err != nil || string(doc[end:]) != " tail" {
		t.Fatalf("end = %d, %v", end, err)
	}
	if want := []string{`"a"`, `"b"`, `"c"`, `"d"`, `"e"`}; !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}

	if _, err := WalkObject([]byte(`[1]`), 0, visit); !errors.Is(err, ErrNotObject) {
		t.Errorf("array: err = %v, want ErrNotObject", err)
	}
	for _, bad := range []string{`{"a":1`, `{"a" 1}`, `{a:1}`, `{"a":1 "b":2}`, `{"a":`, `{"a": `, `{"a":{"b":`} {
		doc = []byte(bad)
		if _, err := WalkObject(doc, 0, visit); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", bad, err)
		}
	}
}

func TestWriteFilteredJSONObject(t *testing.T) {
	var out bytes.Buffer
	err := WriteFilteredObject(&out, []byte(`{"a": 1, "b": {"x": 2}, "c": 3}`), func(k string) bool { return k != "b" }, nil)
	if err != nil || out.String() != `{"a": 1,"c": 3}` {
		t.Errorf("filtered = %s, %v", out.String(), err)
	}
}

func TestForEachJSONElement(t *testing.T) {
	var got []string
	err := EachElement([]byte(` [ 1, "a,]", {"b": [2]} ,[] ] `), func(e []byte) error {
		got = append(got, string(e))
		return nil
	})
	want := []string{`1`, `"a,]"`, `{"b": [2]}`, `[]`}
	if err != nil || len(got) != len(want) {
		t.Fatalf("elements = %q, %v; want %q", got, err, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("element %d = %s, want %s", i, got[i], want[i])
		}
	}

	if err := EachElement([]byte(`[]`), func([]byte) error { t.Error("called for empty array"); return nil }); err != nil {
		t.Errorf("empty array: err = %v", err)
	}
	for _, bad := range []string{`{}`, `[1,`, `[1 2]`, `[1`} {
		if err := EachElement([]byte(bad), func([]byte) error { return nil }); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
}

func TestRewriteJSONMembers(t *testing.T) {
	obj := []byte(`{ "a": 1,  "b": [2], "c" : 3 }`)
	var out bytes.Buffer
	err := RewriteMembers(&out, obj, func(out *bytes.Buffer, m Member) (bool, error) {
		if !KeyIs(m.Key(obj), "b") {
			return false, nil
		}
		out.WriteString(`"B"`)
		return true, nil
	})
	if want := `{ "a": 1,  "b": "B", "c" : 3 }`; err != nil || out.String() != want {
		t.Errorf("rewritten = %s, %v; want %s", out.String(), err, want)
	}
}

func TestJSONStringIs(t *testing.T) {
	for raw, want := range map[string]bool{
		`"~dev"`:      true,
		`"~\u0064ev"`: true,
		`"~dev2"`:     false,
		`{"~dev":1}`:  false,
		`"`:           false,
		``:            false,
		`["~dev"]`:    false,
	} {
		if got := StringIs([]byte(raw), "~dev"); got != want {
			t.Errorf("StringIs(%s) = %v, want %v", raw, got, want)
		}
	}
}

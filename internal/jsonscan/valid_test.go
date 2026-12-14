package jsonscan

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

var validSeeds = []string{
	``, ` `, `null`, `true`, `false`, `nul`, `truex`, `0`, `-0`, `01`, `-`, `1.`, `1.5e+3`, `1e`, `1E-2`, `.5`, `+1`, `0x1`,
	`""`, `"a\"b"`, `"é"`, "\"\\" + "u00e9\"", "\"\\" + "u00E9\\" + "n\"", `"\ud800"`, `"\u12"`, `"\q"`, "\"a\tb\"", "\"caf\xe9\"", `"unterminated`, `"\`,
	`[]`, `[1,]`, `[,1]`, `[1 2]`, `[1,2]`, `[[]]`, `[}`, `{]`, `{}`, `{"a":1}`, `{"a":1,}`, `{"a" 1}`, `{a:1}`, `{"a":}`,
	`{"a":1}{`, `{"a":1} x`, ` {"a" : [ true , null , {"b":"}"} ] } `, `{"a":1,"a":2}`, `{"a":{"b":[1,{"c":"\\"}]}}`,
	"\xef\xbb\xbf{}", `[1]]`, `{"a":"b" "c":1}`, `{"a":tru}`, `[-]`, `[1e5,-0.0,2E+1]`, `{"":""}`, "[\x00]", `"a` + "\x7f" + `"`,
}

func FuzzValidMatchesEncodingJSON(f *testing.F) {
	for _, s := range validSeeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if got, want := Valid(data), json.Valid(data); got != want {
			t.Errorf("Valid(%q) = %v, json.Valid = %v", data, got, want)
		}
		// The same document read through nested WalkObject calls.
		var visit func(keyStart, keyEnd, valStart int) (int, error)
		visit = func(_, _, valStart int) (int, error) {
			if data[valStart] == '{' {
				return WalkObject(data, valStart, visit)
			}
			return SkipValue(data, valStart)
		}
		// The loose key walk reads any input without failing, and agrees with
		// the strict one on a well-formed object.
		var loose, strict [][]byte
		looseErr := EachKeyLoose(data, func(key []byte) { loose = append(loose, key) })
		start := skipJSONSpace(data, 0)
		if json.Valid(data) && start < len(data) && data[start] == '{' {
			_ = EachMember(data, func(m Member) error { strict = append(strict, m.Key(data)); return nil })
			if looseErr != nil || !slices.EqualFunc(loose, strict, bytes.Equal) {
				t.Errorf("EachKeyLoose(%q) = %q, %v; EachMember keys %q", data, loose, looseErr, strict)
			}
		}
		if start < len(data) && data[start] == '{' {
			end, err := WalkObject(data, start, visit)
			got := err == nil && skipJSONSpace(data, end) == len(data)
			// Each nested scan counts depth from where it starts, so the walk
			// may accept a deeper document than json.Valid does.
			if want := json.Valid(data); got != want && (want || len(data) < maxDepth) {
				t.Errorf("WalkObject(%q) valid = %v (%v), json.Valid = %v", data, got, err, want)
			}
		}
	})
}

func TestValidDepthLimit(t *testing.T) {
	for _, depth := range []int{maxDepth - 1, maxDepth, maxDepth + 1} {
		for _, open := range []string{"[", `{"a":`} {
			closer := "]"
			if open != "[" {
				closer = "}"
			}
			doc := []byte(strings.Repeat(open, depth) + "1" + strings.Repeat(closer, depth))
			if got, want := Valid(doc), json.Valid(doc); got != want {
				t.Errorf("depth %d of %q: Valid = %v, json.Valid = %v", depth, open, got, want)
			}
		}
	}
}

package config

import (
	"fmt"
	"strings"
	"testing"
	"unicode"
)

// alnum keeps letters and digits of s, lower-cased, or "x" when none remain.
func alnum(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
	if s == "" {
		return "x"
	}
	return s
}

// FuzzMavenUpstreamNestingSpellings writes a URL below another in spellings
// that reach the same place (default port, case, trailing dot, dot
// segments, '//', escapes) and fails when urlUnder misses one.
func FuzzMavenUpstreamNestingSpellings(f *testing.F) {
	f.Add("nexus.example.com", "repository", "releases", uint16(0))
	f.Add("nexus.example.com", "repository", "releases", uint16(0x1ff))
	f.Fuzz(func(t *testing.T, host, base, child string, spell uint16) {
		host, base, child = alnum(host)+".example.com", alnum(base), alnum(child)
		outer := "https://" + host + "/" + base
		if spell&(1<<7) != 0 {
			outer += "/"
		}
		h := host
		if spell&(1<<1) != 0 {
			h = strings.ToUpper(h)
		}
		if spell&(1<<2) != 0 {
			h += "."
		}
		if spell&1 != 0 {
			h += ":443"
		}
		p := "/" + base + "/" + child
		if spell&(1<<3) != 0 {
			p = "/" + base + "/./" + child
		}
		if spell&(1<<4) != 0 {
			p = "/" + base + "//" + child
		}
		if spell&(1<<5) != 0 {
			p = "/zz/.." + p
		}
		if spell&(1<<6) != 0 {
			p = strings.Replace(p, "/"+child, fmt.Sprintf("/%%%02X", child[0])+child[1:], 1)
		}
		scheme := "https"
		if spell&(1<<8) != 0 {
			scheme = "HTTPS"
		}
		inner := scheme + "://" + h + p
		if !urlUnder(inner, outer) {
			t.Fatalf("%s lies under %s, but urlUnder says no", inner, outer)
		}
		if urlUnder(outer, inner) {
			t.Fatalf("%s does not lie under %s, but urlUnder says yes", outer, inner)
		}
		if urlUnder("https://other-"+host+p, outer) {
			t.Fatalf("another host lies under %s", outer)
		}
	})
}

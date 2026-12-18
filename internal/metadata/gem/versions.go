package gem

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
)

// FilteredIndex describes a gem's cooldown-filtered compact index entry for
// rewriting RubyGems /versions lines without changing unrelated gems.
type FilteredIndex struct {
	SourceMD5 string
	MD5       string
	Withheld  map[string]struct{}
}

// IndexMD5 returns the lowercase hex MD5 digest of a compact /info/{gem} body,
// matching the checksum column in /versions.
func IndexMD5(body []byte) string {
	sum := md5.Sum(body)
	return hex.EncodeToString(sum[:])
}

type gemTrack struct {
	override        FilteredIndex
	lastLineIdx     int
	lastRowMD5      string
	lastRetainedIdx int
	anyChanged      bool
	skip            bool
}

// RewriteVersions rewrites RubyGems compact index /versions bytes using
// overrides keyed by gem name, returning body unchanged when no overrides
// apply, along with the names of overridden gems skipped because their final
// /versions checksum did not match override.SourceMD5.
func RewriteVersions(body []byte, overrides map[string]FilteredIndex) ([]byte, []string) {
	if len(overrides) == 0 || len(body) == 0 {
		return body, nil
	}

	bodyStart := compactIndexBodyStart(body)
	tracks, seenOrder := scanVersionTracks(body[bodyStart:], overrides)
	if len(tracks) == 0 {
		return body, nil
	}

	skipped, anyRewrite := validateVersionTracks(tracks, seenOrder)
	if !anyRewrite {
		return body, skipped
	}

	return writeRewrittenVersions(body, bodyStart, tracks), skipped
}

func scanVersionTracks(data []byte, overrides map[string]FilteredIndex) (map[string]*gemTrack, []string) {
	tracks := make(map[string]*gemTrack, len(overrides))
	seenOrder := make([]string, 0, len(overrides))

	scanLines(data, func(lineIdx int, line, _ []byte) {
		nameBytes, verBytes, md5Bytes, ok := parseVersionsLine(line)
		if !ok {
			return
		}
		ov, exists := overrides[string(nameBytes)]
		if !exists {
			return
		}
		name := string(nameBytes)
		tr, tracked := tracks[name]
		if !tracked {
			tr = &gemTrack{
				override:        ov,
				lastLineIdx:     -1,
				lastRetainedIdx: -1,
			}
			tracks[name] = tr
			seenOrder = append(seenOrder, name)
		}
		tr.lastLineIdx = lineIdx
		tr.lastRowMD5 = string(md5Bytes)

		kept, dropped := filterVersions(verBytes, ov.Withheld)
		if dropped {
			tr.anyChanged = true
		}
		if len(kept) > 0 {
			tr.lastRetainedIdx = lineIdx
		}
	})

	return tracks, seenOrder
}

func validateVersionTracks(tracks map[string]*gemTrack, seenOrder []string) ([]string, bool) {
	var skipped []string
	anyRewrite := false
	for _, name := range seenOrder {
		tr := tracks[name]
		if tr.override.SourceMD5 != "" && tr.lastRowMD5 != tr.override.SourceMD5 {
			tr.skip = true
			skipped = append(skipped, name)
			continue
		}
		if tr.anyChanged || (tr.lastRetainedIdx >= 0 && tr.lastRowMD5 != tr.override.MD5) {
			anyRewrite = true
		} else {
			tr.skip = true
		}
	}
	return skipped, anyRewrite
}

func writeRewrittenVersions(body []byte, bodyStart int, tracks map[string]*gemTrack) []byte {
	var out bytes.Buffer
	out.Grow(len(body))
	out.Write(body[:bodyStart])

	scanLines(body[bodyStart:], func(lineIdx int, line, eol []byte) {
		nameBytes, verBytes, md5Bytes, ok := parseVersionsLine(line)
		if !ok {
			out.Write(line)
			out.Write(eol)
			return
		}
		tr := tracks[string(nameBytes)]
		if tr == nil || tr.skip || (!tr.anyChanged && lineIdx != tr.lastRetainedIdx) {
			out.Write(line)
			out.Write(eol)
			return
		}
		writeVersionLine(&out, nameBytes, verBytes, md5Bytes, eol, tr, lineIdx)
	})

	return out.Bytes()
}

func writeVersionLine(out *bytes.Buffer, nameBytes, verBytes, md5Bytes, eol []byte, tr *gemTrack, lineIdx int) {
	kept, _ := filterVersions(verBytes, tr.override.Withheld)
	if len(kept) == 0 {
		return
	}
	out.Write(nameBytes)
	out.WriteByte(' ')
	for i, v := range kept {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(v)
	}
	out.WriteByte(' ')
	if lineIdx == tr.lastRetainedIdx && tr.override.MD5 != "" {
		out.WriteString(tr.override.MD5)
	} else {
		out.Write(md5Bytes)
	}
	out.Write(eol)
}

func compactIndexBodyStart(body []byte) int {
	pos := 0
	for pos < len(body) {
		nl := bytes.IndexByte(body[pos:], '\n')
		var line []byte
		var next int
		if nl < 0 {
			line = body[pos:]
			next = len(body)
		} else {
			line = body[pos : pos+nl]
			next = pos + nl + 1
		}
		if bytes.Equal(bytes.TrimSuffix(line, []byte{'\r'}), []byte("---")) {
			return next
		}
		pos = next
	}
	return 0
}

func scanLines(data []byte, fn func(lineIdx int, line, eol []byte)) {
	pos := 0
	lineIdx := 0
	for pos < len(data) {
		nl := bytes.IndexByte(data[pos:], '\n')
		if nl < 0 {
			line := data[pos:]
			var eol []byte
			if bytes.HasSuffix(line, []byte{'\r'}) {
				line = line[:len(line)-1]
				eol = data[len(data)-1:]
			}
			fn(lineIdx, line, eol)
			return
		}
		lineEnd := pos + nl
		eolStart := lineEnd
		if lineEnd > pos && data[lineEnd-1] == '\r' {
			eolStart = lineEnd - 1
		}
		fn(lineIdx, data[pos:eolStart], data[eolStart:lineEnd+1])
		pos = lineEnd + 1
		lineIdx++
	}
}

func parseVersionsLine(line []byte) (name, versions, checksum []byte, ok bool) {
	if len(line) == 0 {
		return nil, nil, nil, false
	}
	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return nil, nil, nil, false
	}
	rest := line[sp1+1:]
	sp2 := bytes.IndexByte(rest, ' ')
	if sp2 <= 0 || sp2+1 >= len(rest) {
		return nil, nil, nil, false
	}
	if bytes.IndexByte(rest[sp2+1:], ' ') >= 0 {
		return nil, nil, nil, false
	}
	return line[:sp1], rest[:sp2], rest[sp2+1:], true
}

func bareVersion(token []byte) string {
	if len(token) > 1 && token[0] == '-' {
		return string(token[1:])
	}
	return string(token)
}

func filterVersions(verBytes []byte, withheld map[string]struct{}) ([][]byte, bool) {
	var kept [][]byte
	dropped := false
	pos := 0
	for pos <= len(verBytes) {
		comma := bytes.IndexByte(verBytes[pos:], ',')
		var tok []byte
		if comma < 0 {
			tok = verBytes[pos:]
			pos = len(verBytes) + 1
		} else {
			tok = verBytes[pos : pos+comma]
			pos += comma + 1
		}
		if len(tok) == 0 {
			continue
		}
		if _, hide := withheld[bareVersion(tok)]; hide {
			dropped = true
			continue
		}
		kept = append(kept, tok)
	}
	return kept, dropped
}

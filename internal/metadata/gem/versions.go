package gem

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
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
	var out bytes.Buffer
	out.Grow(len(body))
	// Neither reading from nor writing to memory fails.
	skipped, _ := RewriteVersionsStream(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}, &out, overrides)
	return out.Bytes(), skipped
}

// RewriteVersionsStream is RewriteVersions for a document too large to hold
// in memory. It reads the document twice, opening it with open each time:
// which line of a gem carries its checksum is only known at the end.
func RewriteVersionsStream(open func() (io.ReadCloser, error), w io.Writer, overrides map[string]FilteredIndex) ([]string, error) {
	tracks := make(map[string]*gemTrack, len(overrides))
	seenOrder := make([]string, 0, len(overrides))
	// The header ends with the first "---" line. Without one there is none.
	bodyStart := 0
	err := readLines(open, func(lineIdx int, line, _ []byte) error {
		if bodyStart == 0 && string(line) == "---" {
			bodyStart = lineIdx + 1
			clear(tracks)
			seenOrder = seenOrder[:0]
			return nil
		}
		seenOrder = trackVersionsLine(tracks, seenOrder, lineIdx, line, overrides)
		return nil
	})
	if err != nil {
		return nil, err
	}
	skipped := validateVersionTracks(tracks, seenOrder)

	out := bufio.NewWriter(w)
	err = readLines(open, func(lineIdx int, line, eol []byte) error {
		if lineIdx >= bodyStart {
			if nameBytes, verBytes, md5Bytes, ok := parseVersionsLine(line); ok {
				tr := tracks[string(nameBytes)]
				if tr != nil && !tr.skip && (tr.anyChanged || lineIdx == tr.lastRetainedIdx) {
					return writeVersionLine(out, nameBytes, verBytes, md5Bytes, eol, tr, lineIdx)
				}
			}
		}
		_, _ = out.Write(line)
		_, err := out.Write(eol)
		return err
	})
	if err != nil {
		return nil, err
	}
	return skipped, out.Flush()
}

// trackVersionsLine notes line in the track of the gem it lists, when
// overrides has one, and returns seenOrder with the gem added the first time.
func trackVersionsLine(tracks map[string]*gemTrack, seenOrder []string, lineIdx int, line []byte, overrides map[string]FilteredIndex) []string {
	nameBytes, verBytes, md5Bytes, ok := parseVersionsLine(line)
	if !ok {
		return seenOrder
	}
	ov, exists := overrides[string(nameBytes)]
	if !exists {
		return seenOrder
	}
	name := string(nameBytes)
	tr, tracked := tracks[name]
	if !tracked {
		tr = &gemTrack{override: ov, lastRetainedIdx: -1}
		tracks[name] = tr
		seenOrder = append(seenOrder, name)
	}
	tr.lastRowMD5 = string(md5Bytes)

	kept, dropped := filterVersions(verBytes, ov.Withheld)
	if dropped {
		tr.anyChanged = true
	}
	if len(kept) > 0 {
		tr.lastRetainedIdx = lineIdx
	}
	return seenOrder
}

// validateVersionTracks marks the gems whose lines stay as they are, and
// returns those left alone because their checksum isn't the override's.
func validateVersionTracks(tracks map[string]*gemTrack, seenOrder []string) []string {
	var skipped []string
	for _, name := range seenOrder {
		tr := tracks[name]
		if tr.override.SourceMD5 != "" && tr.lastRowMD5 != tr.override.SourceMD5 {
			tr.skip = true
			skipped = append(skipped, name)
			continue
		}
		tr.skip = !tr.anyChanged && (tr.lastRetainedIdx < 0 || tr.lastRowMD5 == tr.override.MD5)
	}
	return skipped
}

// writeVersionLine writes a gem's line without its withheld versions, or
// nothing when none are left. out keeps its first error.
func writeVersionLine(out *bufio.Writer, nameBytes, verBytes, md5Bytes, eol []byte, tr *gemTrack, lineIdx int) error {
	kept, _ := filterVersions(verBytes, tr.override.Withheld)
	if len(kept) == 0 {
		return nil
	}
	_, _ = out.Write(nameBytes)
	_ = out.WriteByte(' ')
	for i, v := range kept {
		if i > 0 {
			_ = out.WriteByte(',')
		}
		_, _ = out.Write(v)
	}
	_ = out.WriteByte(' ')
	if lineIdx == tr.lastRetainedIdx && tr.override.MD5 != "" {
		_, _ = out.WriteString(tr.override.MD5)
	} else {
		_, _ = out.Write(md5Bytes)
	}
	_, err := out.Write(eol)
	return err
}

// readLines calls fn with each line of the document open opens and its line
// ending. Both are only valid until fn returns.
func readLines(open func() (io.ReadCloser, error), fn func(lineIdx int, line, eol []byte) error) error {
	in, err := open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	r := bufio.NewReader(in)
	var long []byte
	for lineIdx := 0; ; lineIdx++ {
		full, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			long = long[:0]
			for errors.Is(err, bufio.ErrBufferFull) {
				long = append(long, full...)
				full, err = r.ReadSlice('\n')
			}
			long = append(long, full...)
			full = long
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(full) > 0 {
			line := bytes.TrimSuffix(full, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})
			if err := fn(lineIdx, line, full[len(line):]); err != nil {
				return err
			}
		}
		if err != nil {
			return nil
		}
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

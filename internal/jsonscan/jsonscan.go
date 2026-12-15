// Package jsonscan walks a JSON document in place, reporting where
// object members sit as offsets into the original bytes. It lets a caller
// read or replace one value in a large metadata document without decoding the
// rest of it into Go values, which for an npm packument costs many times the
// document's size.
//
// Every value it passes over is checked against the JSON grammar, accepting
// what json.Valid accepts, so a document walked from its first byte to its
// last has been validated. A walk that stops early has only checked the part
// it read.
package jsonscan

import (
	"bytes"
	"encoding/json"
	"errors"
)

// ErrMalformed is returned when the document is not well-formed JSON.
var ErrMalformed = errors.New("malformed JSON")

// ErrNotObject is returned when a value expected to be an object is not.
var ErrNotObject = errors.New("JSON value is not an object")

// ErrStop is returned by a callback to end a walk early once it has
// found what it was looking for.
var ErrStop = errors.New("stop scanning")

// Member is one member of a JSON object as offsets into the bytes that
// were scanned. The key span includes its quotes.
type Member struct {
	KeyStart, KeyEnd int
	ValStart, ValEnd int
}

func (m Member) Key(data []byte) []byte   { return data[m.KeyStart:m.KeyEnd] }
func (m Member) Value(data []byte) []byte { return data[m.ValStart:m.ValEnd] }

func skipJSONSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// skipJSONString returns the index just past the string starting at data[i].
func skipJSONString(data []byte, i int) (int, error) {
	for j := i + 1; j < len(data); j++ {
		c := data[j]
		if !stringStop[c] {
			continue
		}
		switch c {
		case '"':
			return j + 1, nil
		case '\\':
			j++
			if j >= len(data) {
				return 0, ErrMalformed
			}
			switch data[j] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if len(data)-j <= hexDigits {
					return 0, ErrMalformed
				}
				for _, h := range data[j+1 : j+1+hexDigits] {
					if !isHex(h) {
						return 0, ErrMalformed
					}
				}
				j += hexDigits
			default:
				return 0, ErrMalformed
			}
		default:
			return 0, ErrMalformed // an unescaped control character
		}
	}
	return 0, ErrMalformed
}

const (
	hexDigits = 4
	// maxDepth is the nesting encoding/json accepts. It is counted from the
	// value a skip starts at, so a document read through nested WalkObject
	// calls may be that many levels deeper than encoding/json allows.
	maxDepth = 10000
)

// stringStop marks the bytes that end or interrupt a plain run inside a
// string: the closing quote, a backslash and the control characters.
var stringStop = func() (t [256]bool) {
	for c := range ' ' {
		t[c] = true
	}
	t['"'], t['\\'] = true, true
	return t
}()

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// skipJSONScalar returns the index just past the number, true, false or null
// starting at data[i]. The caller checks what follows it.
func skipJSONScalar(data []byte, i int) (int, error) {
	var literal string
	switch c := data[i]; {
	case c == 't':
		literal = "true"
	case c == 'f':
		literal = "false"
	case c == 'n':
		literal = "null"
	case c == '-' || isDigit(c):
		return skipJSONNumber(data, i)
	default:
		return 0, ErrMalformed
	}
	if len(data)-i < len(literal) || string(data[i:i+len(literal)]) != literal {
		return 0, ErrMalformed
	}
	return i + len(literal), nil
}

func skipJSONNumber(data []byte, i int) (int, error) {
	digits := func(j int) (int, bool) {
		start := j
		for j < len(data) && isDigit(data[j]) {
			j++
		}
		return j, j > start
	}
	j := i
	if data[j] == '-' {
		j++
	}
	if j < len(data) && data[j] == '0' {
		j++
	} else {
		var ok bool
		if j, ok = digits(j); !ok {
			return 0, ErrMalformed
		}
	}
	if j < len(data) && data[j] == '.' {
		var ok bool
		if j, ok = digits(j + 1); !ok {
			return 0, ErrMalformed
		}
	}
	if j < len(data) && (data[j] == 'e' || data[j] == 'E') {
		j++
		if j < len(data) && (data[j] == '+' || data[j] == '-') {
			j++
		}
		var ok bool
		if j, ok = digits(j); !ok {
			return 0, ErrMalformed
		}
	}
	return j, nil
}

// skipJSONContainer returns the index just past the object or array starting
// at data[i], checking the grammar of everything inside it.
func skipJSONContainer(data []byte, i int) (int, error) {
	var buf [64]byte
	stack := append(buf[:0], data[i]) // the brackets still open
	i++
	afterOpen := true
	for {
		end, kind, err := skipJSONElement(data, i, stack[len(stack)-1], afterOpen)
		if err != nil {
			return 0, err
		}
		i = end
		switch kind {
		case elementOpens:
			if len(stack) >= maxDepth {
				return 0, ErrMalformed
			}
			stack = append(stack, data[i-1])
			afterOpen = true
			continue
		case elementCloses:
			stack = stack[:len(stack)-1]
		}
		if i < len(data) && data[i] == ',' && len(stack) > 0 {
			i++ // the usual case, without the call
			afterOpen = false
			continue
		}
		if i, stack, err = closeJSONContainers(data, i, stack); err != nil {
			return 0, err
		}
		if len(stack) == 0 {
			return i, nil
		}
		afterOpen = false
	}
}

const (
	elementValue  = iota // a string, number or literal was read
	elementOpens         // a nested container opened
	elementCloses        // the container closed without another element
)

// closerOffset is the distance from '{' to '}' and from '[' to ']'.
const closerOffset = 2

// skipJSONElement reads what follows an opening bracket or a comma in a
// container opened by top, and returns the index just past it.
func skipJSONElement(data []byte, i int, top byte, afterOpen bool) (end, kind int, err error) {
	i = skipJSONSpace(data, i)
	if i >= len(data) {
		return 0, 0, ErrMalformed
	}
	if afterOpen && data[i] == top+closerOffset {
		return i + 1, elementCloses, nil
	}
	if top == '{' {
		if i, err = skipJSONKey(data, i); err != nil {
			return 0, 0, err
		}
	}
	switch data[i] {
	case '"':
		end, err = skipJSONString(data, i)
	case '{', '[':
		return i + 1, elementOpens, nil
	default:
		end, err = skipJSONScalar(data, i)
	}
	return end, elementValue, err
}

// skipJSONKey returns the index the value of the member at data[i] starts at.
func skipJSONKey(data []byte, i int) (int, error) {
	if data[i] != '"' {
		return 0, ErrMalformed
	}
	end, err := skipJSONString(data, i)
	if err != nil {
		return 0, err
	}
	i = skipJSONSpace(data, end)
	if i >= len(data) || data[i] != ':' {
		return 0, ErrMalformed
	}
	i = skipJSONSpace(data, i+1)
	if i >= len(data) {
		return 0, ErrMalformed
	}
	return i, nil
}

// closeJSONContainers reads what follows a value that ended at data[i]: the
// brackets closing the containers that end with it, then the comma before
// the next element, if any container is left open.
func closeJSONContainers(data []byte, i int, stack []byte) (int, []byte, error) {
	for len(stack) > 0 {
		i = skipJSONSpace(data, i)
		if i >= len(data) {
			return 0, nil, ErrMalformed
		}
		switch data[i] {
		case ',':
			return i + 1, stack, nil
		case stack[len(stack)-1] + closerOffset:
			stack = stack[:len(stack)-1]
			i++
		default:
			return 0, nil, ErrMalformed
		}
	}
	return i, stack, nil
}

// skipJSONValue returns the index just past the value starting at data[i].
func skipJSONValue(data []byte, i int) (int, error) {
	if i >= len(data) {
		return 0, ErrMalformed
	}
	switch data[i] {
	case '"':
		return skipJSONString(data, i)
	case '{', '[':
		return skipJSONContainer(data, i)
	default:
		return skipJSONScalar(data, i)
	}
}

// OnlySpace reports whether data holds nothing but JSON whitespace.
func OnlySpace(data []byte) bool { return skipJSONSpace(data, 0) == len(data) }

// Valid reports whether data is one JSON value with only whitespace around
// it, as json.Valid does.
func Valid(data []byte) bool {
	end, err := skipJSONValue(data, skipJSONSpace(data, 0))
	return err == nil && skipJSONSpace(data, end) == len(data)
}

// SkipValue returns the index just past the value starting at data[i].
func SkipValue(data []byte, i int) (int, error) { return skipJSONValue(data, i) }

// WalkObject visits the members of the object starting at data[i] and
// returns the index just past it. value is called with each key's span and
// the index its value starts at, and returns the index just past that value:
// from SkipValue to pass over it, or from a nested WalkObject to visit its
// members in the same pass.
func WalkObject(data []byte, i int, value func(keyStart, keyEnd, valStart int) (int, error)) (int, error) {
	i = skipJSONSpace(data, i)
	if i >= len(data) || data[i] != '{' {
		return 0, ErrNotObject
	}
	i = skipJSONSpace(data, i+1)
	if i < len(data) && data[i] == '}' {
		return i + 1, nil
	}
	for {
		if i >= len(data) || data[i] != '"' {
			return 0, ErrMalformed
		}
		keyEnd, err := skipJSONString(data, i)
		if err != nil {
			return 0, err
		}
		colon := skipJSONSpace(data, keyEnd)
		if colon >= len(data) || data[colon] != ':' {
			return 0, ErrMalformed
		}
		valStart := skipJSONSpace(data, colon+1)
		if valStart >= len(data) {
			return 0, ErrMalformed
		}
		valEnd, err := value(i, keyEnd, valStart)
		if err != nil {
			return 0, err
		}
		next := skipJSONSpace(data, valEnd)
		if next >= len(data) {
			return 0, ErrMalformed
		}
		switch data[next] {
		case ',':
			i = skipJSONSpace(data, next+1)
		case '}':
			return next + 1, nil
		default:
			return 0, ErrMalformed
		}
	}
}

// EachMember calls fn for each member of the object obj holds, in
// document order. It returns ErrNotObject if obj is not an object, and
// stops early with fn's error if fn returns one.
func EachMember(obj []byte, fn func(Member) error) error {
	_, err := WalkObject(obj, 0, func(keyStart, keyEnd, valStart int) (int, error) {
		valEnd, err := skipJSONValue(obj, valStart)
		if err != nil {
			return 0, err
		}
		return valEnd, fn(Member{KeyStart: keyStart, KeyEnd: keyEnd, ValStart: valStart, ValEnd: valEnd})
	})
	return err
}

// EachKeyLoose calls fn with each quoted key of the object obj holds,
// finding its way by quotes and brackets alone, so it also reads an object
// whose values are not well-formed. It is for classifying a document by the
// members it has; nothing it passes over has been checked.
func EachKeyLoose(obj []byte, fn func(key []byte)) error {
	i := skipJSONSpace(obj, 0)
	if i >= len(obj) || obj[i] != '{' {
		return ErrNotObject
	}
	i = skipJSONSpace(obj, i+1)
	if i < len(obj) && obj[i] == '}' {
		return nil
	}
	for {
		if i >= len(obj) || obj[i] != '"' {
			return ErrMalformed
		}
		keyEnd := looseString(obj, i)
		colon := skipJSONSpace(obj, keyEnd)
		if colon >= len(obj) || obj[colon] != ':' {
			return ErrMalformed
		}
		fn(obj[i:keyEnd])
		next := skipJSONSpace(obj, looseValue(obj, skipJSONSpace(obj, colon+1)))
		if next >= len(obj) {
			return ErrMalformed
		}
		switch obj[next] {
		case ',':
			i = skipJSONSpace(obj, next+1)
		case '}':
			return nil
		default:
			return ErrMalformed
		}
	}
}

// looseString returns the index just past the closing quote of the string
// starting at data[i], or len(data) when it has none.
func looseString(data []byte, i int) int {
	for j := i + 1; j < len(data); j++ {
		switch data[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(data)
}

// looseValue returns the index just past the value starting at data[i]: the
// bracket that balances an opening one, the end of a string, or the next
// delimiter after anything else. It returns len(data) when the value runs off
// the end.
func looseValue(data []byte, i int) int {
	if i >= len(data) {
		return len(data)
	}
	switch data[i] {
	case '"':
		return looseString(data, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(data); j++ {
			switch data[j] {
			case '"':
				j = looseString(data, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
	default:
		for j := i; j < len(data); j++ {
			switch data[j] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return j
			}
		}
	}
	return len(data)
}

// EachElement calls fn with each element of the array arr holds, in
// order, and stops early with fn's error if fn returns one.
func EachElement(arr []byte, fn func(element []byte) error) error {
	_, err := WalkArray(arr, 0, func(start int) (int, error) {
		end, err := skipJSONValue(arr, start)
		if err != nil {
			return 0, err
		}
		return end, fn(arr[start:end])
	})
	return err
}

// WalkArray visits the elements of the array starting at data[i] and returns
// the index just past it. element is called with the index each element
// starts at and returns the index just past it: from SkipValue to pass over
// it, or from a nested WalkObject or WalkArray to visit it in the same pass.
func WalkArray(data []byte, i int, element func(start int) (int, error)) (int, error) {
	i = skipJSONSpace(data, i)
	if i >= len(data) || data[i] != '[' {
		return 0, ErrMalformed
	}
	i = skipJSONSpace(data, i+1)
	if i < len(data) && data[i] == ']' {
		return i + 1, nil
	}
	for {
		if i >= len(data) {
			return 0, ErrMalformed
		}
		end, err := element(i)
		if err != nil {
			return 0, err
		}
		next := skipJSONSpace(data, end)
		if next >= len(data) {
			return 0, ErrMalformed
		}
		switch data[next] {
		case ',':
			i = skipJSONSpace(data, next+1)
		case ']':
			return next + 1, nil
		default:
			return 0, ErrMalformed
		}
	}
}

// RewriteMembers copies the object obj holds to out byte for byte,
// except that rewrite may write a member's value itself. It returns true
// when it did; otherwise the original value is copied.
func RewriteMembers(out *bytes.Buffer, obj []byte, rewrite func(out *bytes.Buffer, m Member) (bool, error)) error {
	copied := 0
	err := EachMember(obj, func(m Member) error {
		out.Write(obj[copied:m.ValStart])
		copied = m.ValStart
		rewritten, err := rewrite(out, m)
		if rewritten {
			copied = m.ValEnd
		}
		return err
	})
	out.Write(obj[copied:])
	return err
}

// Key decodes a quoted key as EachMember reports it.
func Key(raw []byte) (string, error) {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1 : len(raw)-1]), nil
	}
	var key string
	err := json.Unmarshal(raw, &key)
	return key, err
}

// KeyIs reports whether a quoted key decodes to name.
func KeyIs(raw []byte, name string) bool {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw[1:len(raw)-1]) == name
	}
	key, err := Key(raw)
	return err == nil && key == name
}

// StringIs reports whether raw is a JSON string that decodes to s.
func StringIs(raw []byte, s string) bool {
	return len(raw) >= 2 && raw[0] == '"' && KeyIs(raw, s)
}

// FindMember returns the member of obj named name. When the key repeats,
// the last one wins, as it does for JSON.parse and encoding/json.
func FindMember(obj []byte, name string) (Member, bool, error) {
	var found Member
	ok := false
	err := EachMember(obj, func(m Member) error {
		if KeyIs(m.Key(obj), name) {
			found, ok = m, true
		}
		return nil
	})
	return found, ok, err
}

// Lookup follows path through nested objects in doc and returns the
// value at its end. It returns nil and no error when a key along the path is
// missing or names something other than an object.
func Lookup(doc []byte, path ...string) ([]byte, error) {
	value := doc
	for _, name := range path {
		m, ok, err := FindMember(value, name)
		if errors.Is(err, ErrNotObject) {
			return nil, nil
		}
		if err != nil || !ok {
			return nil, err
		}
		value = m.Value(value)
	}
	return value, nil
}

// LookupString is Lookup for a string value. ok is false when the
// value is missing or is not a string.
func LookupString(doc []byte, path ...string) (string, bool, error) {
	raw, err := Lookup(doc, path...)
	if err != nil || len(raw) == 0 || raw[0] != '"' {
		return "", false, err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false, err
	}
	return s, true, nil
}

// WriteFilteredObject writes the object obj holds, keeping the members
// whose decoded key keep accepts, followed by extra string members.
func WriteFilteredObject(out *bytes.Buffer, obj []byte, keep func(string) bool, extra [][2]string) error {
	out.WriteByte('{')
	first := true
	err := EachMember(obj, func(m Member) error {
		key, err := Key(m.Key(obj))
		if err != nil {
			return err
		}
		if !keep(key) {
			return nil
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(obj[m.KeyStart:m.ValEnd])
		return nil
	})
	for _, member := range extra {
		if !first {
			out.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(member[0])
		value, _ := json.Marshal(member[1])
		out.Write(key)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return err
}

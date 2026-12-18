package partition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// names holds the two spellings protojson uses for one field: the proto field
// name (UseProtoNames) and the lowerCamelCase JSON name.
type names struct{ snake, camel string }

func (n names) isZero() bool { return n.snake == "" }

// matches reports whether an object key, given as the raw bytes between its
// quotes, is this field.
func (n names) matches(key []byte, escaped bool) bool {
	if n.isZero() {
		return false
	}
	if escaped {
		k, err := unescape(key)
		return err == nil && (k == n.snake || k == n.camel)
	}
	return string(key) == n.snake || string(key) == n.camel
}

type syntaxError struct {
	msg    string
	offset int
}

func (e *syntaxError) Error() string { return fmt.Sprintf("%s at offset %d", e.msg, e.offset) }

// scanner walks a JSON document once, extracting a few string members and
// skipping everything else without decoding it. Strings are skipped with
// bytes.IndexByte and nested values are skipped iteratively, so the cost is
// close to a memory scan and no input can exhaust the stack.
type scanner struct {
	data []byte
	pos  int
}

func (s *scanner) fail(msg string) error {
	return &syntaxError{msg: msg, offset: s.pos}
}

// extract returns the run id and id described by ex. Absent or null fields,
// and an absent or null container, yield empty strings.
func (s *scanner) extract(ex extraction) (string, string, error) {
	if s.peek() != '{' {
		return "", "", s.fail("expected a JSON object")
	}
	s.pos++
	if ex.container.isZero() {
		return s.fields(ex)
	}
	for first := true; ; first = false {
		key, escaped, done, err := s.nextMember(first)
		if err != nil {
			return "", "", err
		}
		if done {
			return "", "", nil
		}
		if !ex.container.matches(key, escaped) {
			if err := s.skipValue(); err != nil {
				return "", "", err
			}
			continue
		}
		switch s.peek() {
		case '{':
			s.pos++
			return s.fields(ex)
		case 'n':
			return "", "", s.literal("null")
		}
		return "", "", s.fail("expected an object for " + ex.container.snake)
	}
}

// fields scans the members of the object whose opening brace was consumed and
// stops as soon as every wanted field has been seen.
func (s *scanner) fields(ex extraction) (string, string, error) {
	var runID, id string
	haveRun, haveID := false, ex.id.isZero()
	for first := true; ; first = false {
		key, escaped, done, err := s.nextMember(first)
		if err != nil {
			return "", "", err
		}
		if done {
			return runID, id, nil
		}
		switch {
		case !haveRun && ex.runID.matches(key, escaped):
			runID, err = s.stringValue()
			haveRun = true
		case !haveID && ex.id.matches(key, escaped):
			id, err = s.stringValue()
			haveID = true
		default:
			err = s.skipValue()
		}
		if err != nil {
			return "", "", err
		}
		if haveRun && haveID {
			return runID, id, nil
		}
	}
}

// nextMember advances to the next member of the object being scanned and
// returns its raw name, leaving the scanner at the member's value. done
// reports that the closing brace was consumed instead.
func (s *scanner) nextMember(first bool) (key []byte, escaped, done bool, err error) {
	switch c := s.peek(); {
	case c == '}':
		s.pos++
		return nil, false, true, nil
	case !first && c == ',':
		s.pos++
	case !first:
		return nil, false, false, s.fail("expected ',' or '}'")
	}
	if s.peek() != '"' {
		return nil, false, false, s.fail("expected an object key")
	}
	key, escaped, err = s.readString()
	if err != nil {
		return nil, false, false, err
	}
	if s.peek() != ':' {
		return nil, false, false, s.fail("expected ':'")
	}
	s.pos++
	return key, escaped, false, nil
}

// stringValue consumes a string value; null reads as the empty string. The
// result is what encoding/json would decode: strings without escapes and with
// valid UTF-8 are copied as they are, all others are decoded by encoding/json.
func (s *scanner) stringValue() (string, error) {
	switch s.peek() {
	case '"':
		raw, escaped, err := s.readString()
		if err != nil {
			return "", err
		}
		if !escaped && utf8.Valid(raw) {
			return string(raw), nil
		}
		v, err := unescape(raw)
		if err != nil {
			return "", s.fail("invalid string")
		}
		return v, nil
	case 'n':
		return "", s.literal("null")
	}
	return "", s.fail("expected a string")
}

func (s *scanner) literal(lit string) error {
	end := s.pos + len(lit)
	if end > len(s.data) || string(s.data[s.pos:end]) != lit {
		return s.fail("invalid literal")
	}
	s.pos = end
	return nil
}

// skipValue consumes one value of any type without decoding it.
func (s *scanner) skipValue() error {
	switch c := s.peek(); {
	case c == '"':
		_, _, err := s.scanString()
		return err
	case c == '{' || c == '[':
		return s.skipComposite()
	case c == '-' || c >= '0' && c <= '9' || c == 't' || c == 'f' || c == 'n':
		for s.pos < len(s.data) {
			switch s.data[s.pos] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return nil
			}
			s.pos++
		}
		return nil
	}
	return s.fail("expected a JSON value")
}

// skipComposite consumes an object or array, tracking nesting depth and
// ignoring brackets inside strings.
func (s *scanner) skipComposite() error {
	start := s.pos
	depth := 0
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case '"':
			if _, _, err := s.scanString(); err != nil {
				return err
			}
			continue
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				s.pos++
				return nil
			}
		}
		s.pos++
	}
	s.pos = start
	return s.fail("unterminated object or array")
}

// readString consumes the string whose opening quote is at the current
// position. It returns the raw bytes between the quotes and whether they
// contain escape sequences.
func (s *scanner) readString() (raw []byte, escaped bool, err error) {
	start, end, err := s.scanString()
	if err != nil {
		return nil, false, err
	}
	raw = s.data[start:end]
	return raw, bytes.IndexByte(raw, '\\') >= 0, nil
}

// scanString consumes the string whose opening quote is at the current
// position and returns the bounds of its contents. A quote ends the string
// unless an odd number of backslashes precedes it.
func (s *scanner) scanString() (start, end int, err error) {
	open := s.pos
	start = open + 1
	s.pos = start
	for {
		i := bytes.IndexByte(s.data[s.pos:], '"')
		if i < 0 {
			s.pos = open
			return 0, 0, s.fail("unterminated string")
		}
		end = s.pos + i
		backslashes := 0
		for j := end - 1; j >= start && s.data[j] == '\\'; j-- {
			backslashes++
		}
		s.pos = end + 1
		if backslashes%2 == 0 {
			return start, end, nil
		}
	}
}

// peek returns the next byte that is not JSON whitespace without consuming
// it, or 0 at the end of the input.
func (s *scanner) peek() byte {
	for s.pos < len(s.data) {
		switch c := s.data[s.pos]; c {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return c
		}
	}
	return 0
}

// unescape decodes the contents of a JSON string that has escape sequences,
// exactly as encoding/json does.
func unescape(raw []byte) (string, error) {
	quoted := make([]byte, 0, len(raw)+2)
	quoted = append(quoted, '"')
	quoted = append(quoted, raw...)
	quoted = append(quoted, '"')
	var v string
	if err := json.Unmarshal(quoted, &v); err != nil {
		return "", err
	}
	return v, nil
}

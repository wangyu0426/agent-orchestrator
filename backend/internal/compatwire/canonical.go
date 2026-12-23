package compatwire

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxJSONDepth   = 32
	maxSafeInteger = 1<<53 - 1

	digestPrefix          = "sha256:"
	digestDomainBody      = "ao-local-wire/v1/body\n"
	digestDomainReference = "ao-local-wire/v1/reference\n"
	digestDomainOperation = "ao-local-wire/v1/operation\n"
)

// Canonicalize returns the one canonical encoding of a JSON value: no
// insignificant whitespace, object keys in ascending UTF-8 byte order, minimal
// string escapes and plain decimal integers. It rejects input that different
// parsers could read differently: duplicate keys, invalid UTF-8, unpaired
// surrogate escapes, non-integers and integers beyond 2^53-1.
func Canonicalize(data []byte) ([]byte, error) {
	value, err := parseStrict(data)
	if err != nil {
		return nil, err
	}
	return appendCanonical(nil, value), nil
}

func parseStrict(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("invalid UTF-8")
	}
	if err := checkSurrogates(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	value, err := parseValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON value")
	}
	return value, nil
}

func parseValue(dec *json.Decoder, depth int) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case json.Number:
		return parseInteger(v.String())
	case json.Delim:
		if depth >= maxJSONDepth {
			return nil, fmt.Errorf("nesting exceeds %d levels", maxJSONDepth)
		}
		if v == '[' {
			return parseArray(dec, depth)
		}
		return parseObject(dec, depth)
	default:
		return v, nil // string, bool or nil
	}
}

func parseArray(dec *json.Decoder, depth int) (any, error) {
	list := []any{}
	for dec.More() {
		item, err := parseValue(dec, depth+1)
		if err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	_, err := dec.Token()
	return list, err
}

func parseObject(dec *json.Decoder, depth int) (any, error) {
	object := map[string]any{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("object key is not a string")
		}
		if _, exists := object[key]; exists {
			return nil, fmt.Errorf("duplicate object key %q", key)
		}
		if object[key], err = parseValue(dec, depth+1); err != nil {
			return nil, err
		}
	}
	_, err := dec.Token()
	return object, err
}

func parseInteger(text string) (int64, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || text == "-0" || n > maxSafeInteger || n < -maxSafeInteger {
		return 0, fmt.Errorf("number %.32q is not an integer within 2^53-1", text)
	}
	return n, nil
}

// checkSurrogates rejects unpaired \uD800-\uDFFF escapes. encoding/json would
// replace them with U+FFFD, giving different inputs the same digest. Syntax
// errors are left for the decoder to report.
func checkSurrogates(data []byte) error {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		unit, ok := escapedUnit(data[i:])
		if !ok {
			i++ // skip the escaped byte, which may itself be a backslash
			continue
		}
		i += 5
		if unit < 0xD800 || unit > 0xDFFF {
			continue
		}
		low, ok := escapedUnit(data[i+1:])
		if unit > 0xDBFF || !ok || low < 0xDC00 || low > 0xDFFF {
			return errors.New("unpaired surrogate escape")
		}
		i += 6
	}
	return nil
}

func escapedUnit(data []byte) (uint64, bool) {
	if len(data) < 6 || data[0] != '\\' || data[1] != 'u' {
		return 0, false
	}
	unit, err := strconv.ParseUint(string(data[2:6]), 16, 16)
	return unit, err == nil
}

func appendCanonical(out []byte, value any) []byte {
	switch v := value.(type) {
	case nil:
		return append(out, "null"...)
	case bool:
		return strconv.AppendBool(out, v)
	case int64:
		return strconv.AppendInt(out, v, 10)
	case string:
		return appendCanonicalString(out, v)
	case []any:
		out = append(out, '[')
		for i, item := range v {
			if i > 0 {
				out = append(out, ',')
			}
			out = appendCanonical(out, item)
		}
		return append(out, ']')
	case map[string]any:
		out = append(out, '{')
		for i, key := range sortedKeys(v) {
			if i > 0 {
				out = append(out, ',')
			}
			out = append(appendCanonicalString(out, key), ':')
			out = appendCanonical(out, v[key])
		}
		return append(out, '}')
	default:
		panic(fmt.Sprintf("compatwire: parseStrict produced %T", value))
	}
}

func appendCanonicalString(out []byte, s string) []byte {
	const short = "\b\t\n\f\r"
	const letters = "btnfr"
	out = append(out, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"' || c == '\\':
			out = append(out, '\\', c)
		case c >= 0x20:
			out = append(out, c)
		default:
			if at := strings.IndexByte(short, c); at >= 0 {
				out = append(out, '\\', letters[at])
			} else {
				out = fmt.Appendf(out, `\u%04x`, c)
			}
		}
	}
	return append(out, '"')
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func digest(domain string, canonical []byte) string {
	h := sha256.New()
	_, _ = io.WriteString(h, domain)
	_, _ = h.Write(canonical)
	return digestPrefix + hex.EncodeToString(h.Sum(nil))
}

func validDigest(s string) bool {
	return strings.HasPrefix(s, digestPrefix) && isLowerHex(s[len(digestPrefix):], sha256.Size*2)
}

func isLowerHex(s string, length int) bool {
	return len(s) == length && strings.Trim(s, "0123456789abcdef") == ""
}

// encodeControl returns the canonical encoding of a protocol message.
func encodeControl(message any) ([]byte, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, reject(CodeMalformed, "encode: %v", err)
	}
	canonical, err := Canonicalize(raw)
	if err != nil {
		return nil, reject(CodeMalformed, "encode: %v", err)
	}
	return canonical, nil
}

// decodeControl decodes a protocol message. Keys outside the opaque body must
// be lowercase ASCII names, because encoding/json matches field names without
// regard to case. With strict set, unknown fields are rejected too.
func decodeControl(payload []byte, strict bool, message any) error {
	tree, err := parseStrict(payload)
	if err != nil {
		return reject(CodeMalformed, "%v", err)
	}
	object, ok := tree.(map[string]any)
	if !ok {
		return reject(CodeMalformed, "message is not an object")
	}
	for key, value := range object {
		if !validName(key) {
			return reject(CodeMalformed, "invalid field name %.64q", key)
		}
		if key == "body" {
			continue
		}
		if err := checkControlValue(value); err != nil {
			return err
		}
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(message); err != nil {
		return reject(CodeMalformed, "%v", err)
	}
	return nil
}

func checkControlValue(value any) error {
	switch v := value.(type) {
	case nil:
		return reject(CodeMalformed, "null field; omit it instead")
	case []any:
		for _, item := range v {
			if err := checkControlValue(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, item := range v {
			if !validName(key) {
				return reject(CodeMalformed, "invalid field name %.64q", key)
			}
			if err := checkControlValue(item); err != nil {
				return err
			}
		}
	}
	return nil
}

// validName accepts protocol names: a lowercase letter, then lowercase letters,
// digits, '.', '_' or '-', at most 64 bytes.
func validName(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-'
	})
}

// validToken accepts opaque identifiers: 1 to 256 printable ASCII bytes with no
// spaces.
func validToken(s string) bool {
	return s != "" && len(s) <= 256 && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e })
}

package businessdata

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf16"
	"unicode/utf8"
)

// Strict, bounded JSON value tree used at every typed decode boundary.
// encoding/json alone accepts duplicate object keys and silently replaces
// invalid UTF-8 and lone surrogate escapes, so the contract requires this
// stricter front end.
type jsonKind uint8

const (
	kindNull jsonKind = iota
	kindBool
	kindNumber
	kindString
	kindArray
	kindObject
)

// Limits for the generic JSON tree. The DSL adds its own leaf/depth bounds on
// top of these.
const (
	maxJSONDepth = 32
	maxJSONNodes = 8192
	maxNumberLen = 512
)

type jsonMember struct {
	Key   string
	Value *jsonNode
}

type jsonNode struct {
	kind jsonKind
	b    bool
	num  string
	str  string
	arr  []*jsonNode
	obj  []jsonMember
}

type jsonParser struct {
	data   []byte
	pos    int
	nodes  int
	depth  int
	strict bool
}

// parseStrictJSON parses raw as a single UTF-8 JSON value with no trailing
// data, rejecting duplicate object keys, invalid escape sequences, lone
// surrogate escapes, non-JSON whitespace and inputs above the generic node,
// depth and number-literal limits.
func parseStrictJSON(raw []byte) (*jsonNode, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("json: invalid UTF-8")
	}
	p := &jsonParser{data: raw, strict: true}
	p.skipSpace()
	node, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.data) {
		return nil, fmt.Errorf("json: trailing data")
	}
	return node, nil
}

func (p *jsonParser) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *jsonParser) parseValue() (*jsonNode, error) {
	if p.pos >= len(p.data) {
		return nil, fmt.Errorf("json: unexpected end")
	}
	p.nodes++
	if p.nodes > maxJSONNodes {
		return nil, fmt.Errorf("json: too many nodes")
	}
	c := p.data[p.pos]
	switch {
	case c == '{':
		return p.parseObject()
	case c == '[':
		return p.parseArray()
	case c == '"':
		s, err := p.parseString()
		if err != nil {
			return nil, err
		}
		return &jsonNode{kind: kindString, str: s}, nil
	case c == 't':
		if err := p.expectLiteral("true"); err != nil {
			return nil, err
		}
		return &jsonNode{kind: kindBool, b: true}, nil
	case c == 'f':
		if err := p.expectLiteral("false"); err != nil {
			return nil, err
		}
		return &jsonNode{kind: kindBool, b: false}, nil
	case c == 'n':
		if err := p.expectLiteral("null"); err != nil {
			return nil, err
		}
		return &jsonNode{kind: kindNull}, nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.parseNumber()
	default:
		return nil, fmt.Errorf("json: unexpected character")
	}
}

func (p *jsonParser) expectLiteral(lit string) error {
	if len(p.data)-p.pos < len(lit) || string(p.data[p.pos:p.pos+len(lit)]) != lit {
		return fmt.Errorf("json: invalid literal")
	}
	p.pos += len(lit)
	return nil
}

func (p *jsonParser) enter() error {
	p.depth++
	if p.depth > maxJSONDepth {
		return fmt.Errorf("json: nesting too deep")
	}
	return nil
}

func (p *jsonParser) parseObject() (*jsonNode, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	p.pos++ // '{'
	node := &jsonNode{kind: kindObject}
	p.skipSpace()
	if p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++
		return node, nil
	}
	seen := make(map[string]struct{})
	for {
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return nil, fmt.Errorf("json: object key must be a string")
		}
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("json: duplicate object key")
		}
		seen[key] = struct{}{}
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return nil, fmt.Errorf("json: missing colon")
		}
		p.pos++
		p.skipSpace()
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		node.obj = append(node.obj, jsonMember{Key: key, Value: value})
		p.skipSpace()
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("json: unterminated object")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return node, nil
		default:
			return nil, fmt.Errorf("json: expected comma or brace")
		}
	}
}

func (p *jsonParser) parseArray() (*jsonNode, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	p.pos++ // '['
	node := &jsonNode{kind: kindArray}
	p.skipSpace()
	if p.pos < len(p.data) && p.data[p.pos] == ']' {
		p.pos++
		return node, nil
	}
	for {
		p.skipSpace()
		value, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		node.arr = append(node.arr, value)
		p.skipSpace()
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("json: unterminated array")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			return node, nil
		default:
			return nil, fmt.Errorf("json: expected comma or bracket")
		}
	}
}

func (p *jsonParser) parseString() (string, error) {
	if p.pos >= len(p.data) || p.data[p.pos] != '"' {
		return "", fmt.Errorf("json: expected string")
	}
	p.pos++
	var out []byte
	for p.pos < len(p.data) {
		c := p.data[p.pos]
		switch {
		case c == '"':
			p.pos++
			return string(out), nil
		case c == '\\':
			p.pos++
			if p.pos >= len(p.data) {
				return "", fmt.Errorf("json: unterminated escape")
			}
			esc := p.data[p.pos]
			p.pos++
			switch esc {
			case '"', '\\', '/':
				out = append(out, esc)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r, err := p.parseUnicodeEscape()
				if err != nil {
					return "", err
				}
				out = utf8.AppendRune(out, r)
			default:
				return "", fmt.Errorf("json: invalid escape")
			}
		case c < 0x20:
			return "", fmt.Errorf("json: unescaped control character")
		default:
			// Raw UTF-8 was validated for the whole input up front.
			out = append(out, c)
			p.pos++
		}
	}
	return "", fmt.Errorf("json: unterminated string")
}

func (p *jsonParser) parseHex4() (rune, error) {
	if len(p.data)-p.pos < 4 {
		return 0, fmt.Errorf("json: truncated unicode escape")
	}
	var r rune
	for i := 0; i < 4; i++ {
		c := p.data[p.pos+i]
		var v rune
		switch {
		case c >= '0' && c <= '9':
			v = rune(c - '0')
		case c >= 'a' && c <= 'f':
			v = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v = rune(c-'A') + 10
		default:
			return 0, fmt.Errorf("json: invalid hex escape")
		}
		r = r<<4 | v
	}
	p.pos += 4
	return r, nil
}

func (p *jsonParser) parseUnicodeEscape() (rune, error) {
	first, err := p.parseHex4()
	if err != nil {
		return 0, err
	}
	if utf16.IsSurrogate(first) {
		if first >= 0xDC00 {
			return 0, fmt.Errorf("json: lone low surrogate")
		}
		if len(p.data)-p.pos < 2 || p.data[p.pos] != '\\' || p.data[p.pos+1] != 'u' {
			return 0, fmt.Errorf("json: lone high surrogate")
		}
		p.pos += 2
		second, err := p.parseHex4()
		if err != nil {
			return 0, err
		}
		if second < 0xDC00 || second > 0xDFFF {
			return 0, fmt.Errorf("json: invalid surrogate pair")
		}
		return utf16.DecodeRune(first, second), nil
	}
	return first, nil
}

func (p *jsonParser) parseNumber() (*jsonNode, error) {
	start := p.pos
	if p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return nil, fmt.Errorf("json: invalid number")
	}
	switch {
	case p.data[p.pos] == '0':
		p.pos++
	case p.data[p.pos] >= '1' && p.data[p.pos] <= '9':
		p.pos++
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	default:
		return nil, fmt.Errorf("json: invalid number")
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		digits := 0
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
			digits++
		}
		if digits == 0 {
			return nil, fmt.Errorf("json: invalid number fraction")
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		digits := 0
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
			digits++
		}
		if digits == 0 {
			return nil, fmt.Errorf("json: invalid number exponent")
		}
	}
	if p.pos-start > maxNumberLen {
		return nil, fmt.Errorf("json: number literal too long")
	}
	return &jsonNode{kind: kindNumber, num: string(p.data[start:p.pos])}, nil
}

// Typed getters. They return errors with fixed, non-sensitive messages that
// callers translate into contract error codes.

func (n *jsonNode) member(key string) (*jsonNode, bool) {
	if n == nil || n.kind != kindObject {
		return nil, false
	}
	for i := range n.obj {
		if n.obj[i].Key == key {
			return n.obj[i].Value, true
		}
	}
	return nil, false
}

// ensureOnlyKeys rejects any object member not in the allowlist.
func (n *jsonNode) ensureOnlyKeys(allowed ...string) error {
	if n == nil || n.kind != kindObject {
		return fmt.Errorf("expected object")
	}
	for _, m := range n.obj {
		ok := false
		for _, a := range allowed {
			if m.Key == a {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("unknown key")
		}
	}
	return nil
}

// decodeStrictObject decodes raw into dst (a struct) through the strict tree
// front end and encoding/json with DisallowUnknownFields. Numbers are kept
// exact via UseNumber. null values for non-nullable destinations must be
// rejected by ValidatePolicyJSON explicitly before calling this helper.
func decodeStrictObject(raw []byte, dst any) error {
	if _, err := parseStrictJSON(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode object: %w", err)
	}
	return nil
}

package repository

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// ErrWikiInteractiveOrigin is a fixed safe read error. It never embeds the
// rejected URL or host: malformed or ambiguous browser-special URLs must not
// become an external exemption or trigger broad rewriting of unrelated links.
var ErrWikiInteractiveOrigin = errors.New("wiki interactive URL origin is unsupported")

const (
	wikiOriginMaxHostBytes  = 253
	wikiOriginMaxTokenBytes = 64
)

// The profile is the separately reviewed UTS #46 configuration for this
// boundary. Later options override earlier ones, so CheckHyphens(false) and
// StrictDomainName(false) intentionally follow MapForLookup/ValidateLabels.
var wikiOriginIDNAProfile = idna.New(
	idna.MapForLookup(),
	idna.Transitional(false),
	idna.StrictDomainName(false),
	idna.ValidateLabels(true),
	idna.CheckHyphens(false),
	idna.CheckJoiners(true),
	idna.VerifyDNSLength(false),
	idna.BidiRule(),
)

type wikiOriginTuple struct {
	scheme string
	host   string
	port   int
}

func (o wikiOriginTuple) String() string {
	value := o.scheme + "://" + o.host
	if o.port >= 0 && o.port != wikiOriginDefaultPort(o.scheme) {
		value += ":" + strconv.Itoa(o.port)
	}
	return value
}

func wikiOriginDefaultPort(scheme string) int {
	switch scheme {
	case "http":
		return 80
	case "https":
		return 443
	default:
		return 0
	}
}

// wikiCanonicalOrigin parses one absolute http(s) URL into its serialized
// browser origin. Paths, queries, fragments and userinfo do not participate.
// Any unsupported or malformed form returns the fixed safe error.
func wikiCanonicalOrigin(raw string) (string, error) {
	tuple, err := wikiParseOrigin(raw, "")
	if err != nil {
		return "", err
	}
	return tuple.String(), nil
}

// wikiCanonicalOriginWithScheme parses a scheme-relative URL (//host/...)
// against the supplied configured scheme. No network or base-URL fetch occurs.
func wikiCanonicalOriginWithScheme(raw, scheme string) (string, error) {
	tuple, err := wikiParseOrigin(raw, scheme)
	if err != nil {
		return "", err
	}
	return tuple.String(), nil
}

func wikiParseOrigin(raw, relativeScheme string) (wikiOriginTuple, error) {
	if len(raw) > 1<<20 {
		return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
	}
	var scheme, rest string
	if relativeScheme != "" {
		if !strings.HasPrefix(raw, "//") && !strings.HasPrefix(raw, `\\`) {
			return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
		}
		scheme = strings.ToLower(relativeScheme)
		if scheme != "http" && scheme != "https" {
			return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
		}
		rest = raw
	} else {
		colon := wikiOriginSchemeColon(raw)
		if colon <= 0 {
			return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
		}
		scheme = strings.ToLower(raw[:colon])
		if scheme != "http" && scheme != "https" {
			return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
		}
		rest = raw[colon+1:]
	}
	slashes := 0
	for len(rest) > 0 && (rest[0] == '/' || rest[0] == '\\') {
		rest = rest[1:]
		slashes++
	}
	if slashes < 2 || rest == "" {
		return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
	}
	authority := wikiOriginAuthority(rest)
	if authority == "" {
		return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
		if authority == "" {
			return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
		}
	}
	hostRaw, port, err := wikiOriginHostPort(authority)
	if err != nil {
		return wikiOriginTuple{}, err
	}
	if len(hostRaw) > wikiOriginMaxHostBytes+2 {
		return wikiOriginTuple{port: -1}, ErrWikiInteractiveOrigin
	}
	host, err := wikiOriginCanonicalHost(hostRaw)
	if err != nil {
		return wikiOriginTuple{}, err
	}
	return wikiOriginTuple{scheme: scheme, host: host, port: port}, nil
}

func wikiOriginSchemeColon(raw string) int {
	if raw == "" || !wikiOriginASCIIAlpha(raw[0]) {
		return -1
	}
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == ':':
			return i
		case wikiOriginASCIIAlpha(c), c >= '0' && c <= '9', c == '+', c == '-', c == '.':
		default:
			return -1
		}
	}
	return -1
}

func wikiOriginASCIIAlpha(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func wikiOriginAuthority(rest string) string {
	for i := 0; i < len(rest); i++ {
		if strings.ContainsRune("/\\?#", rune(rest[i])) {
			return rest[:i]
		}
	}
	return rest
}

func wikiOriginHostPort(authority string) (string, int, error) {
	if authority[0] == '[' {
		close := strings.IndexByte(authority, ']')
		if close < 0 {
			return "", -1, ErrWikiInteractiveOrigin
		}
		hostRaw := authority[1:close]
		after := authority[close+1:]
		if after == "" {
			return "[" + hostRaw + "]", -1, nil
		}
		if after[0] != ':' {
			return "", -1, ErrWikiInteractiveOrigin
		}
		port, err := wikiOriginPort(after[1:])
		if err != nil {
			return "", -1, err
		}
		return "[" + hostRaw + "]", port, nil
	}
	hostRaw := authority
	portRaw := ""
	if colon := strings.IndexByte(authority, ':'); colon >= 0 {
		if strings.IndexByte(authority[colon+1:], ':') >= 0 {
			return "", -1, ErrWikiInteractiveOrigin
		}
		hostRaw, portRaw = authority[:colon], authority[colon+1:]
	}
	if hostRaw == "" {
		return "", -1, ErrWikiInteractiveOrigin
	}
	port, err := wikiOriginPort(portRaw)
	if err != nil {
		return "", -1, err
	}
	return hostRaw, port, nil
}

func wikiOriginPort(raw string) (int, error) {
	if raw == "" {
		return -1, nil
	}
	if len(raw) > 64 {
		return -1, ErrWikiInteractiveOrigin
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return -1, ErrWikiInteractiveOrigin
		}
	}
	raw = strings.TrimLeft(raw, "0")
	if raw == "" {
		return 0, nil
	}
	if len(raw) > 5 {
		return -1, ErrWikiInteractiveOrigin
	}
	value := 0
	for i := 0; i < len(raw); i++ {
		value = value*10 + int(raw[i]-'0')
		if value > 65535 {
			return -1, ErrWikiInteractiveOrigin
		}
	}
	return value, nil
}

func wikiOriginCanonicalHost(raw string) (string, error) {
	// WHATWG parses an IPv6-literal host from the literal bracket form before
	// percent-decoding. Percent-encoded brackets or colons decode to forbidden
	// host code points and are rejected, never treated as an IPv6 address.
	if strings.HasPrefix(raw, "[") {
		if !strings.HasSuffix(raw, "]") {
			return "", ErrWikiInteractiveOrigin
		}
		inner := raw[1 : len(raw)-1]
		if inner == "" || strings.Contains(inner, "%") || strings.Contains(inner, "]") {
			return "", ErrWikiInteractiveOrigin
		}
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", ErrWikiInteractiveOrigin
		}
		return "[" + wikiOriginIPv6String(addr) + "]", nil
	}
	decoded, err := wikiOriginPercentDecode(raw)
	if err != nil {
		return "", err
	}
	if len(decoded) > wikiOriginMaxHostBytes || !utf8.ValidString(decoded) {
		return "", ErrWikiInteractiveOrigin
	}
	for _, r := range decoded {
		if r <= 0x20 || r == 0x7f {
			return "", ErrWikiInteractiveOrigin
		}
		switch r {
		case '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|', '%':
			return "", ErrWikiInteractiveOrigin
		}
	}
	ascii, err := wikiOriginIDNAProfile.ToASCII(decoded)
	if err != nil || ascii == "" || len(ascii) > wikiOriginMaxHostBytes*4 {
		return "", ErrWikiInteractiveOrigin
	}
	ascii = strings.ToLower(ascii)
	if strings.ContainsAny(ascii, "/\\?#@[]:^|% \t\r\n\x00") || !wikiOriginValidDomainDots(ascii) {
		return "", ErrWikiInteractiveOrigin
	}
	for i := 0; i < len(ascii); i++ {
		if ascii[i] < 0x20 || ascii[i] == 0x7f {
			return "", ErrWikiInteractiveOrigin
		}
	}
	// Preserve a trailing root dot: example.com. and example.com are
	// distinct browser origins and must never be conflated.
	if wikiOriginEndsInNumber(ascii) {
		if ipv4, ok := wikiOriginParseIPv4(ascii); ok {
			return ipv4, nil
		}
		// An IDNA-valid host that ends in a number but is not a valid
		// WHATWG IPv4 address fails parsing rather than becoming external.
		return "", ErrWikiInteractiveOrigin
	}
	return ascii, nil
}

func wikiOriginPercentDecode(raw string) (string, error) {
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' {
			out.WriteByte(raw[i])
			continue
		}
		if i+2 >= len(raw) {
			return "", ErrWikiInteractiveOrigin
		}
		hi, ok := wikiOriginHex(raw[i+1])
		if !ok {
			return "", ErrWikiInteractiveOrigin
		}
		lo, ok := wikiOriginHex(raw[i+2])
		if !ok {
			return "", ErrWikiInteractiveOrigin
		}
		out.WriteByte(hi<<4 | lo)
		i += 2
	}
	return out.String(), nil
}

func wikiOriginHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func wikiOriginValidDomainDots(host string) bool {
	if host == "" || host[0] == '.' {
		return false
	}
	parts := strings.Split(host, ".")
	for i, part := range parts {
		if part == "" {
			return i == len(parts)-1
		}
	}
	return true
}

func wikiOriginEndsInNumber(host string) bool {
	parts := strings.Split(host, ".")
	last := parts[len(parts)-1]
	if last == "" && len(parts) > 1 {
		last = parts[len(parts)-2]
	}
	if last == "" {
		return false
	}
	if wikiOriginAllDigits(last) {
		return true
	}
	// WHATWG "ends in a number" also treats a 0x/0X-numbered component as
	// numeric-looking, including bare "0x" (which is IPv4 zero) and values
	// whose overflow makes the exact IPv4 parser fail. A failed parse is a
	// safe whole-read error, never an external hostname.
	if len(last) >= 2 && last[0] == '0' && (last[1] == 'x' || last[1] == 'X') {
		return wikiOriginAllHexDigits(last[2:])
	}
	return false
}

func wikiOriginAllHexDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func wikiOriginAllDigits(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func wikiOriginIPv4Number(token string) (uint64, bool) {
	if token == "" || len(token) > wikiOriginMaxTokenBytes {
		return 0, false
	}
	radix := uint64(10)
	digits := token
	if len(token) >= 2 && token[0] == '0' && (token[1] == 'x' || token[1] == 'X') {
		radix = 16
		digits = token[2:]
	} else if len(token) >= 2 && token[0] == '0' {
		radix = 8
		digits = token[1:]
	}
	if digits == "" {
		// WHATWG IPv4 number parser returns zero for the bare "0x"/"0X"
		// prefix; the octal branch only strips "0" when another byte exists.
		if radix == 16 {
			return 0, true
		}
		return 0, false
	}
	var value uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		var digit uint64
		switch {
		case c >= '0' && c <= '9':
			digit = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			digit = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			digit = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if digit >= radix {
			return 0, false
		}
		if value > (0xffffffff-digit)/radix {
			return 0, false
		}
		value = value*radix + digit
	}
	return value, true
}

func wikiOriginParseIPv4(host string) (string, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 || len(parts) > 4 {
		return "", false
	}
	numbers := make([]uint64, 0, len(parts))
	for _, part := range parts {
		if part == "" || len(part) > wikiOriginMaxTokenBytes {
			return "", false
		}
		value, ok := wikiOriginIPv4Number(part)
		if !ok {
			return "", false
		}
		numbers = append(numbers, value)
	}
	for _, value := range numbers[:len(numbers)-1] {
		if value > 255 {
			return "", false
		}
	}
	limit := uint64(1) << (8 * (5 - len(numbers)))
	last := numbers[len(numbers)-1]
	if last >= limit {
		return "", false
	}
	var address uint64
	for i := 0; i < len(numbers)-1; i++ {
		address += numbers[i] << (8 * (3 - i))
	}
	address += last
	return strconv.FormatUint(address>>24&0xff, 10) + "." +
		strconv.FormatUint(address>>16&0xff, 10) + "." +
		strconv.FormatUint(address>>8&0xff, 10) + "." +
		strconv.FormatUint(address&0xff, 10), true
}

// wikiOriginIPv6String serializes an IPv6 address like WHATWG URL's host
// serializer: eight lowercase hexadecimal pieces with the first longest run of
// at least two zero pieces compressed. IPv4-mapped IPv6 stays IPv6 (no Unmap),
// so ::ffff:127.0.0.1 never becomes the IPv4 origin 127.0.0.1.
func wikiOriginIPv6String(addr netip.Addr) string {
	bytes := addr.As16()
	pieces := [8]uint16{}
	for i := range pieces {
		pieces[i] = uint16(bytes[2*i])<<8 | uint16(bytes[2*i+1])
	}
	bestStart, bestLen := -1, 0
	for i := 0; i < len(pieces); {
		if pieces[i] != 0 {
			i++
			continue
		}
		start := i
		for i < len(pieces) && pieces[i] == 0 {
			i++
		}
		if i-start > bestLen && i-start >= 2 {
			bestStart, bestLen = start, i-start
		}
	}
	var out strings.Builder
	for i := 0; i < len(pieces); i++ {
		if i == bestStart {
			out.WriteString("::")
			i += bestLen - 1
			continue
		}
		if out.Len() > 0 && !strings.HasSuffix(out.String(), ":") {
			out.WriteByte(':')
		}
		out.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
	}
	return out.String()
}

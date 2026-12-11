package arc

import (
	"errors"
	"net"
	"strings"

	"github.com/ryanfowler/match"
	"github.com/ryanfowler/match/dns"
	"golang.org/x/net/idna"
)

const (
	maxDNSHostLength  = 253
	maxDNSLabelLength = 63
)

type singleHostKind uint8

const (
	singleHostNone singleHostKind = iota
	singleHostStatic
	singleHostLeadingParam
)

type hostMatcher[T any] struct {
	dnsRoutes       dns.Router[T]
	count           int
	singleKind      singleHostKind
	singleSuffix    string
	singleParamName string
	singleValue     T
}

type hostLabelPattern struct {
	text      string
	paramName string
}

func (m *hostMatcher[T]) TryInsert(pattern string, value T) error {
	host, err := normalizeHostPattern(pattern)
	if err != nil {
		return err
	}

	return m.tryInsertNormalized(host, value)
}

func (m *hostMatcher[T]) tryInsertNormalized(host string, value T) error {
	if err := m.dnsRoutes.TryInsert(host, value); err != nil {
		return hostInsertError(err)
	}
	if m.count == 0 {
		m.initSingleHost(host, value)
	} else {
		var zero T
		m.singleKind = singleHostNone
		m.singleSuffix = ""
		m.singleParamName = ""
		m.singleValue = zero
	}
	m.count++
	return nil
}

func (m *hostMatcher[T]) initSingleHost(host string, value T) {
	host = trimTrailingHostDot(host)
	if !strings.ContainsAny(host, "{}") {
		m.singleKind = singleHostStatic
		m.singleSuffix = host
		m.singleValue = value
		return
	}
	dot := strings.IndexByte(host, '.')
	if dot < 3 || host[0] != '{' || host[dot-1] != '}' {
		return
	}
	name := host[1 : dot-1]
	suffix := host[dot:]
	if name[0] == '*' || strings.ContainsAny(name, "{}") || strings.ContainsAny(suffix, "{}") {
		return
	}
	m.singleKind = singleHostLeadingParam
	m.singleSuffix = suffix
	m.singleParamName = name
	m.singleValue = value
}

func hostInsertError(err error) error {
	var conflict *dns.ConflictError
	if errors.As(err, &conflict) {
		return &match.ConflictError{
			Route: conflict.Pattern,
			With:  conflict.With,
		}
	}
	return ErrInvalidHostPattern
}

// MatchAppend appends the captured parameters to params. When the result is
// false, params is unchanged.
func (m *hostMatcher[T]) MatchAppend(host string, params *match.Params) (T, bool) {
	switch m.singleKind {
	case singleHostStatic:
		host = trimTrailingHostDot(host)
		if host == m.singleSuffix || asciiEqualFoldLower(host, m.singleSuffix) {
			return m.singleValue, true
		}
		var zero T
		return zero, false
	case singleHostLeadingParam:
		host = trimTrailingHostDot(host)
		n := len(host)
		labelLen := n - len(m.singleSuffix)
		if labelLen <= 0 || labelLen > maxDNSLabelLength || n > maxDNSHostLength {
			var zero T
			return zero, false
		}
		suffix := host[labelLen:]
		if suffix != m.singleSuffix && !asciiEqualFoldLower(suffix, m.singleSuffix) {
			var zero T
			return zero, false
		}
		label := host[:labelLen]
		if strings.IndexByte(label, '.') != -1 {
			var zero T
			return zero, false
		}
		params.Append(m.singleParamName, label)
		return m.singleValue, true
	}
	return m.dnsRoutes.MatchAppend(host, params)
}

func asciiEqualFoldLower(s, lower string) bool {
	if len(s) != len(lower) {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func normalizeHostPattern(pattern string) (string, error) {
	if pattern == "" {
		return "", ErrInvalidHostPattern
	}
	if _, port, err := net.SplitHostPort(pattern); err == nil && port != "" {
		return "", ErrInvalidHostPattern
	}

	host := normalizeHostAddress(pattern)
	if strings.ContainsAny(host, "[]") {
		return "", ErrInvalidHostPattern
	}

	host = trimTrailingHostDot(host)
	if host == "" {
		return "", ErrInvalidHostPattern
	}
	if strings.IndexByte(host, ':') != -1 {
		if hasExactlyOneColon(host) {
			return "", ErrInvalidHostPattern
		}
		return strings.ToLower(host), nil
	}

	var labels []hostLabelPattern
	var seenNames [8]string
	seenCount := 0
	var seenMap map[string]struct{}
	for labelIndex, start := 0, 0; start <= len(host); labelIndex++ {
		end := start
		for end < len(host) && host[end] != '.' {
			end++
		}
		if end == start {
			return "", ErrInvalidHostPattern
		}

		label, err := normalizeHostPatternLabel(host[start:end], labelIndex)
		if err != nil {
			return "", err
		}
		if label.paramName != "" {
			if err := checkHostParamName(label.paramName, &seenNames, &seenCount, &seenMap); err != nil {
				return "", err
			}
		}
		labels = append(labels, label)

		if end == len(host) {
			break
		}
		start = end + 1
	}

	if len(labels) == 0 {
		return "", ErrInvalidHostPattern
	}
	return joinHostPattern(labels, "."), nil
}

func normalizeHostPatternLabel(label string, labelIndex int) (hostLabelPattern, error) {
	if strings.ContainsAny(label, "{}") {
		return normalizeDynamicHostPatternLabel(label, labelIndex)
	}

	literal, ok := normalizeHostLiteralLabel(label)
	if !ok {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}
	return hostLabelPattern{text: literal}, nil
}

func normalizeDynamicHostPatternLabel(label string, labelIndex int) (hostLabelPattern, error) {
	var prefix strings.Builder
	var suffix strings.Builder
	paramSeen := false
	paramRaw := ""
	paramName := ""
	catchAll := false

	writeLiteral := func(c byte) {
		if paramSeen {
			suffix.WriteByte(c)
			return
		}
		prefix.WriteByte(c)
	}

	for i := 0; i < len(label); {
		switch label[i] {
		case '{':
			if i+1 < len(label) && label[i+1] == '{' {
				writeLiteral('{')
				i += 2
				continue
			}
			if paramSeen {
				return hostLabelPattern{}, ErrInvalidHostPattern
			}
			end, err := findPatternParamEnd(label, i+1)
			if err != nil {
				return hostLabelPattern{}, ErrInvalidHostPattern
			}

			name := unescapePatternParamName(label[i+1 : end])
			if name == "" {
				return hostLabelPattern{}, ErrInvalidHostPattern
			}
			if name[0] == '*' {
				catchAll = true
				name = name[1:]
				if name == "" || labelIndex != 0 {
					return hostLabelPattern{}, ErrInvalidHostPattern
				}
			}
			paramSeen = true
			paramRaw = label[i : end+1]
			paramName = name
			i = end + 1
		case '}':
			if i+1 < len(label) && label[i+1] == '}' {
				writeLiteral('}')
				i += 2
				continue
			}
			return hostLabelPattern{}, ErrInvalidHostPattern
		default:
			writeLiteral(label[i])
			i++
		}
	}

	if !paramSeen {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}
	if catchAll && suffix.Len() != 0 {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}

	prefixText, ok := normalizeDynamicHostPatternLiteral(prefix.String())
	if !ok || (prefixText != "" && prefixText[0] == '-') {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}
	suffixText, ok := normalizeDynamicHostPatternLiteral(suffix.String())
	if !ok || (suffixText != "" && suffixText[len(suffixText)-1] == '-') {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}

	literalLength := len(prefixText) + len(suffixText)
	if literalLength >= maxDNSLabelLength {
		return hostLabelPattern{}, ErrInvalidHostPattern
	}

	return hostLabelPattern{
		text:      prefixText + paramRaw + suffixText,
		paramName: paramName,
	}, nil
}

func normalizeDynamicHostPatternLiteral(s string) (string, bool) {
	if s == "" {
		return "", true
	}

	needsLower := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
			needsLower = true
		case c >= '0' && c <= '9':
		case c == '-':
		default:
			return "", false
		}
	}
	if needsLower {
		return strings.ToLower(s), true
	}
	return s, true
}

func checkHostParamName(name string, seenNames *[8]string, seenCount *int, seenMap *map[string]struct{}) error {
	if *seenMap != nil {
		if _, ok := (*seenMap)[name]; ok {
			return ErrDuplicateParamName
		}
		(*seenMap)[name] = struct{}{}
		return nil
	}

	for i := 0; i < *seenCount; i++ {
		if seenNames[i] == name {
			return ErrDuplicateParamName
		}
	}
	if *seenCount < len(seenNames) {
		seenNames[*seenCount] = name
		(*seenCount)++
		return nil
	}

	*seenMap = make(map[string]struct{}, *seenCount+1)
	for i := 0; i < *seenCount; i++ {
		(*seenMap)[seenNames[i]] = struct{}{}
	}
	(*seenMap)[name] = struct{}{}
	return nil
}

func joinHostPattern(labels []hostLabelPattern, sep string) string {
	if len(labels) == 1 {
		return labels[0].text
	}

	var n int
	for i := range labels {
		n += len(labels[i].text)
	}
	n += len(sep) * (len(labels) - 1)

	var b strings.Builder
	b.Grow(n)
	for i := range labels {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(labels[i].text)
	}
	return b.String()
}

const (
	hostCharLabel uint8 = iota
	hostCharDot
	hostCharColon
	hostCharNonASCII
	hostCharInvalid
)

var requestHostCharTable = [256]uint8{
	0x00: hostCharInvalid, 0x01: hostCharInvalid, 0x02: hostCharInvalid, 0x03: hostCharInvalid,
	0x04: hostCharInvalid, 0x05: hostCharInvalid, 0x06: hostCharInvalid, 0x07: hostCharInvalid,
	0x08: hostCharInvalid, 0x09: hostCharInvalid, 0x0a: hostCharInvalid, 0x0b: hostCharInvalid,
	0x0c: hostCharInvalid, 0x0d: hostCharInvalid, 0x0e: hostCharInvalid, 0x0f: hostCharInvalid,
	0x10: hostCharInvalid, 0x11: hostCharInvalid, 0x12: hostCharInvalid, 0x13: hostCharInvalid,
	0x14: hostCharInvalid, 0x15: hostCharInvalid, 0x16: hostCharInvalid, 0x17: hostCharInvalid,
	0x18: hostCharInvalid, 0x19: hostCharInvalid, 0x1a: hostCharInvalid, 0x1b: hostCharInvalid,
	0x1c: hostCharInvalid, 0x1d: hostCharInvalid, 0x1e: hostCharInvalid, 0x1f: hostCharInvalid,
	' ': hostCharInvalid, '!': hostCharInvalid, '"': hostCharInvalid, '#': hostCharInvalid,
	'$': hostCharInvalid, '%': hostCharInvalid, '&': hostCharInvalid, '\'': hostCharInvalid,
	'(': hostCharInvalid, ')': hostCharInvalid, '*': hostCharInvalid, '+': hostCharInvalid,
	',': hostCharInvalid, '-': hostCharLabel, '.': hostCharDot, '/': hostCharInvalid,
	'0': hostCharLabel, '1': hostCharLabel, '2': hostCharLabel, '3': hostCharLabel,
	'4': hostCharLabel, '5': hostCharLabel, '6': hostCharLabel, '7': hostCharLabel,
	'8': hostCharLabel, '9': hostCharLabel, ':': hostCharColon, ';': hostCharInvalid,
	'<': hostCharInvalid, '=': hostCharInvalid, '>': hostCharInvalid, '?': hostCharInvalid,
	'@': hostCharInvalid,
	'A': hostCharLabel, 'B': hostCharLabel, 'C': hostCharLabel, 'D': hostCharLabel,
	'E': hostCharLabel, 'F': hostCharLabel, 'G': hostCharLabel, 'H': hostCharLabel,
	'I': hostCharLabel, 'J': hostCharLabel, 'K': hostCharLabel, 'L': hostCharLabel,
	'M': hostCharLabel, 'N': hostCharLabel, 'O': hostCharLabel, 'P': hostCharLabel,
	'Q': hostCharLabel, 'R': hostCharLabel, 'S': hostCharLabel, 'T': hostCharLabel,
	'U': hostCharLabel, 'V': hostCharLabel, 'W': hostCharLabel, 'X': hostCharLabel,
	'Y': hostCharLabel, 'Z': hostCharLabel,
	'[': hostCharInvalid, '\\': hostCharInvalid, ']': hostCharInvalid, '^': hostCharInvalid,
	'_': hostCharInvalid, '`': hostCharInvalid,
	'a': hostCharLabel, 'b': hostCharLabel, 'c': hostCharLabel, 'd': hostCharLabel,
	'e': hostCharLabel, 'f': hostCharLabel, 'g': hostCharLabel, 'h': hostCharLabel,
	'i': hostCharLabel, 'j': hostCharLabel, 'k': hostCharLabel, 'l': hostCharLabel,
	'm': hostCharLabel, 'n': hostCharLabel, 'o': hostCharLabel, 'p': hostCharLabel,
	'q': hostCharLabel, 'r': hostCharLabel, 's': hostCharLabel, 't': hostCharLabel,
	'u': hostCharLabel, 'v': hostCharLabel, 'w': hostCharLabel, 'x': hostCharLabel,
	'y': hostCharLabel, 'z': hostCharLabel,
	'{': hostCharInvalid, '|': hostCharInvalid, '}': hostCharInvalid, '~': hostCharInvalid,
	0x7f: hostCharInvalid,
	0x80: hostCharNonASCII, 0x81: hostCharNonASCII, 0x82: hostCharNonASCII, 0x83: hostCharNonASCII,
	0x84: hostCharNonASCII, 0x85: hostCharNonASCII, 0x86: hostCharNonASCII, 0x87: hostCharNonASCII,
	0x88: hostCharNonASCII, 0x89: hostCharNonASCII, 0x8a: hostCharNonASCII, 0x8b: hostCharNonASCII,
	0x8c: hostCharNonASCII, 0x8d: hostCharNonASCII, 0x8e: hostCharNonASCII, 0x8f: hostCharNonASCII,
	0x90: hostCharNonASCII, 0x91: hostCharNonASCII, 0x92: hostCharNonASCII, 0x93: hostCharNonASCII,
	0x94: hostCharNonASCII, 0x95: hostCharNonASCII, 0x96: hostCharNonASCII, 0x97: hostCharNonASCII,
	0x98: hostCharNonASCII, 0x99: hostCharNonASCII, 0x9a: hostCharNonASCII, 0x9b: hostCharNonASCII,
	0x9c: hostCharNonASCII, 0x9d: hostCharNonASCII, 0x9e: hostCharNonASCII, 0x9f: hostCharNonASCII,
	0xa0: hostCharNonASCII, 0xa1: hostCharNonASCII, 0xa2: hostCharNonASCII, 0xa3: hostCharNonASCII,
	0xa4: hostCharNonASCII, 0xa5: hostCharNonASCII, 0xa6: hostCharNonASCII, 0xa7: hostCharNonASCII,
	0xa8: hostCharNonASCII, 0xa9: hostCharNonASCII, 0xaa: hostCharNonASCII, 0xab: hostCharNonASCII,
	0xac: hostCharNonASCII, 0xad: hostCharNonASCII, 0xae: hostCharNonASCII, 0xaf: hostCharNonASCII,
	0xb0: hostCharNonASCII, 0xb1: hostCharNonASCII, 0xb2: hostCharNonASCII, 0xb3: hostCharNonASCII,
	0xb4: hostCharNonASCII, 0xb5: hostCharNonASCII, 0xb6: hostCharNonASCII, 0xb7: hostCharNonASCII,
	0xb8: hostCharNonASCII, 0xb9: hostCharNonASCII, 0xba: hostCharNonASCII, 0xbb: hostCharNonASCII,
	0xbc: hostCharNonASCII, 0xbd: hostCharNonASCII, 0xbe: hostCharNonASCII, 0xbf: hostCharNonASCII,
	0xc0: hostCharNonASCII, 0xc1: hostCharNonASCII, 0xc2: hostCharNonASCII, 0xc3: hostCharNonASCII,
	0xc4: hostCharNonASCII, 0xc5: hostCharNonASCII, 0xc6: hostCharNonASCII, 0xc7: hostCharNonASCII,
	0xc8: hostCharNonASCII, 0xc9: hostCharNonASCII, 0xca: hostCharNonASCII, 0xcb: hostCharNonASCII,
	0xcc: hostCharNonASCII, 0xcd: hostCharNonASCII, 0xce: hostCharNonASCII, 0xcf: hostCharNonASCII,
	0xd0: hostCharNonASCII, 0xd1: hostCharNonASCII, 0xd2: hostCharNonASCII, 0xd3: hostCharNonASCII,
	0xd4: hostCharNonASCII, 0xd5: hostCharNonASCII, 0xd6: hostCharNonASCII, 0xd7: hostCharNonASCII,
	0xd8: hostCharNonASCII, 0xd9: hostCharNonASCII, 0xda: hostCharNonASCII, 0xdb: hostCharNonASCII,
	0xdc: hostCharNonASCII, 0xdd: hostCharNonASCII, 0xde: hostCharNonASCII, 0xdf: hostCharNonASCII,
	0xe0: hostCharNonASCII, 0xe1: hostCharNonASCII, 0xe2: hostCharNonASCII, 0xe3: hostCharNonASCII,
	0xe4: hostCharNonASCII, 0xe5: hostCharNonASCII, 0xe6: hostCharNonASCII, 0xe7: hostCharNonASCII,
	0xe8: hostCharNonASCII, 0xe9: hostCharNonASCII, 0xea: hostCharNonASCII, 0xeb: hostCharNonASCII,
	0xec: hostCharNonASCII, 0xed: hostCharNonASCII, 0xee: hostCharNonASCII, 0xef: hostCharNonASCII,
	0xf0: hostCharNonASCII, 0xf1: hostCharNonASCII, 0xf2: hostCharNonASCII, 0xf3: hostCharNonASCII,
	0xf4: hostCharNonASCII, 0xf5: hostCharNonASCII, 0xf6: hostCharNonASCII, 0xf7: hostCharNonASCII,
	0xf8: hostCharNonASCII, 0xf9: hostCharNonASCII, 0xfa: hostCharNonASCII, 0xfb: hostCharNonASCII,
	0xfc: hostCharNonASCII, 0xfd: hostCharNonASCII, 0xfe: hostCharNonASCII, 0xff: hostCharNonASCII,
}

func normalizeRequestHost(host string) string {
	if host == "" {
		return ""
	}
	if host[0] == '[' {
		return normalizeRequestHostSlow(host)
	}

	n := len(host)
	labelStart := 0
	for i := 0; i < n; i++ {
		cls := requestHostCharTable[host[i]]
		if cls == hostCharLabel {
			continue
		}
		switch cls {
		case hostCharDot:
			labelLen := i - labelStart
			if labelLen == 0 || labelLen > maxDNSLabelLength || host[labelStart] == '-' || host[i-1] == '-' {
				if strings.IndexByte(host[i+1:], ':') != -1 {
					return normalizeRequestHostSlow(host)
				}
				return ""
			}
			if labelLen >= 4 && host[labelStart+2] == '-' && host[labelStart+3] == '-' &&
				(host[labelStart]|0x20) == 'x' && (host[labelStart+1]|0x20) == 'n' {
				return normalizeRequestHostSlow(host)
			}
			labelStart = i + 1
		case hostCharColon:
			if i > 0 && i+1 < n && isASCIIDigits(host[i+1:]) {
				host = host[:i]
				n = i
				goto finish
			}
			return normalizeRequestHostSlow(host)
		case hostCharNonASCII:
			return normalizeRequestHostSlow(host)
		default:
			if strings.IndexByte(host[i+1:], ':') != -1 {
				return normalizeRequestHostSlow(host)
			}
			return ""
		}
	}

finish:
	if labelStart == n {
		// Host ended with a single trailing dot.
		host = host[:n-1]
	} else {
		labelLen := n - labelStart
		if labelLen > maxDNSLabelLength || host[labelStart] == '-' || host[n-1] == '-' {
			return ""
		}
		if labelLen >= 4 && host[labelStart+2] == '-' && host[labelStart+3] == '-' &&
			(host[labelStart]|0x20) == 'x' && (host[labelStart+1]|0x20) == 'n' {
			return normalizeRequestHostSlow(host)
		}
	}
	if len(host) == 0 || len(host) > maxDNSHostLength {
		return ""
	}
	return host
}

func normalizeRequestHostSlow(host string) string {
	host = requestHostWithoutPort(host)
	host = normalizeHostAddress(host)
	if strings.IndexByte(host, ':') != -1 {
		if hasExactlyOneColon(host) {
			return ""
		}
		return trimTrailingHostDot(host)
	}

	normalized, ok := normalizeRequestDNSHost(host)
	if !ok {
		return ""
	}
	return normalized
}

func requestHostWithoutPort(host string) string {
	if host == "" {
		return ""
	}
	if strings.IndexByte(host, ':') == -1 {
		return host
	}
	if h, port, err := net.SplitHostPort(host); err == nil {
		if h == "" || port == "" || !isASCIIDigits(port) {
			return host
		}
		return h
	}

	i := strings.LastIndexByte(host, ':')
	if i <= 0 || strings.IndexByte(host[:i], ':') != -1 {
		return host
	}
	if i+1 == len(host) || !isASCIIDigits(host[i+1:]) {
		return host
	}
	return host[:i]
}

func normalizeHostAddress(host string) string {
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' && strings.IndexByte(host, ':') != -1 {
		return host[1 : len(host)-1]
	}
	return host
}

func normalizeHostLiteralLabel(label string) (string, bool) {
	normalized, ok := normalizeDNSHost(label)
	if !ok || strings.IndexByte(normalized, '.') != -1 {
		return "", false
	}
	return normalized, true
}

func normalizeDNSHost(host string) (string, bool) {
	host = trimTrailingHostDot(host)
	if host == "" {
		return "", false
	}
	if normalized, ok := normalizeASCIIHost(host, true); ok {
		return normalized, true
	}

	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false
	}
	ascii = strings.ToLower(trimTrailingHostDot(ascii))
	if normalized, ok := normalizeASCIIHost(ascii, false); ok {
		return normalized, true
	}
	return "", false
}

func normalizeRequestDNSHost(host string) (string, bool) {
	host = trimTrailingHostDot(host)
	if host == "" || host[len(host)-1] == '.' {
		return "", false
	}
	if ok := validASCIIHost(host, true); ok {
		return host, true
	}

	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", false
	}
	ascii = strings.ToLower(trimTrailingHostDot(ascii))
	if normalized, ok := normalizeASCIIHost(ascii, false); ok {
		return normalized, true
	}
	return "", false
}

func normalizeASCIIHost(host string, checkACE bool) (string, bool) {
	needsLower, ok := checkASCIIHost(host, checkACE)
	if !ok {
		return "", false
	}
	if needsLower {
		return strings.ToLower(host), true
	}
	return host, true
}

func validASCIIHost(host string, checkACE bool) bool {
	_, ok := checkASCIIHost(host, checkACE)
	return ok
}

func checkASCIIHost(host string, checkACE bool) (needsLower bool, ok bool) {
	if len(host) > maxDNSHostLength {
		return false, false
	}

	labelStart := 0
	for i := 0; i <= len(host); i++ {
		if i == len(host) || host[i] == '.' {
			if !validASCIIHostLabel(host[labelStart:i], checkACE) {
				return false, false
			}
			labelStart = i + 1
			continue
		}

		c := host[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
			needsLower = true
		case c >= '0' && c <= '9':
		case c == '-':
		default:
			return false, false
		}
	}
	return needsLower, true
}

func validASCIIHostLabel(label string, checkACE bool) bool {
	if label == "" || len(label) > maxDNSLabelLength {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	if checkACE && hasACEPrefix(label) {
		return false
	}
	return true
}

func hasACEPrefix(label string) bool {
	return len(label) >= 4 &&
		(label[0] == 'x' || label[0] == 'X') &&
		(label[1] == 'n' || label[1] == 'N') &&
		label[2] == '-' &&
		label[3] == '-'
}

func trimTrailingHostDot(host string) string {
	if host != "" && host[len(host)-1] == '.' {
		return host[:len(host)-1]
	}
	return host
}

func hasExactlyOneColon(host string) bool {
	first := strings.IndexByte(host, ':')
	return first != -1 && strings.IndexByte(host[first+1:], ':') == -1
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

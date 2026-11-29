package domain

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// ansiEscape matches the ANSI escape sequences CLI renderers emit: CSI
// (colours, cursor movement), OSC (hyperlinks/titles, terminated by BEL or
// ST), the two-rune charset designators and the remaining single-rune
// escapes. C1 CSI (U+009B) is included because a raw C1 byte otherwise leaves
// its parameters behind once the control rune is stripped.
var ansiEscape = regexp.MustCompile(
	`(?:\x1b\[|\x{009b})[0-?]*[ -/]*[@-~]` + // CSI
		`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)` + // OSC
		`|\x1b[()][0-9A-Za-z]` + // charset designation
		`|\x1b[@-Z\\-_]`, // other two-rune escapes
)

// StripANSI removes ANSI escape sequences from s. It leaves every other rune
// (including control characters) untouched; pair it with StripControl for
// single-line identifiers.
func StripANSI(s string) string {
	if s == "" || !strings.ContainsRune(s, 0x1b) && !strings.ContainsRune(s, 0x9b) {
		return s
	}
	return ansiEscape.ReplaceAllString(s, "")
}

// StripControl removes ANSI escape sequences and every remaining C0/C1 control
// rune (including tab, newline and DEL) from s. It is the normalizer for
// single-line identifiers such as check names that originate in CLI output or
// an API payload: control characters in a check name end up in a GraphQL ID,
// and graph-gophers marshals IDs with Go quoting (\x1b), which is invalid JSON
// and turned the whole response encoding into a failure.
func StripControl(s string) string {
	if s == "" {
		return ""
	}
	s = StripANSI(s)
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

// IsJSONSafeText reports whether s can be quoted by both Go (strconv) and
// JSON without a lossy or invalid escape: valid UTF-8 with no C0/C1 control
// runes. Callers use it to decide whether a value can be embedded verbatim in
// an identifier that will be JSON-encoded.
func IsJSONSafeText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

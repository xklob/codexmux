package relay

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// SanitizeBody removes bytes and runes that can control a terminal while
// preserving ordinary message formatting. Newlines and horizontal tabs are
// safe inside tmux's bracketed-paste envelope and remain intact.
func SanitizeBody(body string) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	if !utf8.ValidString(body) {
		body = strings.ToValidUTF8(body, "�")
	}

	var clean strings.Builder
	clean.Grow(len(body))
	for _, r := range body {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			clean.WriteRune(r)
		}
	}
	return clean.String()
}

func sanitizeLabel(value string) string {
	value = strings.ReplaceAll(SanitizeBody(value), "\n", " ")
	value = strings.ReplaceAll(value, "\t", " ")
	return strings.TrimSpace(value)
}

func sanitizeFailure(value string) string {
	value = sanitizeLabel(value)
	const maxRunes = 512
	runes := []rune(value)
	if len(runes) > maxRunes {
		value = string(runes[:maxRunes]) + "…"
	}
	return value
}

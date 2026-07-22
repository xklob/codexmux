package monitor

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const summaryLimit = 240

var terminalSequences = []*regexp.Regexp{
	regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`),
	regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`),
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*bearer\s+)[^\s,;]+`),
	regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|password|passwd|secret)\b(\s*[:=]\s*)('[^']*'|"[^"]*"|[^\s,;]+)`),
	regexp.MustCompile(`\b(sk-(?:proj-)?[A-Za-z0-9_-]{12,}|gh[opsu]_[A-Za-z0-9_]{12,}|AKIA[A-Z0-9]{16})\b`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]{8,})?\b`),
	regexp.MustCompile(`(?i)(https?://)[^/@\s:]+:[^/@\s]+@`),
}

// SanitizeSummary removes terminal controls, collapses whitespace, redacts
// likely credentials, and bounds text retained in memory for display.
func SanitizeSummary(value string) string {
	for _, sequence := range terminalSequences {
		value = sequence.ReplaceAllString(value, "")
	}
	value = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		default:
			return r
		}
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	for i, pattern := range secretPatterns {
		switch i {
		case 0:
			value = pattern.ReplaceAllString(value, `${1}[REDACTED]`)
		case 1:
			value = pattern.ReplaceAllString(value, `${1}${2}[REDACTED]`)
		case 4:
			value = pattern.ReplaceAllString(value, `${1}[REDACTED]@`)
		default:
			value = pattern.ReplaceAllString(value, `[REDACTED]`)
		}
	}
	return truncateRunes(value, summaryLimit)
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	if limit == 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

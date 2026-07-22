package relay

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

type ComposerState string

const (
	ComposerReady              ComposerState = "ready"
	ComposerUnsupportedVersion ComposerState = "unsupported_version"
	ComposerNotRecognized      ComposerState = "not_recognized"
	ComposerDraftPresent       ComposerState = "draft_present"
)

type ComposerInspection struct {
	State  ComposerState
	Reason string
}

func (i ComposerInspection) Safe() bool { return i.State == ComposerReady }

// SupportsCodexVersion intentionally recognizes only the TUI format pinned by
// the v1 plan. Unknown versions fail closed and leave messages queued.
func SupportsCodexVersion(value string) bool {
	fields := strings.Fields(strings.TrimSpace(value))
	if len(fields) == 0 {
		return false
	}
	version := fields[len(fields)-1]
	version = strings.TrimPrefix(version, "v")
	parts := strings.Split(version, ".")
	if len(parts) < 3 {
		return false
	}
	if parts[0] != "0" || parts[1] != "144" {
		return false
	}
	for _, part := range parts[2:] {
		if _, err := strconv.Atoi(part); err != nil {
			return false
		}
	}
	return true
}

// InspectComposer recognizes the empty Codex 0.144.x composer using its stable
// styling contract: a bold prompt followed by dim ghost text. The ghost text
// itself rotates, so matching its words would incorrectly defer forever.
// Requiring the cursor at column two also proves input is positioned before
// the ghost text. Real draft text is not rendered dim, even when the cursor is
// moved back to column two.
//
// screen must preserve SGR escapes and contain unjoined visible terminal rows
// so cursorY indexes it.
func InspectComposer(screen string, cursorX, cursorY int) ComposerInspection {
	screen = strings.ReplaceAll(screen, "\r\n", "\n")
	lines := strings.Split(strings.TrimSuffix(screen, "\n"), "\n")
	if cursorY < 0 || cursorY >= len(lines) {
		return ComposerInspection{
			State:  ComposerNotRecognized,
			Reason: fmt.Sprintf("cursor row %d is outside captured pane", cursorY),
		}
	}
	if marker := unsafeScreenMarker(screen); marker != "" {
		return ComposerInspection{
			State:  ComposerNotRecognized,
			Reason: fmt.Sprintf("interactive screen marker %q is visible", marker),
		}
	}
	for row := max(0, cursorY-4); row < cursorY; row++ {
		line := strings.TrimSpace(stripANSI(lines[row]))
		if strings.HasPrefix(line, "[Image #") {
			return ComposerInspection{
				State:  ComposerDraftPresent,
				Reason: "composer contains an image attachment",
			}
		}
	}

	rawLine := strings.TrimSuffix(lines[cursorY], "\r")
	if cursorX == 2 && isDimGhostComposer(rawLine) {
		return ComposerInspection{State: ComposerReady}
	}
	line := strings.TrimRight(stripANSI(rawLine), " \t")
	if strings.HasPrefix(line, "› ") {
		return ComposerInspection{State: ComposerDraftPresent, Reason: "composer contains a draft or an interactive selection"}
	}
	return ComposerInspection{State: ComposerNotRecognized, Reason: "empty normal composer was not recognized"}
}

func unsafeScreenMarker(screen string) string {
	plain := strings.ToLower(stripANSI(screen))
	markers := []string{
		"press enter to confirm",
		"press enter to continue",
		"press enter to select",
		"enter to submit answer",
		"tab to add notes",
		"choose an option.",
		"would you like to run",
		"would you like to make",
		"do you want to allow",
		"input disabled.",
		"select model",
		"delete this session?",
		"type your answer",
		"yes, proceed",
		"allow this request",
		"esc to go back",
	}
	for _, rawLine := range strings.Split(plain, "\n") {
		line := strings.TrimSpace(rawLine)
		for _, marker := range markers {
			if strings.HasPrefix(line, marker) {
				return marker
			}
		}
		for _, selection := range []string{"› 1. yes, proceed", "› 1. allow this request"} {
			if strings.HasPrefix(line, selection) {
				return selection
			}
		}
	}
	return ""
}

type styledRune struct {
	value rune
	bold  bool
	dim   bool
}

func isDimGhostComposer(line string) bool {
	cells, ok := parseStyledRunes(line)
	if !ok || len(cells) < 3 {
		return false
	}
	if cells[0].value != '›' || !cells[0].bold || cells[0].dim || cells[1].value != ' ' {
		return false
	}
	end := len(cells)
	for end > 2 && (cells[end-1].value == ' ' || cells[end-1].value == '\t') {
		end--
	}
	if end == 2 {
		return false
	}
	for _, cell := range cells[2:end] {
		if !cell.dim {
			return false
		}
	}
	return true
}

func parseStyledRunes(line string) ([]styledRune, bool) {
	var cells []styledRune
	bold := false
	dim := false
	for index := 0; index < len(line); {
		if line[index] == 0x1b {
			if index+1 >= len(line) {
				return nil, false
			}
			if line[index+1] != '[' {
				return nil, false
			}
			end := index + 2
			for end < len(line) && !(line[end] >= 0x40 && line[end] <= 0x7e) {
				end++
			}
			if end >= len(line) {
				return nil, false
			}
			if line[end] == 'm' {
				params := line[index+2 : end]
				if params == "" {
					params = "0"
				}
				for _, value := range strings.Split(params, ";") {
					code, err := strconv.Atoi(value)
					if err != nil {
						return nil, false
					}
					switch code {
					case 0:
						bold = false
						dim = false
					case 1:
						bold = true
					case 2:
						dim = true
					case 22:
						bold = false
						dim = false
					}
				}
			}
			index = end + 1
			continue
		}
		value, size := utf8.DecodeRuneInString(line[index:])
		if value == utf8.RuneError && size == 1 {
			return nil, false
		}
		if value < 0x20 && value != '\t' {
			return nil, false
		}
		cells = append(cells, styledRune{value: value, bold: bold, dim: dim})
		index += size
	}
	return cells, true
}

// stripANSI removes CSI, OSC, and short escape sequences for plain-text modal
// and attachment checks. Readiness itself is decided from preserved SGR above.
func stripANSI(value string) string {
	var clean strings.Builder
	clean.Grow(len(value))
	for i := 0; i < len(value); {
		if value[i] != 0x1b {
			clean.WriteByte(value[i])
			i++
			continue
		}
		i++
		if i >= len(value) {
			break
		}
		switch value[i] {
		case '[':
			i++
			for i < len(value) {
				b := value[i]
				i++
				if b >= 0x40 && b <= 0x7e {
					break
				}
			}
		case ']':
			i++
			for i < len(value) {
				if value[i] == 0x07 {
					i++
					break
				}
				if value[i] == 0x1b && i+1 < len(value) && value[i+1] == '\\' {
					i += 2
					break
				}
				i++
			}
		default:
			i++
		}
	}
	return clean.String()
}

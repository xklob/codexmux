package picker

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var ErrNoChoices = errors.New("no choices available")

type Choice struct {
	Value string
	Label string
}

// Select presents a deliberately small numbered picker. It is used by mutating
// commands such as attach and send; the monitor has its own read-only UI.
func Select(in io.Reader, out io.Writer, title string, choices []Choice) (string, error) {
	if len(choices) == 0 {
		return "", ErrNoChoices
	}
	if len(choices) == 1 {
		return choices[0].Value, nil
	}
	if title != "" {
		fmt.Fprintln(out, title)
	}
	for index, choice := range choices {
		fmt.Fprintf(out, "  %d) %s\n", index+1, choice.Label)
	}
	fmt.Fprint(out, "Select: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read selection: %w", err)
	}
	selected, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || selected < 1 || selected > len(choices) {
		return "", fmt.Errorf("selection must be between 1 and %d", len(choices))
	}
	return choices[selected-1].Value, nil
}

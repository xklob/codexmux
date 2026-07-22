package picker

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestSelect(t *testing.T) {
	var output bytes.Buffer
	value, err := Select(strings.NewReader("2\n"), &output, "Choose", []Choice{
		{Value: "one", Label: "First"},
		{Value: "two", Label: "Second"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if value != "two" {
		t.Fatalf("got %q", value)
	}
	if !strings.Contains(output.String(), "Second") {
		t.Fatalf("picker output missing choice: %q", output.String())
	}
}

func TestSelectOnlyChoice(t *testing.T) {
	value, err := Select(strings.NewReader(""), &bytes.Buffer{}, "", []Choice{{Value: "only", Label: "Only"}})
	if err != nil || value != "only" {
		t.Fatalf("value=%q err=%v", value, err)
	}
}

func TestSelectNoChoices(t *testing.T) {
	_, err := Select(strings.NewReader(""), &bytes.Buffer{}, "", nil)
	if !errors.Is(err, ErrNoChoices) {
		t.Fatalf("expected ErrNoChoices, got %v", err)
	}
}

package identity

import (
	"regexp"
	"testing"
)

func TestNewProducesUUIDv4(t *testing.T) {
	id, err := New()
	if err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !pattern.MatchString(id) {
		t.Fatalf("unexpected UUID: %q", id)
	}
}

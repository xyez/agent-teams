package policy

import (
	"strings"
	"testing"
)

func TestValidateModel(t *testing.T) {
	for _, model := range []string{"", "vendor/model-v1:latest", strings.Repeat("a", 128)} {
		if err := (Role{Model: model}).ValidateModel(); err != nil {
			t.Fatalf("%q: %v", model, err)
		}
	}
	for _, model := range []string{"-model", "two words", "bad\nmodel", "bad\x00model", "bad\u00a0model", strings.Repeat("a", 129)} {
		if err := (Role{Model: model}).ValidateModel(); err == nil {
			t.Fatalf("accepted %q", model)
		}
	}
}

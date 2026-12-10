package fingerprint

import (
	"testing"

	"github.com/antimatter-studios/chore/internal/tmpl"
)

// A glob is walked by chore, so its `$VAR` is chore's to expand; the task's
// scope is a Renderer that also expands.
func TestPatternExpandsDollar(t *testing.T) {
	s := tmpl.New([]string{"SRC=lib"})
	got, err := renderPattern(s, "$SRC/**/*.go")
	if err != nil || got != "lib/**/*.go" {
		t.Errorf("got %q, %v; want lib/**/*.go", got, err)
	}
}

package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/muesli/termenv"
)

// A warning is a prefixed line on the same stream as errors, but never in the
// error colour: nothing failed, and a red line would say it did.
func TestWarnfIsAPrefixedLine(t *testing.T) {
	var b bytes.Buffer
	u := newWith(&b, termenv.Ascii)
	u.Warnf("%q is both a task and a group", "db")
	if got, want := b.String(), "chore: warning: \"db\" is both a task and a group\n"; got != want {
		t.Errorf("Warnf = %q, want %q", got, want)
	}
}

// Styled, the word is still greppable and the message is unchanged.
func TestStyledWarnKeepsTheMessage(t *testing.T) {
	var b bytes.Buffer
	u := newWith(&b, termenv.ANSI256)
	u.Warnf("took the task")
	got := b.String()
	if !strings.Contains(got, "chore:") || !strings.Contains(got, "warning: took the task") {
		t.Errorf("styled Warnf = %q", got)
	}
}

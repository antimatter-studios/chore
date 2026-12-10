package tmpl

import (
	"context"
	"strings"
	"testing"

	"github.com/antimatter-studios/chore/internal/chorefile"
)

func TestExpandDollar(t *testing.T) {
	t.Parallel()
	env := map[string]string{"HOME": "/home/me", "EMPTY": "", "X": "x"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	tests := []struct {
		in, want, err string
	}{
		{in: "$HOME/src", want: "/home/me/src"},
		{in: "${HOME}src", want: "/home/mesrc"},
		{in: "a${EMPTY}b", want: "ab"},          // set-but-empty is a value
		{in: "$$HOME", want: "$HOME"},           // $$ is a literal $
		{in: "cost: $", want: "cost: $"},        // a lone $ is left alone
		{in: "${X:-y}", want: "${X:-y}"},        // bash syntax chore does not speak: left as written
		{in: "${HOME:?}/v", want: "/home/me/v"}, // :? passes a non-empty value through
		{in: "$NOPE", err: "$NOPE is not set"},
		{in: "${NOPE:?}", err: "$NOPE is not set"},
		{in: "${EMPTY:?}", err: "$EMPTY is empty"},
		{in: "${EMPTY:?set it in .env}", err: "$EMPTY: set it in .env"},

		// Names end where a name must: `.`, `-` and `/` stop it, `_` does not.
		{in: "$HOME.bak", want: "/home/me.bak"},
		{in: "$HOME-x", want: "/home/me-x"},
		{in: "$HOME_x", err: "$HOME_x is not set"},

		// `$` that is not a name is left as written — the common literal uses.
		{in: `^foo$`, want: `^foo$`},             // a regex anchor
		{in: `^a$|^b$`, want: `^a$|^b$`},         // ... before an operator
		{in: `\u@\h:\w\$ `, want: `\u@\h:\w\$ `}, // a prompt
		{in: "$1 $@ $? $# $-", want: "$1 $@ $? $# $-"},
		{in: "$(date) $((1+2))", want: "$(date) $((1+2))"},
		{in: "${X", want: "${X"}, // never closed

		// Shell syntax chore does not speak is copied whole, INCLUDING any `$`
		// nested in it: half-expanding it would mean neither what the shell
		// meant nor anything chore does.
		{in: "${X:-$HOME/y}", want: "${X:-$HOME/y}"},
		{in: "${A:-${B:-$HOME/.cache}/x}/z", want: "${A:-${B:-$HOME/.cache}/x}/z"},
		{in: "${#HOME} ${HOME%/*} ${HOME/me/you}", want: "${#HOME} ${HOME%/*} ${HOME/me/you}"},
		{in: "${X:-y} then $HOME", want: "${X:-y} then /home/me"},
	}
	for _, tt := range tests {
		got, err := ExpandDollar("here", tt.in, lookup)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) || !strings.HasPrefix(err.Error(), "here: ") {
				t.Errorf("%q: err = %v, want one naming %q", tt.in, err, tt.err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%q = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

// A template's own `$x` is the template's, and a value a template inserts is
// data: a `$` in it is never expanded.
func TestScopeExpandLeavesTemplatesAlone(t *testing.T) {
	t.Parallel()
	s := New([]string{"HOME=/home/me"}).Push(map[string]string{"ARG": "$HOME"})
	got, err := s.Expand("dir", `$HOME/{{.ARG}}/{{$x := "a"}}{{$x}}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := "/home/me/$HOME/a"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestResolveEnvExpandsDollar(t *testing.T) {
	t.Parallel()
	s := New([]string{"PATH=/usr/bin"})
	got, err := s.ResolveEnv(context.Background(), map[string]chorefile.Var{
		"PATH":   {Value: "$PATH:/opt/bin"}, // its own name reads the inherited value
		"CONFIG": {Value: "$BASE/config"},   // a sibling, ordered by its $ reference
		"BASE":   {Value: "/etc/app"},
		"PRICE":  {Value: "$$5"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"PATH": "/usr/bin:/opt/bin", "CONFIG": "/etc/app/config", "BASE": "/etc/app", "PRICE": "$5"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestResolveEnvRefusesUnset(t *testing.T) {
	t.Parallel()
	_, err := New(nil).ResolveEnv(context.Background(), map[string]chorefile.Var{"K": {Value: "$NOPE"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "$NOPE is not set") {
		t.Errorf("err = %v, want $NOPE is not set", err)
	}
}

// `vars:` is an indirection: it may feed a shell, so its `$` is kept for
// whoever uses it.
func TestResolveKeepsDollarInVars(t *testing.T) {
	t.Parallel()
	got, err := New(nil).Resolve(context.Background(), map[string]chorefile.Var{"X": {Value: "echo $PATH"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["X"] != "echo $PATH" {
		t.Errorf("X = %q, want it literal", got["X"])
	}
}

// dollarNames orders an env: block, so it must see exactly the references
// ExpandDollar will look up: none inside `{{…}}`, none inside syntax it copies.
func TestDollarNames(t *testing.T) {
	t.Parallel()
	got := dollarNames(`$A ${B} ${C:?} $$D {{$E := 1}} ${F:-$G} $1`)
	want := []string{"A", "B", "C"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Text with no `$` takes the fast path and comes back as written, so the large
// majority of values cannot be affected at all.
func TestExpandWithoutDollarIsIdentity(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"", "plain", "{{.X}}", "a{{if .Y}}b{{end}}", `"\n'`} {
		got, err := ExpandOutsideTemplates("w", in, func(string) (string, bool) { return "", false })
		if err != nil || got != in {
			t.Errorf("%q -> %q, %v", in, got, err)
		}
	}
}

// Two env entries that name each other with `$` are a cycle, refused before
// anything runs — exactly as two that name each other with {{.X}} are.
func TestResolveEnvDollarCycle(t *testing.T) {
	t.Parallel()
	_, err := New(nil).ResolveEnv(context.Background(), map[string]chorefile.Var{
		"A": {Value: "$B"}, "B": {Value: "$A"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("err = %v, want a cycle", err)
	}
}

// A `sh:` env value is a script: its `$` is the shell's, and an unset one is
// empty there, as it always was.
func TestResolveEnvLeavesShToTheShell(t *testing.T) {
	t.Parallel()
	cap := capturer(func(script string) string { return "ran: " + script })
	got, err := New(nil).ResolveEnv(context.Background(), map[string]chorefile.Var{"K": {Sh: "echo $NOPE"}}, cap)
	if err != nil || got["K"] != "ran: echo $NOPE" {
		t.Errorf("K = %q, %v; want the script with $NOPE untouched", got["K"], err)
	}
}

type capturer func(string) string

func (c capturer) Capture(_ context.Context, script string) (string, error) { return c(script), nil }

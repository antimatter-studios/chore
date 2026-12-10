package tmpl

import (
	"fmt"
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
)

// Lookup answers a variable by name: the task's own scope, which already holds
// chore's environment beneath its variables.
type Lookup func(name string) (string, bool)

// ExpandDollar replaces $VAR, ${VAR} and ${VAR:?} in a value chore itself
// consumes — a path, an argv word, a hop's host, an env value — where no shell
// will ever see the text to expand it. A shell's own text (a `cmd:` string, a
// `sh:`) never comes here: only the shell knows its environment at that moment.
//
//	$VAR, ${VAR}    the value; unset is an error, set-but-empty is ""
//	${VAR:?}        the value; unset OR empty is an error
//	${VAR:?msg}     the same, with msg as the error
//	$$              a literal $
//
// An unset variable is an error, not an empty string: a path that quietly
// became `/vault.kdbx` because $HOME was not set is the silent-wrong-target
// failure chore exists to remove. `{{.VAR}}` is the spelling for "empty if
// unset".
func ExpandDollar(where, s string, lookup Lookup) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c != '$' {
			b.WriteByte(c)
			i++
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i += 2
			continue
		}
		ref, width := dollarRef(s[i+1:])
		if ref.name == "" {
			// Shell syntax chore does not speak (`${X:-$HOME/y}`) is copied whole,
			// nested `$` and all: expanding the inside of something left as written
			// would make it mean neither what the shell nor what chore would.
			if w := braced(s[i+1:]); w > 0 {
				b.WriteString(s[i : i+1+w])
				i += 1 + w
				continue
			}
			// A lone `$`, or one followed by something that cannot be a name. Left
			// as written rather than guessed at.
			b.WriteByte(c)
			i++
			continue
		}
		value, ok := lookup(ref.name)
		if !ok {
			return "", fmt.Errorf("%s: $%s is not set", where, ref.name)
		}
		if ref.nonEmpty && value == "" {
			if ref.msg != "" {
				return "", fmt.Errorf("%s: $%s: %s", where, ref.name, ref.msg)
			}
			return "", fmt.Errorf("%s: $%s is empty", where, ref.name)
		}
		b.WriteString(value)
		i += 1 + width
	}
	return b.String(), nil
}

type dollar struct {
	name     string
	nonEmpty bool // ${NAME:?}
	msg      string
}

// dollarRef reads a variable reference at the start of s (just past the `$`),
// returning it and how many bytes it occupied. `${HOME}x` and `$HOMEx` are
// different variables, so both forms exist. Inside braces only a bare name or
// `name:?[msg]` is a reference; anything else (`${X:-y}`) is left as written,
// because guessing at the rest of bash's syntax would be worse than refusing it.
func dollarRef(s string) (dollar, int) {
	if s == "" {
		return dollar{}, 0
	}
	if s[0] == '{' {
		end := strings.IndexByte(s, '}')
		if end < 0 {
			return dollar{}, 0
		}
		body := s[1:end]
		name, rest, hasOp := strings.Cut(body, ":?")
		if !chorefile.IsName(name) {
			return dollar{}, 0
		}
		return dollar{name: name, nonEmpty: hasOp, msg: rest}, end + 1
	}
	i := 0
	for i < len(s) && chorefile.IsName(s[:i+1]) {
		i++
	}
	return dollar{name: s[:i]}, i
}

// braced is the width of the balanced `{…}` at the start of s, or 0 if s does
// not start with one or never closes it.
func braced(s string) int {
	if s == "" || s[0] != '{' {
		return 0
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return 0
}

// dollarNames is every variable a text names with `$`, outside `{{…}}`, so a
// block that expands `$` can order itself by those references as well.
func dollarNames(s string) []string {
	var names []string
	eachPlain(s, func(plain string) {
		for i := 0; i < len(plain); i++ {
			if plain[i] != '$' {
				continue
			}
			if i+1 < len(plain) && plain[i+1] == '$' {
				i++
				continue
			}
			if w := braced(plain[i+1:]); w > 0 {
				if ref, _ := dollarRef(plain[i+1:]); ref.name != "" {
					names = append(names, ref.name)
				}
				i += w
				continue
			}
			if ref, w := dollarRef(plain[i+1:]); ref.name != "" {
				names = append(names, ref.name)
				i += w
			}
		}
	})
	return names
}

// eachPlain calls fn with every run of s that lies outside `{{…}}`: a template's
// own `$x` belongs to the template.
func eachPlain(s string, fn func(string)) {
	for s != "" {
		open := strings.Index(s, "{{")
		if open < 0 {
			fn(s)
			return
		}
		fn(s[:open])
		s = s[open:]
		end := strings.Index(s, "}}")
		if end < 0 {
			return
		}
		s = s[end+2:]
	}
}

// ExpandOutsideTemplates expands `$` in s everywhere except inside `{{…}}`.
func ExpandOutsideTemplates(where, s string, lookup Lookup) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for s != "" {
		open := strings.Index(s, "{{")
		if open < 0 {
			open = len(s)
		}
		plain, err := ExpandDollar(where, s[:open], lookup)
		if err != nil {
			return "", err
		}
		b.WriteString(plain)
		s = s[open:]
		if s == "" {
			break
		}
		end := strings.Index(s, "}}")
		if end < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:end+2])
		s = s[end+2:]
	}
	return b.String(), nil
}

// Expand is Render for a value chore consumes itself: `$` is expanded first,
// outside `{{…}}`, then the result is rendered. In that order so a value a
// template inserts is data — a `$` in somebody's argument is never a variable.
func (s *Scope) Expand(where, text string) (string, error) {
	expanded, err := ExpandOutsideTemplates(where, text, s.Get)
	if err != nil {
		return "", err
	}
	return s.Render(expanded)
}

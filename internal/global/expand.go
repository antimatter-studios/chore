package global

import "github.com/antimatter-studios/chore/internal/tmpl"

// Lookup answers a variable by name: the task's own scope, which already holds
// chore's environment beneath its variables.
type Lookup = tmpl.Lookup

// Expand replaces $VAR, ${VAR}, ${VAR:?} and $$ in a value chore itself consumes
// — a hop's host or user, a forward address. See tmpl.ExpandDollar for the rules.
func Expand(where, s string, lookup Lookup) (string, error) {
	return tmpl.ExpandDollar(where, s, lookup)
}

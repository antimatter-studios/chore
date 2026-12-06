package cli

import (
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/global"
)

// A group may have a second name — an alias — so a long address can be typed
// short. `alias: a` on an include, or on a global file, makes `g.a` mean
// `global.agents` and `d.run` mean `db:backup:run`.
//
// Expansion is segment by segment, because an alias belongs to a PARENT: `g` is
// the global root and `a` is the group under it, and only walking the tree gets
// `g.a`. A flat alias→address map would resolve `a` but could not compose.

// group is one group in the index: where it sits, what it is called, and the
// second name it may have.
type group struct {
	address string // canonical: "db:backup" or "global:agents"
	parent  string // the group it sits under, "" for a root
	name    string // its own name, the last segment of address
	alias   string // its `alias:`, or ""
}

// projectGroupIndex is every group a project offers, from its include tree. The
// file's own alias comes from the include that named it.
func projectGroupIndex(p *chorefile.Project) []group {
	groups := make([]group, 0, len(p.Files))
	for ns, f := range p.Files {
		if ns == "" {
			continue
		}
		parent := ""
		if i := strings.LastIndex(ns, ":"); i >= 0 {
			parent = ns[:i]
		}
		groups = append(groups, group{address: ns, parent: parent, name: lastSegment(ns), alias: f.Alias})
	}
	return groups
}

// globalGroupIndex is every group the machine's tree offers, plus its root,
// which is the one group with no file.
func globalGroupIndex(set *global.Set) []group {
	root := strings.TrimSuffix(chorefile.GlobalPrefix, ":")
	groups := make([]group, 0, len(set.Namespaces)+1)
	groups = append(groups, group{address: root, name: root, alias: set.Alias})
	for ns, p := range set.Namespaces {
		parent := root
		if i := strings.LastIndex(ns, ":"); i >= 0 {
			parent = chorefile.GlobalPrefix + ns[:i]
		}
		groups = append(groups, group{
			address: chorefile.GlobalPrefix + ns,
			parent:  parent,
			name:    lastSegment(ns),
			alias:   p.Root.Alias,
		})
	}
	return groups
}

// expand rewrites leading segments that name a group — by its own name or its
// alias — into the group's canonical address, so the rest of the command line
// only ever sees one spelling.
//
//   - `g.a` -> `global:agents`, when the root is aliased `g` and agents `a`.
//   - `d.run` -> `db:backup:run`, when the include for db is aliased `d`.
//
// whole reports that the WHOLE spelling was a group, with no task after it, so
// the caller can list it: a global group is listed with a trailing colon
// (`chore global:agents:`) and a project group without one (`chore db`).
//
// Nothing is expanded when the input is already an exact task name: an exact name
// wins over every translation, dots and all, as it always has.
func expand(input string, groups []group, exact bool) (address string, whole bool) {
	if exact {
		return input, false
	}
	child := map[string]map[string]string{}
	for _, g := range groups {
		if child[g.parent] == nil {
			child[g.parent] = map[string]string{}
		}
		// A real name always beats an alias: `chore g` runs the task `g` when
		// one exists, and only means the root alias when it does not.
		child[g.parent][g.name] = g.address
	}
	for _, g := range groups {
		if g.alias == "" {
			continue
		}
		if _, taken := child[g.parent][g.alias]; taken {
			continue
		}
		child[g.parent][g.alias] = g.address
	}

	parts := strings.Split(input, ".")
	at, used := "", 0
	for used < len(parts) {
		next, ok := child[at][parts[used]]
		if !ok {
			break
		}
		at = next
		used++
	}
	switch {
	case used == 0:
		return input, false
	case used == len(parts):
		return at, true
	}
	return at + ":" + strings.Join(parts[used:], ":"), false
}

func lastSegment(s string) string {
	if i := strings.LastIndex(s, ":"); i >= 0 {
		return s[i+1:]
	}
	return s
}

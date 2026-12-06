package cli

import (
	"slices"
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/global"
	"github.com/antimatter-studios/chore/internal/ui"
)

// A name on the command line is either a task to RUN or a GROUP to list. The
// group is the container a task lives in: the file that declares it, or the
// prefix its address shares with its neighbours. Listing one is the same
// question `chore --list` answers for the whole project, narrowed to a subtree.
//
// Dots stand in for the colons of an address, so `db.backup` is `db:backup`.
// A trailing dot says "the group, not a task", and is the only way to reach a
// group whose name a task also uses — `chore db.` lists db's tasks even when a
// task is called db. Without it a task wins, because running something is what
// `chore <name>` has always meant; a group of the same name is named on stderr
// rather than silently passed over.

// resolution is what one spelling turned out to refer to. At most one of task
// and group is set. ambiguous is set instead when two addresses translate to the
// same spelling, and shadowed names the group a chosen task hides.
type resolution struct {
	task       string
	group      string
	shadowed   string
	ambiguous  []string
	groupAmbig bool // ambiguous names groups rather than tasks
}

// resolveName answers what one spelling refers to.
//
// Precedence is an exact task name, then the task address with the most
// separators, then a group. Exact first because `a.literal` is a task someone
// named with a dot in it, not a shortcut for `a:literal`. Most separators
// because `a:x.y` and `a:x:y` can both translate to `a.x.y`, and the deeper
// reading is the more specific one — the rule the dotted project lookup has
// always used.
func resolveName(tasks map[string]*chorefile.Task, groups []string, input string) resolution {
	if strings.HasSuffix(input, ".") {
		group, matches := pickGroup(groups, strings.TrimSuffix(input, "."))
		switch {
		case len(matches) > 1:
			return resolution{ambiguous: matches, groupAmbig: true}
		case group != "":
			return resolution{group: group}
		}
		return resolution{}
	}

	if _, ok := tasks[input]; ok {
		return resolution{task: input, shadowed: oneGroup(groups, input)}
	}
	if task, matches := pickTask(tasks, input); len(matches) > 1 {
		return resolution{ambiguous: matches}
	} else if task != "" {
		return resolution{task: task, shadowed: oneGroup(groups, input)}
	}

	group, matches := pickGroup(groups, input)
	if len(matches) > 1 {
		return resolution{ambiguous: matches, groupAmbig: true}
	}
	return resolution{group: group}
}

// pickTask returns the task address one spelling translates to, and every
// address that tied at the deepest reading.
func pickTask(tasks map[string]*chorefile.Task, input string) (string, []string) {
	matches := []string{}
	best := 0
	for name := range tasks {
		if strings.ReplaceAll(name, ":", ".") != input {
			continue
		}
		switch depth := strings.Count(name, ":"); {
		case depth < best:
			continue
		case depth > best:
			matches = matches[:0]
			best = depth
		}
		matches = append(matches, name)
	}
	slices.Sort(matches)
	if len(matches) == 1 {
		return matches[0], matches
	}
	return "", matches
}

// pickGroup returns the group one spelling translates to, and every group that
// tied at the deepest reading.
func pickGroup(groups []string, input string) (string, []string) {
	matches := []string{}
	best := 0
	for _, group := range groups {
		if strings.ReplaceAll(group, ":", ".") != input {
			continue
		}
		switch depth := strings.Count(group, ":"); {
		case depth < best:
			continue
		case depth > best:
			matches = matches[:0]
			best = depth
		}
		matches = append(matches, group)
	}
	slices.Sort(matches)
	if len(matches) == 1 {
		return matches[0], matches
	}
	return "", matches
}

// oneGroup is the group a task hides, and "" when there is none or the reading
// is ambiguous. Ambiguity is not reported here: the task already won, so there
// is nothing to disambiguate.
func oneGroup(groups []string, input string) string {
	group, matches := pickGroup(groups, input)
	if len(matches) == 1 {
		return group
	}
	return ""
}

// projectGroups is every group a project offers: a namespace a file declares, so
// an include with no tasks still lists, plus every prefix of a task address, so
// `k3s:pods` makes `k3s` a group whether or not a file is named for it.
func projectGroups(p *chorefile.Project) []string {
	groups := make([]string, 0, len(p.Files))
	seen := make(map[string]bool, len(p.Files))
	for ns := range p.Files {
		if ns == "" || seen[ns] {
			continue
		}
		seen[ns] = true
		groups = append(groups, ns)
	}
	groups = addPrefixes(groups, seen, p.Tasks)
	slices.Sort(groups)
	return groups
}

// globalGroups is every group the machine's own tree offers, addressed with the
// `global:` prefix so one resolver serves both trees.
func globalGroups(set *global.Set) []string {
	groups := make([]string, 0, len(set.Namespaces))
	seen := make(map[string]bool, len(set.Namespaces))
	for ns := range set.Namespaces {
		group := chorefile.GlobalPrefix + ns
		if seen[group] {
			continue
		}
		seen[group] = true
		groups = append(groups, group)
	}
	groups = addPrefixes(groups, seen, globalTasks(set))
	slices.Sort(groups)
	return groups
}

// globalTasks is every global task by its canonical address, so one spelling can
// be compared against them all without knowing which file it lives in.
func globalTasks(set *global.Set) map[string]*chorefile.Task {
	all := make(map[string]*chorefile.Task)
	for _, p := range set.Namespaces {
		for name, t := range p.Tasks {
			all[name] = t
		}
	}
	return all
}

// addPrefixes records every proper prefix of a task address as a group. Internal
// tasks are skipped: a helper factored out of two tasks is part of their
// implementation, and it should not invent a group someone can list.
func addPrefixes(groups []string, seen map[string]bool, tasks map[string]*chorefile.Task) []string {
	for name, t := range tasks {
		if t != nil && t.Internal {
			continue
		}
		parts := strings.Split(name, ":")
		for i := 1; i < len(parts); i++ {
			group := strings.Join(parts[:i], ":")
			if seen[group] {
				continue
			}
			seen[group] = true
			groups = append(groups, group)
		}
	}
	return groups
}

// globalProject is the project that owns one global group. A group nested deeper
// than a file — `global:agents:work` — is listed through the file that starts
// it, because that file is the root of its tree.
func globalProject(set *global.Set, group string) (*chorefile.Project, error) {
	ns, _, _ := strings.Cut(strings.TrimPrefix(group, chorefile.GlobalPrefix), ":")
	return set.Project(ns)
}

// listGroup prints one group: its own tasks and the groups nested in it, under
// the same heading `chore --list` uses. It is the same listing, filtered, so a
// group and a project cannot drift into two formats.
func listGroup(out *ui.UI, p *chorefile.Project, address string) {
	out.List(groupsUnder(listing(p), address))
}

// groupsUnder keeps the groups at or below one address.
func groupsUnder(groups []ui.Group, address string) []ui.Group {
	within := address + ":"
	kept := make([]ui.Group, 0, len(groups))
	for _, g := range groups {
		if g.Name == address || strings.HasPrefix(g.Name, within) {
			kept = append(kept, g)
		}
	}
	return kept
}

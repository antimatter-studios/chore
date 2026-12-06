package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/global"
	"github.com/antimatter-studios/chore/internal/ui"
)

// globalDirOverride lets a test point the loader at a temp directory without
// moving the user's real HOME around. Empty everywhere else.
var globalDirOverride string

// dialerOverride lets a test route tasks through its own ssh server and agent.
var dialerOverride *global.Dialer

// effectiveGlobalDir is the directory global tasks are read from: the override a
// test sets, or the XDG location. Register checks the same one the loader uses,
// so a name cannot pass registration and then collide at load.
func effectiveGlobalDir() (string, error) {
	if globalDirOverride != "" {
		return globalDirOverride, nil
	}
	return global.Dir()
}

// loadGlobals reads every file in global.d. Called for EVERY run, project or
// global, so anything declared there can be named from anywhere.
func loadGlobals() (*global.Set, error) {
	dir, err := effectiveGlobalDir()
	if err != nil {
		return nil, err
	}
	set, err := global.Load(dir)
	if err != nil {
		return nil, err
	}
	// Registered groups are somebody else's files: one that cannot be loaded is
	// a state to show, not a reason to take every task on the machine away.
	if err := global.AttachRegistry(set); err != nil {
		return nil, err
	}
	return set, nil
}

// globalMain answers everything under `global:`. The prefix only says which
// file a task is in; once that file is found the task runs exactly as a
// project's does, through runProject — arguments, flags, --help, --dry, `--`.
//
//	chore global:                   the files installed here
//	chore global:homelab:           the tasks in one
//	chore global:homelab:k3s:pods   run one
func globalMain(stdout, stderr io.Writer, out, errUI *ui.UI, rest []string, opts options, set *global.Set) int {
	if set == nil {
		var err error
		set, err = loadGlobals()
		if err != nil {
			errUI.Errorf("%v", err)
			return 1
		}
	}
	address := strings.TrimPrefix(rest[0], chorefile.GlobalPrefix)
	if address == "" {
		set.ListNamespaces(out.Writer())
		return 0
	}
	ns, task, ok := set.Find(address)
	if ok && task == "" && !strings.HasSuffix(address, ":") {
		errUI.Errorf("global:%s names a file, not a task — `chore global:%s:` lists what is in it", ns, ns)
		return 1
	}
	if !ok || task == "" {
		// A trailing colon, or a group that only CONTAINS other groups, is a
		// request to LOOK. `global:work` has no file of its own, so it is
		// gathered from the groups nested in it rather than refused.
		group := chorefile.GlobalPrefix + strings.TrimSuffix(address, ":")
		if err := listGlobalGroup(out, set, group); err == nil {
			return 0
		}
		// Not a group either: say which namespace was meant, and what IS
		// installed — the answer is almost always a typo.
		if first, _, _ := strings.Cut(address, ":"); first != "" {
			if _, err := set.Project(first); err != nil {
				errUI.Errorf("%v", err)
				return 1
			}
		}
		errUI.Errorf("no global group %q", strings.TrimSuffix(group, ":"))
		return 1
	}

	p, err := set.Project(ns)
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	if _, ok := p.Tasks[rest[0]]; !ok {
		errUI.Errorf("no task %q in global:%s: (%s)%s", task, ns, p.Root.Path, globalSuggest(set, ns))
		return 1
	}
	return runProject(p, rest, opts, stdout, stderr, out, errUI)
}

// listGlobalGroup prints one group's tasks and the groups nested in it.
//
// It takes an ADDRESS rather than a namespace because the two differ: a group
// that only contains other groups — `global:work` with `parent: work` on
// agents.yaml — has no file of its own, so its children are gathered rather
// than refused. A namespace is listed through its own project.
func listGlobalGroup(out *ui.UI, set *global.Set, address string) error {
	var groups []ui.Group
	if ns, _, ok := set.Find(address); ok {
		if p, err := set.Project(ns); err == nil {
			groups = groupsUnder(listing(p), address)
		}
	}
	if len(groups) == 0 {
		for _, group := range globalGroups(set) {
			ns := strings.TrimPrefix(group, chorefile.GlobalPrefix)
			p, err := set.Project(ns)
			if err != nil {
				continue
			}
			groups = append(groups, groupsUnder(listing(p), address)...)
		}
	}
	if len(groups) == 0 {
		return fmt.Errorf("no global group %q in %s", address, set.Dir)
	}
	out.List(groups)
	return nil
}

func globalSuggest(set *global.Set, ns string) string {
	tasks, _ := set.Tasks(ns)
	if len(tasks) == 0 {
		return ""
	}
	names := make([]string, len(tasks))
	for i, t := range tasks {
		names[i] = strings.TrimPrefix(t.Name, chorefile.GlobalPrefix+ns+":")
	}
	return " — it has: " + strings.Join(names, ", ")
}

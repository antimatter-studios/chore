// Package loader turns a Taskfile on disk into a chorefile.Project: it reads the
// root file, resolves `includes` depth-first, and flattens every task into one
// namespaced map (`postgres:up`, `a:b:migrate`).
//
// The rule that matters here is variable flow. Task flattens an included file's
// variables into the parent's namespace, so two includes silently overwrite each
// other — the reason rest-mail cannot include reference-mailserver at all. In
// this loader there is exactly ONE variable flow between files: an include's
// `vars:` block is merged down onto the included file's own vars (the include
// wins). Nothing flows upward from a child, and nothing flows sideways between
// siblings; two includes of the same path each decode their own File, so each
// gets its own copy of the vars.
//
// Everything the loader discovers is written back into the schema types
// (Name, File, Path, Dir, RootDir) — no side tables — so later packages only
// need the *chorefile.Project.
package loader

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
)

// DefaultFilename is the file looked for when a path (the root argument, an
// include's `taskfile:`, or its `dir:`) names a directory rather than a file.
const DefaultFilename = "chores.yml"

// Filenames are the names an include may resolve to when it names a directory,
// in order. Taskfile.yml is accepted last so an included peer repository that
// still ships one keeps working.
var Filenames = []string{"chores.yml", "chores.yaml", "Taskfile.yml", "Taskfile.yaml"}

// chore:manual includes
// title: Includes
// summary: pulling in another taskfile without variable bleed
// aliases: include, inherit, namespaces
// order: 10
//
// # Includes
//
// ```yaml
// includes:
//   monitoring:
//     taskfile: tasks/monitoring.yml
//     dir: ../monitoring          # where its tasks RUN
//     vars: {IP: '{{.POSTGRES_IP}}'}
//     optional: true
//     inherit: false              # the default
//     alias: mon                  # `chore mon.up` runs `monitoring:prometheus:up`
//     parent: work                # `work:monitoring:…`, not `monitoring:…`
// ```
//
// Tasks arrive namespaced: `monitoring:prometheus:up`.
//
// **An included file sees ONLY what is mapped to it**, plus the outside world.
// This is the structural fix. go-task flattens an included file's variables into
// the parent's namespace, so two includes silently overwrite each other's
// values — which is why one real project could not include a second at all and
// had to shell out to another `task -d` instead.
//
// `vars:` on the include is resolved where it is WRITTEN — in the parent — so
// `{IP: '{{.POSTGRES_IP}}'}` means the parent's POSTGRES_IP. Resolving it inside
// the include, which deliberately sees nothing, would yield an empty string and a
// host address with a hole in it.
//
// `inherit: true` brings the including file's variables in as a layer BELOW the
// file's own, so a global config can be declared once at the root without every
// include listing every name — and a file still wins on any name it defines
// itself. Off by default, because a file that silently sees everything above it
// is the bleed this format is known for.
//
// `optional: true` tolerates the file being absent. `flatten: true` drops the
// namespace prefix.
//
// `alias:` is a second name for this include's group, so `mon.up` reaches
// `monitoring:prometheus:up`. It is declared on the include and not in the
// included file, because the include is where the group is NAMED: one file
// included twice is two groups, and a name in the file would name both. Aliases
// stack, because each one names a group in the tree: with the global root
// aliased `g` in `config.yaml`, `global.agents` is `g.a`.
//
// `parent:` nests this include's group under another group's address instead of
// the including file's, so groups can be stacked where they are used rather than
// only in a directory: `parent: work` on `monitoring` gives
// `work:monitoring:…`. A project may not name `global:` here — that would let a
// cloned repository add a task to the machine's own tree, which is what
// `--register` is for.
//
// A `lifecycle:` block in an included file is IGNORED. Only the root file's runs.

// Load reads the Taskfile at path — a file, or a directory holding
// Taskfile.yml — and every file it includes, and returns the flattened project.
func Load(path string) (*chorefile.Project, error) {
	return loadPath(path, "")
}

// LoadGlobal reads one file from global.d as the namespace ns: an ordinary
// taskfile, loaded the ordinary way, whose tasks are addressed as
// `global:<ns>:<task>`. The prefix is the ONLY difference. There is no second
// schema and no second loader, which is what #68 was about.
//
// The namespace is the filename, so the file needs no `name:`. One written when
// it was required still loads, as long as it agrees with the filename: a
// namespace spelled two ways is one of them wrong.
func LoadGlobal(path, ns string) (*chorefile.Project, error) {
	if ns == "" || strings.ContainsAny(ns, ": \t") {
		return nil, fmt.Errorf("%s: %q cannot be a namespace — the filename is the word after `global:`,"+
			" so it may not contain a colon or a space", path, ns)
	}
	return loadPath(path, ns)
}

func loadPath(path, globalNS string) (*chorefile.Project, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("taskfile %s: %w", path, err)
	}
	rootPath, err := locate(abs)
	if err != nil {
		return nil, fmt.Errorf("taskfile %s: %w", abs, err)
	}

	global := globalNS != ""
	prefix := ""
	if global {
		prefix = chorefile.GlobalPrefix + globalNS
	}
	entries, err := load(request{path: rootPath, prefix: prefix})
	if err != nil {
		return nil, err
	}
	root := entries[0].file
	if !global && root.Name != "" {
		return nil, fmt.Errorf("%s: `name:` is only meaningful in a file under global.d, where it must match the filename", root.Path)
	}
	if global && root.Name != "" && root.Name != globalNS {
		return nil, fmt.Errorf("%s: `name: %s` disagrees with the filename — the namespace is the filename,"+
			" so this file is `global:%s:`; drop `name:`, or rename the file", root.Path, root.Name, globalNS)
	}
	for _, e := range entries[1:] {
		if e.file.Name != "" {
			return nil, fmt.Errorf("%s: `name:` is only meaningful in a file under global.d, where it must match the filename", e.file.Path)
		}
	}
	if global && root.ParentGroup != "" {
		// `parent:` nests this file's group under another group's address, so
		// a group can be stacked where it is wanted rather than only where its
		// filename puts it. Every prefix below moves with it, or the includes
		// would stay where the file used to be.
		if err := chorefile.CheckGroupName(root.ParentGroup); err != nil {
			return nil, fmt.Errorf("%s: `parent:` %w", root.Path, err)
		}
		old := chorefile.GlobalPrefix + globalNS
		next := chorefile.GlobalPrefix + root.ParentGroup + ":" + globalNS
		// By INDEX, not by value: `for _, e := range entries` copies the
		// entry, so the new prefix is written to the copy and thrown away —
		// and only e.file.Namespace would move, because it is a pointer.
		// That left the group under one name and its tasks under another.
		for i := range entries {
			entries[i].prefix = reprefix(entries[i].prefix, old, next)
			entries[i].file.Namespace = reprefix(entries[i].file.Namespace, old, next)
		}
	}
	for _, e := range entries {
		e.file.Global = global
	}
	tasks, err := register(entries, global)
	if err != nil {
		return nil, err
	}
	files := make(map[string]*chorefile.File, len(entries))
	for _, e := range entries {
		files[e.prefix] = e.file
	}
	p := &chorefile.Project{
		Root:  root,
		Tasks: tasks,
		// RootDir is the directory physically holding the root file, even if the
		// root file were reached through a symlinked path: it is {{.ROOT_DIR}}
		// and the default working directory for every task.
		RootDir: filepath.Dir(root.Path),
		Files:   files,
	}
	// Only what this tree can see. A reference into global.d is checked when the
	// global files are attached — see Check.
	if err := Check(p, false); err != nil {
		return nil, err
	}
	return p, nil
}

// entry is one loaded file plus the namespace its tasks live under ("" for the
// root, "postgres" for an include, "a:b" for a nested one). The slice of
// entries produced by load() is in deterministic order — a file before its
// includes, includes in sorted key order — so duplicate-name errors are stable.
type entry struct {
	prefix string
	file   *chorefile.File
}

// request is one file to read, as described by the file that includes it.
type request struct {
	path    string                   // absolute path of the file to read
	prefix  string                   // namespace for its tasks
	vars    map[string]chorefile.Var // the include's `vars:`, resolved in the includING file
	parent  *chorefile.File          // the file that included this one, nil for the root
	inherit bool                     // the include's `inherit:`
	dir     string                   // the include's `dir:`, absolute, or ""
	chain   []string                 // absolute paths of the ancestors, for cycle detection
	alias   string                   // the include's `alias:`, a second name for its group
}

func load(req request) ([]entry, error) {
	// A cycle is checked before reading, so A→B→A errors instead of recursing
	// until the stack dies.
	if i := slices.Index(req.chain, req.path); i >= 0 {
		cycle := append(slices.Clone(req.chain[i:]), req.path)
		return nil, fmt.Errorf("include cycle: %s", strings.Join(cycle, " -> "))
	}

	data, err := os.ReadFile(req.path)
	if err != nil {
		return nil, fmt.Errorf("read taskfile: %w", err)
	}
	f, err := chorefile.Decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", req.path, err)
	}

	f.Path = req.path
	f.Namespace = req.prefix
	f.Dir = filepath.Dir(req.path)
	if req.dir != "" {
		// An include's `dir:` is the working directory mapped in for this file's
		// tasks. Recorded in WorkDir, where the runner reads it, AND in Dir, which
		// is what dotenv paths and {{.TASKFILE_DIR}} resolve against. Relative
		// include paths below use filepath.Dir(f.Path) directly, so they still
		// resolve against the directory physically holding this file.
		f.Dir = req.dir
		f.WorkDir = req.dir
	}
	// The include's vars are NOT merged into this file's own: they belong to the
	// parent's scope and are resolved there. Merging them here is what made
	// '{{.POSTGRES_IP}}' render empty — the name it refers to exists in the file
	// that wrote the mapping, not in this one.
	// Two includes of one file claiming the same alias are siblings with one
	// spelling between them, so it is refused where it is written. Which one won
	// would otherwise depend on the order the map happened to be read in.
	aliases := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(f.Includes)) {
		inc := f.Includes[name]
		if inc == nil || inc.Alias == "" {
			continue
		}
		if other, dup := aliases[inc.Alias]; dup {
			return nil, fmt.Errorf("%s: includes %q and %q both have the alias %q — one name for one group", req.path, other, name, inc.Alias)
		}
		aliases[inc.Alias] = name
	}
	f.IncludeVars = req.vars
	f.Parent = req.parent
	f.Inherit = req.inherit
	if req.alias != "" && f.Alias != "" && f.Alias != req.alias {
		return nil, fmt.Errorf("%s: `alias: %s` disagrees with the include's `alias: %s` — the include names this group", req.path, f.Alias, req.alias)
	}
	if f.Alias != "" && req.alias == "" && !strings.HasPrefix(req.prefix, chorefile.GlobalPrefix) {
		// A project's own file is not where its group is named: the include is.
		// Accepting it here would give one group two declaration sites, and which
		// one won would depend on load order.
		return nil, fmt.Errorf("%s: only a file under global.d has a group to alias — a project's group is named by its include", req.path)
	}
	if f.Register && req.parent != nil {
		// Only the project's own file may ask: an included file is part of it,
		// and asking from there would offer the include as a group of its own.
		return nil, fmt.Errorf("%s: `register:` belongs on the project's own file, not on an included one", req.path)
	}
	if f.ParentGroup != "" && !strings.HasPrefix(req.prefix, chorefile.GlobalPrefix) {
		// A project's groups are nested by the include that names them, which
		// is where `parent:` goes. Accepting it here would nest the file's
		// whole subtree above it, and a file included twice would nest twice.
		return nil, fmt.Errorf("%s: `parent:` in a project is set on the include that names the group, not in the file", req.path)
	}
	if req.alias != "" {
		if err := chorefile.CheckGroupName(req.alias); err != nil {
			return nil, fmt.Errorf("%s: include alias %q %w", req.path, req.alias, err)
		}
		f.Alias = req.alias
	}

	entries := []entry{{prefix: req.prefix, file: f}}
	chain := append(slices.Clone(req.chain), req.path)

	// Sorted so that any error — and any later output derived from Tasks — is
	// the same on every run and on every machine.
	for _, name := range slices.Sorted(maps.Keys(f.Includes)) {
		inc := f.Includes[name]
		if inc == nil { // `includes: {ns:}` — nothing to pull in
			continue
		}
		child, skip, err := childRequest(f, name, inc, req.prefix, chain)
		if err != nil {
			return nil, err
		}
		if skip {
			continue
		}
		sub, err := load(child)
		if err != nil {
			return nil, err
		}
		entries = append(entries, sub...)
	}
	return entries, nil
}

// childRequest resolves one include against the file that declares it. skip is
// true when the include is `optional:` and its file is absent.
func childRequest(f *chorefile.File, name string, inc *chorefile.Include, prefix string, chain []string) (req request, skip bool, err error) {
	base := inc.Taskfile
	if base == "" {
		// `dir:` alone means "the Taskfile.yml in that directory".
		base = inc.Dir
	}
	if base == "" {
		return request{}, false, fmt.Errorf("%s: include %q: neither taskfile nor dir is set", f.Path, name)
	}

	// Relative to the INCLUDING file's own directory — not the process working
	// directory, and not the root file's directory, so a subtree of Taskfiles
	// can be moved or included from anywhere.
	from := filepath.Dir(f.Path)
	candidate := resolveAgainst(from, base)

	path, err := locate(candidate)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && inc.Optional {
			return request{}, true, nil
		}
		return request{}, false, fmt.Errorf("%s: include %q: %s: %w", f.Path, name, candidate, err)
	}

	dir := ""
	if inc.Dir != "" {
		dir = resolveAgainst(from, inc.Dir)
	}
	if inc.Flatten && (inc.Parent != "" || inc.Alias != "") {
		// flatten keeps the included tasks' bare names, so there is no group to
		// name or nest. Refused rather than silently ignored: an `alias:` that
		// does nothing is a name someone will type and blame on a typo.
		return request{}, false, fmt.Errorf("%s: include %q: `flatten` keeps the included tasks' bare names, so there is no group to name or nest", f.Path, name)
	}
	if !inc.Flatten {
		// A `parent:` nests this include's group under another group's address
		// instead of the including file's, so a group can be stacked where it is
		// used. A project may not name `global:` — the reserved-prefix check in
		// register refuses it, because a cloned repo must not add tasks to the
		// machine's own tree.
		base := prefix
		if inc.Parent != "" {
			if err := chorefile.CheckGroupName(inc.Parent); err != nil {
				return request{}, false, fmt.Errorf("%s: include %q: `parent:` %w", f.Path, name, err)
			}
			base = inc.Parent
		}
		// flatten keeps the included tasks' bare names, so the include
		// contributes no namespace segment at all.
		prefix = qualify(base, name)
	}
	if inc.Alias != "" {
		if err := chorefile.CheckGroupName(inc.Alias); err != nil {
			return request{}, false, fmt.Errorf("%s: include %q: `alias:` %w", f.Path, name, err)
		}
	}
	return request{path: path, prefix: prefix, vars: inc.Vars, dir: dir, chain: chain,
		parent: f, inherit: inc.Inherit, alias: inc.Alias}, false, nil
}

// register flattens the loaded files into Project.Tasks and fills in the fields
// the loader owns (Name, File). It takes the whole entry list because aliases
// are resolved in a second pass: an alias must never shadow a real task just
// because its file happened to be included first.
func register(entries []entry, globalTaskfile bool) (map[string]*chorefile.Task, error) {
	tasks := make(map[string]*chorefile.Task)

	for _, e := range entries {
		for _, name := range slices.Sorted(maps.Keys(e.file.Tasks)) {
			t := e.file.Tasks[name]
			if t == nil {
				// `build:` with an empty body is legal YAML and a no-op task;
				// materialise it so nothing downstream has to nil-check.
				t = &chorefile.Task{}
				e.file.Tasks[name] = t
			}
			key := qualify(e.prefix, name)
			// `global:` belongs to the machine's own task surface, which the command
			// line answers before it ever looks for a taskfile — so a project task
			// under that name could never be reached. Refused where it is written
			// rather than left to be a task that exists and cannot be run, which is
			// the silent failure this loader exists to remove.
			// In a global file the same word would be unreachable for the opposite
			// reason: `global:ssh:global:x` is an address with two readings.
			if globalTaskfile && strings.HasPrefix(name, chorefile.GlobalPrefix) {
				return nil, fmt.Errorf("%s: task %q is named with the `global:` prefix, which is how an address is written —"+
					" it could never be reached, and it would make `deps: [%s]` ambiguous", e.file.Path, name, name)
			}
			if !globalTaskfile && (key == "global" || strings.HasPrefix(key, "global:")) {
				return nil, fmt.Errorf("%s defines %q, but `global:` is reserved for machine-wide tasks"+
					" (`chore help global`) and the command line answers it before any taskfile is read,"+
					" so this task could never run — rename it", e.file.Path, key)
			}
			if prev, dup := tasks[key]; dup {
				return nil, fmt.Errorf("duplicate task %q: defined in %s and in %s", key, prev.File.Path, e.file.Path)
			}
			t.Name = key
			t.File = e.file
			tasks[key] = t
		}
	}

	for _, e := range entries {
		for _, name := range slices.Sorted(maps.Keys(e.file.Tasks)) {
			t := e.file.Tasks[name]
			for _, alias := range t.Aliases {
				key := qualify(e.prefix, alias)
				if prev, dup := tasks[key]; dup {
					return nil, fmt.Errorf("alias %q of task %q in %s collides with task %q in %s",
						key, t.Name, e.file.Path, prev.Name, prev.File.Path)
				}
				tasks[key] = t
			}
		}
	}
	return tasks, nil
}

// locate turns a path into the Taskfile to read: a directory means the
// conventional Taskfile.yml inside it. A wrapped fs.ErrNotExist is returned
// when nothing is there, which is what `optional:` keys off — any other error
// (a permission problem, say) is reported even for an optional include.
func locate(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return path, nil
	}
	// A peer repository included by directory may still ship a Taskfile.yml, so
	// try the chore names first and fall back rather than refusing to load it.
	var firstErr error
	for _, name := range Filenames {
		inner := filepath.Join(path, name)
		if _, err := os.Stat(inner); err == nil {
			return inner, nil
		} else if firstErr == nil {
			firstErr = err
		}
	}
	return "", firstErr
}

func resolveAgainst(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func qualify(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + ":" + name
}

// reprefix moves one namespace from old to next, so every prefix below a file
// with `parent:` moves with it. Exact and descendant only: a namespace that
// merely starts with the same letters is a different group.
func reprefix(ns, old, next string) string {
	switch {
	case ns == old:
		return next
	case strings.HasPrefix(ns, old+":"):
		return next + ns[len(old):]
	}
	return ns
}

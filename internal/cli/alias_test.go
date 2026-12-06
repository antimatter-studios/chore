package cli

import "testing"

func TestExpand(t *testing.T) {
	groups := []group{
		{address: "global", name: "global", alias: "g"},
		{address: "global:agents", parent: "global", name: "agents", alias: "a"},
		{address: "global:ssh", parent: "global", name: "ssh"},
		{address: "db", name: "db", alias: "d"},
		{address: "db:backup", parent: "db", name: "backup"},
	}
	for _, tc := range []struct {
		in    string
		want  string
		whole bool
	}{
		{"g.a", "global:agents", true},
		{"g.a.limit", "global:agents:limit", false},
		{"g", "global", true},
		{"d.run", "db:run", false},
		{"d.backup.run", "db:backup:run", false},
		// A real group name needs no alias, so `db.run` already works.
		{"db.run", "db:run", false},
		{"build", "build", false},
		{"unrelated.name", "unrelated.name", false},
	} {
		got, whole := expand(tc.in, groups, false)
		if got != tc.want || whole != tc.whole {
			t.Errorf("expand(%q) = %q %v, want %q %v", tc.in, got, whole, tc.want, tc.whole)
		}
	}

	// An exact task name wins over every translation, dots and all.
	if got, _ := expand("g.a", groups, true); got != "g.a" {
		t.Errorf("an exact task name was expanded: %q", got)
	}
}

func TestARealNameBeatsAnAlias(t *testing.T) {
	groups := []group{
		{address: "real", name: "g"},
		{address: "global", name: "global", alias: "g"},
	}
	if got, _ := expand("g", groups, false); got != "real" {
		t.Errorf("expand(g) = %q, want the real group, not the alias target", got)
	}
}

// An include's `alias:` is a second name for that group, so a long address can
// be typed short — and an alias is declared on the include, because that is where
// the group is named.
func TestAnIncludeAliasIsAShortName(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    alias: d\ntasks:\n  plain:\n    cmd: echo plain\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo aliased\n",
	})

	got := runMain(t, dir, "d.run")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "aliased")

	// The group's own listing still works, with no alias involved.
	got = runMain(t, dir, "db")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "db:run")
}

// A `parent:` nests an include's group under another group's address, so groups
// can be stacked where they are used rather than only in a directory.
func TestAnIncludeParentStacksTheGroup(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    parent: work\ntasks:\n  plain:\n    cmd: echo plain\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo stacked\n",
	})

	got := runMain(t, dir, "work.db.run")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "stacked")

	got = runMain(t, dir, "work.db")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "work:db:run")
}

// A project may not name `global:` as a parent: that would let a cloned repo put
// a task into the machine's own tree, which is what registration is for. It is
// refused when the project loads, and the address it would produce is not even
// reachable from the command line — `global.` is answered before any project.
func TestAnIncludeParentCannotNameGlobal(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    parent: global\ntasks:\n  plain:\n    cmd: echo plain\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo nope\n",
	})

	got := runMain(t, dir, "plain")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "global:", "reserved")
}

// A group's name is one segment, so an alias with a dot is refused where it is
// written rather than becoming an address nobody can predict.
func TestAnAliasWithADotIsRefused(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    alias: a.b\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo nope\n",
	})

	got := runMain(t, dir, "db.run")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "may not contain a dot")
}

// `flatten` keeps the included tasks' bare names, so there is no group to name
// or nest. Refused rather than silently dropping the alias.
func TestFlattenWithAnAliasIsRefused(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    flatten: true\n    alias: d\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo nope\n",
	})

	got := runMain(t, dir, "run")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "flatten", "no group")
}

// A project's own file is not where its group is named, so an `alias:` there is
// refused rather than becoming a second declaration site whose winner depends on
// load order.
func TestAProjectFileCannotDeclareAnAlias(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "alias: d\ntasks:\n  plain:\n    cmd: echo plain\n",
	})

	got := runMain(t, dir, "plain")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "only a file under global.d")
}

// Two names for one group, disagreeing, is refused: the include is the
// declaration site, and picking one silently is how a file means something nobody
// wrote.
func TestAnAliasThatDisagreesWithTheIncludeIsRefused(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n    alias: d\n",
		"nested.yml": "alias: x\ntasks:\n  run:\n    cmd: echo nope\n",
	})

	got := runMain(t, dir, "d.run")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "disagrees", "alias")
}

// The config's `alias:` names the global root, and a global file's `alias:`
// names its group, so `g.a` is `global.agents` — a tree, not a flat rename.
func TestTheRootAliasAndAGroupAliasStack(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "alias: a\ntasks:\n  next:\n    cmd: echo via-alias\n",
	})
	installRegistry(t, "alias: g\n")
	empty := t.TempDir()

	got := runMain(t, empty, "g.a.next")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "via-alias")

	// The whole spelling is a group, so it lists rather than erroring.
	got = runMain(t, empty, "g.a")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:agents:next")

	// The root alone is the global tree's root.
	got = runMain(t, empty, "g")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global tasks")
}

// Two includes of one file claiming the same alias are siblings with one
// spelling between them, so it is refused where it is written: which one won
// would otherwise depend on the order a map happened to be read in.
func TestTwoIncludesWithOneAliasAreRefused(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  a:\n    taskfile: nested.yml\n    alias: d\n  b:\n    taskfile: nested.yml\n    alias: d\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo nope\n",
	})

	got := runMain(t, dir, "--list")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "both have the alias", `"d"`)
}

// The same rule across the machine's files: they are all children of the one
// global root, so two aliases there are siblings too.
func TestTwoGlobalFilesWithOneAliasAreRefused(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "alias: a\ntasks:\n  next:\n    cmd: echo a\n",
		"ssh.yaml":    "alias: a\ntasks:\n  unlock:\n    cmd: echo b\n",
	})

	got := runMain(t, t.TempDir(), "global")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "both have the alias", `"a"`)
}

package cli

import "testing"

// A group is listed without a trailing dot. The dot earns its keep only when a
// task and a group share a name, so the common spelling must not need it.
func TestAGroupIsListedWithoutATrailingDot(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\ntasks:\n  plain:\n    cmd: echo plain\n",
		"nested.yml": "tasks:\n  run:\n    desc: run the thing\n    cmd: echo nested\n",
	})

	got := runMain(t, dir, "db")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "db:run", "run the thing")
	checkNotContains(t, got, "stdout", got.stdout, "plain")

	got = runMain(t, dir, "db.")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "db:run")

	got = runMain(t, dir, "db.run")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "nested")
}

// A task key with a separator makes a group, whether or not a file is named for
// it: the listing already showed `[k3s]` for `k3s:pods`, so the address must
// resolve the same way the listing does.
func TestATaskKeyPrefixIsAGroup(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  k3s:pods:\n    desc: pods\n    cmd: echo pods\n",
	})

	got := runMain(t, dir, "k3s")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "k3s:pods", "pods")
}

// When a task and a group share a name the task runs, because that is what
// `chore <name>` has always meant, and stderr says which group was passed over
// and how to reach it.
func TestATaskAndAGroupOfTheSameNameWarns(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\ntasks:\n  db:\n    cmd: echo the-task\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo nested\n",
	})

	got := runMain(t, dir, "db")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "the-task")
	checkContains(t, got, "stderr", got.stderr, "chore: warning:", "db:", "db.")

	// The dot asks for the group and gets it, with no warning to explain a
	// choice that was not made.
	got = runMain(t, dir, "db.")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "db:run")
	checkNotContains(t, got, "stderr", got.stderr, "warning")
}

// A dot with no group behind it says what the name actually is, rather than
// `no task "plain."`, which reads like a typo in a name that is correct.
func TestARedundantDotNamesTheTask(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  plain:\n    cmd: echo plain\n",
	})

	got := runMain(t, dir, "plain.")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, `no group "plain"`, "is a task", "drop the dot")
}

// The same rules on the machine's own tree: a global group is listed without the
// dot, and a derived subgroup is addressable the same way.
func TestAGlobalGroupIsListedWithoutATrailingDot(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml":  "tasks:\n  next:\n    desc: next up\n    cmd: echo next\n",
		"homelab.yaml": "tasks:\n  k3s:pods:\n    desc: pods\n    cmd: echo pods\n",
	})
	empty := t.TempDir()

	got := runMain(t, empty, "global.agents")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:agents:next", "next up")
	checkNotContains(t, got, "stdout", got.stdout, "global:homelab:")

	got = runMain(t, empty, "global.")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:agents", "global:homelab")

	got = runMain(t, empty, "global.homelab.k3s")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:homelab:k3s:pods", "pods")
}

// A project task with a global name still wins, as an exact task name always
// has, but the global group it hides is named on stderr.
func TestAProjectTaskShadowingAGlobalGroupWarns(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "tasks:\n  next:\n    cmd: echo global\n",
	})
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  global.agents:\n    cmd: echo project\n",
	})

	got := runMain(t, dir, "global.agents")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "project")
	checkContains(t, got, "stderr", got.stderr, "chore: warning:", "global:agents")
}

// Two addresses that translate to one spelling are still reported, not guessed.
func TestAnAmbiguousSpellingStillNamesBoth(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  a:x.y:z:\n    cmd: echo left\n  a:x:y.z:\n    cmd: echo right\n",
	})

	got := runMain(t, dir, "a.x.y.z")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "ambiguous task address", "a:x.y:z", "a:x:y.z")
}

// An unknown global name says what was missing, instead of falling through to a
// project that has nothing to do with it.
func TestAnUnknownGlobalNameSaysSo(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "tasks:\n  next:\n    cmd: echo next\n",
	})

	got := runMain(t, t.TempDir(), "global.nope")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "no global task or group")
}

// A task named with a dot wins over the group its dotted spelling could mean,
// and stderr says which group was passed over.
func TestAnExactTaskNameBeatsAGroupOfTheSameDottedName(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\ntasks:\n  db.backup:\n    cmd: echo literal\n",
		"nested.yml": "tasks:\n  backup:x:\n    cmd: echo nested\n",
	})

	got := runMain(t, dir, "db.backup")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "literal")
	checkContains(t, got, "stderr", got.stderr, "chore: warning:", "db:backup", "db.backup.")

	got = runMain(t, dir, "db.backup.")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "db:backup:x")
	checkNotContains(t, got, "stderr", got.stderr, "warning")
}

// Two groups that translate to one spelling are reported with both explicit
// spellings, not guessed.
func TestTwoGroupsWithOneSpellingAreAmbiguous(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  a:\n    taskfile: a.yml\n  a.b:\n    taskfile: ab.yml\n",
		"a.yml":      "includes:\n  b.c:\n    taskfile: leaf.yml\n",
		"ab.yml":     "includes:\n  c:\n    taskfile: leaf.yml\n",
		"leaf.yml":   "tasks:\n  hi:\n    cmd: echo hi\n",
	})

	got := runMain(t, dir, "a.b.c")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "ambiguous group address", "a:b.c", "a.b:c")
}

// A helper is callable by a task, not listable as a group: `internal: true` is
// what keeps an implementation detail out of the command surface.
func TestAnInternalTaskDoesNotMakeAGroup(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  _helper:x:\n    internal: true\n    cmd: echo helper\n  build:\n    cmd: echo built\n",
	})

	got := runMain(t, dir, "_helper")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, `no task "_helper"`)
}

// A declared namespace with no tasks is still a group: it is a file someone
// includes, not a name that only exists because a task uses it.
func TestAnEmptyIncludeIsAGroupWithNoTasks(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  empty:\n    taskfile: empty.yml\n",
		"empty.yml":  "tasks: {}\n",
	})

	got := runMain(t, dir, "empty")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "no tasks")
}

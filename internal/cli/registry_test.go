package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/antimatter-studios/chore/internal/global"
)

// installRegistry writes the machine's config.yaml for one test and removes it
// afterwards, so no test sees another's registrations.
func installRegistry(t *testing.T, body string) {
	t.Helper()
	path, err := global.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(path) })
}

// A registered group is a reference, not a copy: the file stays in its project,
// and its tasks answer from any directory.
func TestARegisteredGroupRunsFromAnywhere(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "version: '3'\ntasks:\n  status:\n    desc: where it is\n    cmd: echo registered\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  antimatter-vps:\n    file: %s/chores.yml\n", src))

	got := runMain(t, t.TempDir(), "global.antimatter-vps.status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "registered")

	// The group's own listing, without the trailing dot.
	got = runMain(t, t.TempDir(), "global.antimatter-vps")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:antimatter-vps:status", "where it is")
}

// A registered file that has gone is a state, not a failure: the rest of the
// machine's tasks still run, and the failure lands on the invocation that needs
// it.
func TestAMissingRegisteredGroupIsAStateNotAFailure(t *testing.T) {
	installRegistry(t, "global:\n  gone:\n    file: /nonexistent/chores.yml\n")
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  build:\n    cmd: echo built\n",
	})

	got := runMain(t, dir, "build")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "built")
	checkNotContains(t, got, "stderr", got.stderr, "chore:")

	got = runMain(t, dir, "global")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:gone", "missing")

	got = runMain(t, dir, "global.gone.status")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "global group \"gone\" is missing")
}

// A registered file that no longer loads is the same kind of state.
func TestABrokenRegisteredGroupIsAStateNotAFailure(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    route: nope\n    cmd: echo x\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  broken:\n    file: %s/chores.yml\n", src))
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  build:\n    cmd: echo built\n",
	})

	got := runMain(t, dir, "build")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "built")

	got = runMain(t, dir, "global")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:broken", "broken")

	got = runMain(t, dir, "global.broken.t")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, `global group "broken" is broken`, "route: nope")
}

// Two sources claiming one name is refused with both paths, rather than decided
// by read order.
func TestARegisteredNameGlobalDAlreadyClaimsIsRefused(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "tasks:\n  next:\n    cmd: echo next\n",
	})
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  next:\n    cmd: echo other\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  agents:\n    file: %s/chores.yml\n", src))

	got := runMain(t, t.TempDir(), "global")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "agents", "cannot share a name")
}

// A group name is one segment: a dot would read as a nested address, and the
// two would be impossible to tell apart.
func TestAGroupNameWithADotIsRefused(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  next:\n    cmd: echo next\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  dotted.name:\n    file: %s/chores.yml\n", src))

	got := runMain(t, t.TempDir(), "global")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "may not contain a dot")
}

// freshConfig points XDG_CONFIG_HOME at an empty tree, so a test's registrations
// do not leak into another's.
func freshConfig(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// Register is a reference: the file stays in its project and answers from any
// directory. Unregister takes it back.
func TestRegisterThenUnregister(t *testing.T) {
	freshConfig(t)
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  status:\n    cmd: echo registered-now\n",
	})
	dir := t.TempDir()

	got := runMain(t, dir, "--register", src+"/chores.yml", "--as", "demo")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global.demo")

	got = runMain(t, dir, "global.demo.status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "registered-now")

	got = runMain(t, dir, "--unregister", "demo")
	checkCode(t, got, 0)

	got = runMain(t, dir, "global.demo.status")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "no global task or group")
}

func TestRegisterNeedsAName(t *testing.T) {
	freshConfig(t)
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    cmd: echo t\n",
	})

	got := runMain(t, t.TempDir(), "--register", src+"/chores.yml")
	checkCode(t, got, 2)
	checkContains(t, got, "stderr", got.stderr, "--as")
}

func TestRegisterRefusesAMissingFile(t *testing.T) {
	freshConfig(t)

	got := runMain(t, t.TempDir(), "--register", "/nonexistent/x.yml", "--as", "demo")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "no such file")
}

// A name global.d already claims is refused when registering, so the collision
// never reaches load and never gets decided by read order.
func TestRegisterRefusesANameGlobalDClaims(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "tasks:\n  next:\n    cmd: echo next\n",
	})
	freshConfig(t)
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  next:\n    cmd: echo other\n",
	})

	got := runMain(t, t.TempDir(), "--register", src+"/chores.yml", "--as", "agents")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "cannot share a name")
}

func TestRegisterTwiceIsRefused(t *testing.T) {
	freshConfig(t)
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    cmd: echo t\n",
	})
	dir := t.TempDir()

	got := runMain(t, dir, "--register", src+"/chores.yml", "--as", "demo")
	checkCode(t, got, 0)

	got = runMain(t, dir, "--register", src+"/chores.yml", "--as", "demo")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "already registered")
}

func TestUnregisterRefusesAnUnknownName(t *testing.T) {
	freshConfig(t)

	got := runMain(t, t.TempDir(), "--unregister", "nope")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "not registered")
}

// The config is the user's file: registering edits the tree, so comments and
// the sections chore does not read survive.
func TestRegisterKeepsTheRestOfTheConfig(t *testing.T) {
	freshConfig(t)
	path, err := global.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "# keep me\nversion: '1'\nconfig:\n  theme: dark\nglobal: {}\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    cmd: echo t\n",
	})

	got := runMain(t, t.TempDir(), "--register", src+"/chores.yml", "--as", "demo")
	checkCode(t, got, 0)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# keep me", "theme: dark", "global:", "demo:"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("config lost %q:\n%s", want, data)
		}
	}
}

// `--freeze` records a group's content, so a later change to it is a state and
// never a silent substitution.
func TestAFrozenGroupRunsAtItsRecordedContent(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  status:\n    cmd: echo frozen-ok\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))
	dir := t.TempDir()

	got := runMain(t, dir, "--freeze", "demo")
	checkCode(t, got, 0)

	got = runMain(t, dir, "global.demo.status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "frozen-ok")

	got = runMain(t, dir, "global")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:demo")
	checkNotContains(t, got, "stdout", got.stdout, "frozen-mismatch")
}

// A frozen group whose content changed is a state, not a failure: every other
// task on the machine still runs, and the failure lands on the invocation that
// needs it.
func TestAFrozenGroupThatChangedIsAStateNotAFailure(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  status:\n    cmd: echo before\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))
	dir := t.TempDir()
	checkCode(t, runMain(t, dir, "--freeze", "demo"), 0)

	// Somebody edits the registered project.
	if err := os.WriteFile(filepath.Join(src, "chores.yml"),
		[]byte("tasks:\n  status:\n    cmd: echo after\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runMain(t, dir, "global")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "frozen-mismatch")

	got = runMain(t, dir, "global.demo.status")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, `global group "demo" is frozen-mismatch`, "recorded sha256:", "--freeze demo")

	// An unrelated run is unaffected: globals are attached to every run, so a
	// failure here would take every task on the machine away.
	got = runMain(t, dir, "global")
	checkCode(t, got, 0)
}

// Freezing again is how a wanted change is accepted, and it is deliberate.
func TestFreezingAgainAcceptsTheChange(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  status:\n    cmd: echo before\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))
	dir := t.TempDir()
	checkCode(t, runMain(t, dir, "--freeze", "demo"), 0)

	if err := os.WriteFile(filepath.Join(src, "chores.yml"),
		[]byte("tasks:\n  status:\n    cmd: echo after\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkCode(t, runMain(t, dir, "--freeze", "demo"), 0)

	got := runMain(t, dir, "global.demo.status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "after")
}

// The hash covers the LOAD CLOSURE, not just the root file: a frozen root still
// changes behaviour when an included file changes.
func TestAFrozenIncludeIsCovered(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "includes:\n  db:\n    taskfile: nested.yml\n",
		"nested.yml": "tasks:\n  run:\n    cmd: echo before\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))
	dir := t.TempDir()
	checkCode(t, runMain(t, dir, "--freeze", "demo"), 0)

	// The ROOT file is untouched; only what it includes changes.
	if err := os.WriteFile(filepath.Join(src, "nested.yml"),
		[]byte("tasks:\n  run:\n    cmd: echo after\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := runMain(t, dir, "global.demo.db.run")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "frozen-mismatch")
}

func TestFreezeRefusesAnUnknownName(t *testing.T) {
	freshConfig(t)

	got := runMain(t, t.TempDir(), "--freeze", "nope")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "not registered")
}

// Recording a hash for a group that does not load would freeze a state nobody
// can reach, and the next fix would look like a mismatch rather than the fix.
func TestFreezeRefusesABrokenGroup(t *testing.T) {
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    route: nope\n    cmd: echo x\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))

	got := runMain(t, t.TempDir(), "--freeze", "demo")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "cannot be frozen")
}

// `--check` answers "is everything fine?" about this project and the machine's
// own files, without running anything.
func TestCheckSaysWhenEverythingIsFine(t *testing.T) {
	freshConfig(t)
	src := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  status:\n    cmd: echo ok\n",
	})
	installRegistry(t, fmt.Sprintf("global:\n  demo:\n    file: %s/chores.yml\n", src))
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  build:\n    cmd: echo built\n",
	})

	got := runMain(t, dir, "--check")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "project  ok", "global:demo", "ok")
}

func TestCheckFailsOnABrokenProject(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  t:\n    route: nope\n    cmd: [true]\n",
	})

	got := runMain(t, dir, "--check")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "project")
}

// A degraded registered group is worth knowing about when inspection is what was
// ASKED for — unlike a run, where it must not stop anything.
func TestCheckFailsOnADegradedRegisteredGroup(t *testing.T) {
	freshConfig(t)
	installRegistry(t, "global:\n  gone:\n    file: /nonexistent/x.yml\n")

	got := runMain(t, t.TempDir(), "--check")
	checkCode(t, got, 1)
	checkContains(t, got, "stdout", got.stdout, "global:gone", "missing")
}

func TestCheckRunsNothing(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "tasks:\n  write:\n    cmd: echo made > made.txt\n",
	})

	got := runMain(t, dir, "--check")
	checkCode(t, got, 0)
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err == nil {
		t.Error("--check ran a task")
	}
}

// withConsent answers the next prompt, and says whether a terminal is there.
func withConsent(t *testing.T, tty bool, input string) {
	t.Helper()
	oldTTY, oldIn := ttyOverride, stdinReader
	override := tty
	ttyOverride = &override
	stdinReader = strings.NewReader(input)
	t.Cleanup(func() { ttyOverride, stdinReader = oldTTY, oldIn })
}

// A project that asks to be registered is offered once, and the answer is
// remembered — registered answers from anywhere, a refusal is not asked again.
func TestARegisteringProjectIsOfferedOnce(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "register: true\ntasks:\n  status:\n    cmd: echo ran\n",
	})
	name := filepath.Base(dir)
	withConsent(t, true, "y\n")

	got := runMain(t, dir, "status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
	checkContains(t, got, "stderr", got.stderr, "register this project as global.")

	// Remembered: a second run asks nothing, and still runs.
	withConsent(t, true, "")
	got = runMain(t, dir, "status")
	checkCode(t, got, 0)
	checkNotContains(t, got, "stderr", got.stderr, "register this project")

	// And the group now answers from any directory.
	got = runMain(t, t.TempDir(), "global."+name+".status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
}

func TestADeclinedProjectIsNotOfferedAgain(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "register: true\ntasks:\n  status:\n    cmd: echo ran\n",
	})
	name := filepath.Base(dir)
	withConsent(t, true, "n\n")

	// The task still runs: declining the offer is not declining the command.
	got := runMain(t, dir, "status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
	checkContains(t, got, "stdout", got.stdout, "--register", "re-opens it")

	got = runMain(t, dir, "global")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:"+name, "declined")

	withConsent(t, true, "")
	got = runMain(t, dir, "status")
	checkCode(t, got, 0)
	checkNotContains(t, got, "stderr", got.stderr, "register this project")

	// `--register` is the same answer as pressing y, without waiting for the
	// project to move.
	got = runMain(t, dir, "--register", filepath.Join(dir, "chores.yml"), "--as", name)
	checkCode(t, got, 0)
	got = runMain(t, t.TempDir(), "global."+name+".status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
}

// No terminal, no question: a prompt into a pipe is a hang nobody can answer.
func TestNoTerminalMeansNoOffer(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "register: true\ntasks:\n  status:\n    cmd: echo ran\n",
	})
	withConsent(t, false, "y\n")

	got := runMain(t, dir, "status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
	checkNotContains(t, got, "stderr", got.stderr, "register this project")

	got = runMain(t, dir, "global")
	checkNotContains(t, got, "stdout", got.stdout, filepath.Base(dir))
}

// `--yes` confirms what a task ASKS; it must not install a repository
// machine-wide, so it does not answer this.
func TestYesDoesNotAnswerTheOffer(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "register: true\ntasks:\n  status:\n    cmd: echo ran\n",
	})
	withConsent(t, true, "y\n")

	got := runMain(t, dir, "--yes", "status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
	checkNotContains(t, got, "stderr", got.stderr, "register this project")

	got = runMain(t, dir, "global")
	checkNotContains(t, got, "stdout", got.stdout, filepath.Base(dir))
}

// The offer is made only when the project's own root is where you are: its
// tasks answering from ANY directory is broader than the command just run.
func TestTheOfferIsOnlyMadeFromTheProjectRoot(t *testing.T) {
	freshConfig(t)
	dir := writeTree(t, map[string]string{
		"chores.yml": "register: true\ntasks:\n  status:\n    cmd: echo ran\n",
	})
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	withConsent(t, true, "y\n")

	got := runMain(t, sub, "status")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "ran")
	checkNotContains(t, got, "stderr", got.stderr, "register this project")
}

// A global file can be nested under another group's address, so groups stack
// where they are wanted rather than only where a filename puts them.
func TestAGlobalFileCanBeNestedUnderAnother(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "parent: work\ntasks:\n  next:\n    cmd: echo nested-now\n",
	})
	empty := t.TempDir()

	got := runMain(t, empty, "global.work.agents.next")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "nested-now")

	got = runMain(t, empty, "global.work.agents")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:work:agents:next")

	// The group that only CONTAINS it has no file of its own, so it lists the
	// groups nested in it rather than refusing.
	got = runMain(t, empty, "global.work")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "global:work:agents:next")

	// And the name it would have had is gone.
	got = runMain(t, empty, "global.agents.next")
	checkCode(t, got, 1)
}

// Everything a parented file includes moves with it, or its own includes would
// stay where the file used to be.
func TestAGlobalFilesIncludesMoveWithIt(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "parent: work\nincludes:\n  db:\n    taskfile: nested.yml\n",
		"nested.yml":  "tasks:\n  run:\n    cmd: echo moved\n",
	})

	got := runMain(t, t.TempDir(), "global.work.agents.db.run")
	checkCode(t, got, 0)
	checkContains(t, got, "stdout", got.stdout, "moved")
}

func TestAParentWithADotIsRefused(t *testing.T) {
	installGlobal(t, map[string]string{
		"agents.yaml": "parent: a.b\ntasks:\n  next:\n    cmd: echo nope\n",
	})

	got := runMain(t, t.TempDir(), "global")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "may not contain a dot")
}

// A project's groups are nested by the include that names them, so a `parent:`
// in the file is refused rather than nesting its whole subtree twice.
func TestAProjectFileCannotDeclareAParent(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"chores.yml": "parent: work\ntasks:\n  plain:\n    cmd: echo plain\n",
	})

	got := runMain(t, dir, "plain")
	checkCode(t, got, 1)
	checkContains(t, got, "stderr", got.stderr, "on the include")
}

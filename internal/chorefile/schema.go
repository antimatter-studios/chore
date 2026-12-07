// Package taskfile is the schema: the Go shape of a Taskfile.yml, and nothing
// else. It has no dependencies on the rest of the program, so every other
// package can import it.
//
// The schema covers the features rest-mail's Taskfiles actually use, plus the
// ones that cost almost nothing to support. Everything else Task grew —
// remote includes, watch mode, v2 compatibility, matrix/for expansion,
// output styles — is deliberately absent. (Interactive tasks were, until a
// credential-rotation task needed a terminal; they are opt-in per task.)
package chorefile

import (
	"strconv"
	"strings"
	"time"
)

// Project is a loaded Taskfile and everything it includes, with tasks
// flattened into one namespaced map (`postgres:up`, `instance:down`).
type Project struct {
	Root  *File
	Tasks map[string]*Task
	// RootDir is the directory of the root Taskfile — the value of {{.ROOT_DIR}},
	// and the working directory a task runs in unless it sets `dir:`.
	RootDir string
	// Files is every loaded file by the namespace its tasks live under: "" for
	// the root, "postgres" for an include, "global:ssh" for global.d/ssh.yaml.
	// It is how a route named in one file is found in another.
	Files map[string]*File
}

// File is one Taskfile on disk.
type File struct {
	// Name is accepted only in a file under global.d, and only when it matches
	// the filename: the namespace IS the filename, so `global:ssh:unlock` is the
	// task `unlock` in global.d/ssh.yaml. Kept so files written when `name:` was
	// required still load. A project file refuses it.
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
	// ChoreMinVersion is the oldest chore that may run this file. Optional: with
	// no value there is no restriction, which is what every existing file wants.
	//
	// It exists because a file's safety can depend on the RUNNER, not only on
	// what the file says. A Taskfile driving money declared its dangerous flags
	// as strings compared to "true" for exactly one reason — chore < 0.4.0 bound
	// an unknown --flag positionally and let a bool take any value, so a typo set
	// another flag. Once that is fixed the file can say what it is written
	// against, instead of carrying the workaround forever.
	//
	// A chore too old to know this field refuses the file anyway: unknown
	// top-level keys are an error, so the floor fails closed even against
	// versions that predate it. This only replaces a confusing message with an
	// actionable one.
	ChoreMinVersion string `yaml:"chore_min_version"`
	Silent          bool   `yaml:"silent"`
	// Verbose makes every task in this file print its commands. Per-task
	// `verbose:`/`silent:` outranks it either way. See Task.Verbose.
	Verbose   bool                `yaml:"verbose"`
	Dotenv    []string            `yaml:"dotenv"`
	Includes  map[string]*Include `yaml:"includes"`
	Vars      map[string]Var      `yaml:"vars"`
	Env       map[string]Var      `yaml:"env"`
	Tasks     map[string]*Task    `yaml:"tasks"`
	Lifecycle *Lifecycle          `yaml:"lifecycle"`
	// Routes are the ssh paths this file's tasks can travel. See routes.go.
	Routes map[string]Route `yaml:"routes"`
	// Alias is a second name for this file's group, so `g.a` reaches it: the
	// group's own name comes from the file or the include, and the alias is a
	// shorter spelling of the same address. Only a global file declares one —
	// a project's group is named by its include, which is one declaration site.
	Alias string `yaml:"alias"`
	// Register asks to be offered as a global group when a task in this project
	// is run from its own root: its tasks would then answer from any
	// directory. A REQUEST, not a grant — only the person running it can say
	// yes, and `--register` is the same answer without the question.
	Register bool `yaml:"register"`
	// ParentGroup nests this file's group under another group's address
	// instead of `global`, so a group can be stacked where it is wanted rather
	// than only where its filename puts it: `parent: work` makes
	// `global:work:agents`.
	ParentGroup string `yaml:"parent"`

	// Set by the loader, not the YAML.
	Path string `yaml:"-"` // absolute path to this file
	Dir  string `yaml:"-"` // directory holding this file, or the include's dir:
	// WorkDir is the include's `dir:`, absolute, and "" when the include did not
	// declare one. Recorded separately because it is the ONE thing that moves a
	// task's working directory away from the project root, and inferring it from
	// `Dir != filepath.Dir(Path)` is ambiguous: an include whose dir: happens to
	// be the directory the file already lives in is indistinguishable from an
	// include with no dir: at all.
	WorkDir string `yaml:"-"`
	// Namespace is the include prefix this file's tasks are flattened under —
	// "monitoring", "a:b", or "" for the root file. Recorded because a task's own
	// NAME cannot reveal it: tasks/monitoring.yml defines a task literally called
	// "prometheus:up", so `monitoring:prometheus:up` has the namespace
	// "monitoring", not "monitoring:prometheus", and trimming at the last colon
	// gets it wrong.
	Namespace string `yaml:"-"`
	// Parent is the file that included this one, nil for the root. Kept so the
	// mapped vars below can be resolved where they were WRITTEN.
	Parent *File `yaml:"-"`
	// IncludeVars is the `vars:` block of the include that pulled this file in.
	//
	// Held separately from Vars, because the two are resolved in different scopes.
	// `vars: {IP: '{{.POSTGRES_IP}}'}` is written in the PARENT and means the
	// parent's POSTGRES_IP; resolving it here, where an include deliberately sees
	// nothing but what was mapped to it, yields "" — which is how a reference mail
	// server came up as "mailref-mail1-postgres @" with no address at all.
	IncludeVars map[string]Var `yaml:"-"`
	// Global marks a file loaded from global.d, or included by one. Such a task
	// runs in the directory chore was started in — it belongs to the machine, not
	// to wherever its file happens to live.
	Global bool `yaml:"-"`
	// Inherit is the include's `inherit:`. False by default: an included file sees
	// the outside world and what was MAPPED to it, and nothing else. Set true and
	// the including file's variables come with it, as a layer BELOW the file's own —
	// so a global config can be declared once at the root without every include
	// listing every name, and a file still wins on any name it defines itself.
	Inherit bool `yaml:"-"`
}

// chore:manual hooks
// title: Hooks
// summary: before/on_success/on_failure/after, on a task or the whole run
// aliases: lifecycle-hooks lifecycle
// order: 10
//
// # Hooks
//
// Nine hooks in three families. The distinction that decides which one you want
// is not what they do but WHEN they are scoped.
//
// | hook | written as | scope |
// |---|---|---|
// | `before` | a task field | once per task run |
// | `on_success` | a task field | once per task run |
// | `on_failure` | a task field | once per task run |
// | `after` | a task field | once per task run |
// | `lifecycle.before_all` | a top-level block | once per run |
// | `lifecycle.on_success_all` | a top-level block | once per run |
// | `lifecycle.on_failure_all` | a top-level block | once per run |
// | `lifecycle.after_all` | a top-level block | once per run |
// | `defer:` | a step inside `cmds:` | once per task run |
//
// Every `lifecycle:` name is its per-task name plus `_all`, and `_all` is the
// whole mnemonic: it marks the hook that fires once for the `chore` invocation
// rather than once for each task in it.
//
// There is a tenth handler, `on_timeout:`, and it is deliberately not in that
// table: it belongs to `timeout:` rather than to this family. A hook is advice
// and can be switched off; a timeout is a safety net and cannot. See
// `chore help timeouts`.
//
// ## Order, for one task run
//
// ```
// before
//   -> deps (concurrent)
//   -> cmds
//   -> deferred steps, reverse order, only those reached
//   -> on_success | on_failure
//   -> after
// ```
//
// The body unwinds BEFORE the outcome branch, so `after` is a finishing step
// that runs once the thing it is finishing is already down.
//
// `before` precedes `deps:`, not the other way round: a gate is cheaper the
// earlier it fails, and hooks fire for a task that was skipped as up to date
// while `deps:` do not — so any other order would make the gate's position
// depend on the up-to-date result.
//
// ## The four task fields
//
// ```yaml
// build:
//   before:     [ ./check-toolchain.sh ]
//   cmds:       [ make ]
//   on_success: [ ./publish.sh ]
//   on_failure: [ ./collect-logs.sh ]
//   after:      [ 'echo "ended {{.EXIT_CODE}}"' ]
// ```
//
// - **`before` gates.** If it fails, `cmds:` do not run and the task fails with
//   the gate's own status. `on_failure` fires for that failure.
// - **`after` runs as well as the outcome hook, never instead of it.** On failure
//   the order is `on_failure`, then `after`.
// - **`after` reads `{{.EXIT_CODE}}`** — `"0"`, or the task's own status. It is
//   `$EXIT_CODE` in the script too, from the same value, and exists only in
//   `after` and `after_all`.
// - **The last three cannot change the exit status.** They are best-effort: a
//   failure is reported on stderr and the task's own status stands. `on_failure`
//   is where someone will reach to swallow a failure, and it cannot.
// - **They run in the TASK's scope** — its variables, parameters and `dir:` — so
//   `after: echo done {{.TARGET}}` reads the argument the task was called with.
// - **They fire wherever the task runs**, as a dependency or a `- task:` step
//   included. A hook that must fire once per invocation belongs in `lifecycle:`.
// - **They run even when the task is up to date**, because a hook is not the
//   task's prerequisite. That is the whole reason `before` is not a slower
//   spelling of `deps:`.
// - **A `- defer:` inside a hook is refused.** A hook runs to completion at one
//   point in the task's life, so there is nothing for it to defer to.
//
// ## `lifecycle:` — once around the whole run
//
// ```yaml
// lifecycle:
//   before_all:     [ {task: hooks:ensure} ]
//   on_success_all: [ ./notify-green.sh ]
//   on_failure_all: [ ./notify-failure.sh ]
//   after_all:      [ 'echo done with {{.TASK}}, status {{.EXIT_CODE}}' ]
// ```
//
// The canonical use is a self-installing guard: `before_all` activates a repo's
// git hooks the first time anyone runs any task, with no per-task boilerplate,
// and it fires even when the task it wraps is up to date — which a `deps:` entry
// could not, being skipped along with the task.
//
// - `before_all` is a gate. If it fails the task never starts and `after_all`
//   never runs, but `on_failure_all` still fires.
// - `{{.TASK}}` is the invoked task's name.
// - Only the ROOT file's block runs. A `lifecycle:` in an included file is
//   ignored, silently.
// - Skipped for `--list`, `--help` and `--version`, and for a whole run with
//   `--no-lifecycle`.
// - A MISTYPED task name still runs them: the name is resolved inside the run.
//
// ## `child_hooks:` — one task speaking for its whole subtree
//
// ```yaml
// build:all:
//   child_hooks: false                # everything BELOW me runs no hooks
//   deps:  [ prep ]
//   cmds:  [ {task: driver}, {task: driver} ]
//   after: ./sweep.sh                 # mine still runs — once, not twice
// ```
//
// - **It does not touch the declaring task's own hooks.** A task that did not
//   want those would delete them. What it silences is the tree below, which
//   cannot be deleted: the same library task is right to run its hooks when it is
//   the top of a run and wrong when nested inside a bigger one, and only the
//   caller knows which.
// - **It reaches every depth**, through `deps:` and `- task:` alike. A dep is a
//   task invocation, so there is no second rule for it.
// - **A child cannot opt back in.** `child_hooks: true` inside a suppressed
//   subtree does nothing.
// - **It never suppresses `defer:`.** That is what makes deep suppression safe:
//   all it can silence is advice, never a teardown paired with something already
//   brought up.
// - **It says nothing about the `lifecycle:` block**, which is per invocation and
//   not part of anybody's subtree.

// Lifecycle declares hooks that run AROUND a whole `chore` invocation, once —
// not per task. This is chore's own extension (Task has no equivalent): it lets a
// project run setup and teardown for the run without wiring a dependency into
// every task by hand, and — unlike a `deps:` entry — it runs even when the task
// it wraps is up to date, because it is not that task's prerequisite.
//
// The canonical use is a self-installing guard: `before_all: [{task: hooks:ensure}]`
// activates a repo's git hooks the first time anyone runs any task, with no
// per-task boilerplate.
//
// Ordering, for the one task named on the command line:
//
//		before_all → <task> → on_success_all | on_failure_all → after_all
//
//	  - before_all runs first, once. If it FAILS, the task does not run and neither
//	    does after_all — a setup gate that did not pass must not let work proceed.
//	  - on_success_all and on_failure_all are exclusive: exactly one fires, or
//	    neither if before_all gated the run.
//	  - after_all runs on the way out once the task has been entered, whether the
//	    task succeeded or not, so it can tear down what before_all set up. It runs
//	    IN ADDITION to the outcome hook, not instead of it.
//	  - on_failure_all runs when before_all or the task returns non-zero.
//
// Hooks are skipped for `--list`, `--help` and `version` (which never run a task)
// and can be turned off for a run with `--no-lifecycle`. Each hook is a list of
// steps in the same shape as a task's `cmds:` — a shell line or `- task: name` —
// and `{{.TASK}}` in a hook renders the name of the invoked task.
type Lifecycle struct {
	BeforeAll Cmds `yaml:"before_all"`
	OnSuccess Cmds `yaml:"on_success_all"`
	// OnFailure was `on_error` up to 0.7.0. Renamed with no alias: every global
	// hook is now its per-task name plus `_all`, and `on_error` was the one that
	// broke the pattern. An alias is the right call when a rename would strand
	// existing files; nothing on disk used this one, so the only thing an alias
	// would buy is two spellings of one hook, for ever.
	//
	// A file written against the new names and run by an older chore gets
	// `unknown field "on_failure_all"`, which is confusing rather than wrong;
	// `chore_min_version: 0.8.0` is how that file says what it needs instead.
	OnFailure Cmds `yaml:"on_failure_all"`
	AfterAll  Cmds `yaml:"after_all"`
}

// Include pulls another Taskfile into a namespace.
//
// Unlike Task, an included file sees ONLY the vars mapped to it here. Task
// flattens included vars into the parent's namespace, which is why two included
// files can silently overwrite each other's variables — the reason rest-mail
// cannot include reference-mailserver at all.
type Include struct {
	// Inherit brings the including file's variables into this one, as a layer below
	// its own. Off by default, because a file that silently sees everything above it
	// is the variable-bleed this format is known for.
	Inherit  bool           `yaml:"inherit"`
	Taskfile string         `yaml:"taskfile"`
	Dir      string         `yaml:"dir"`
	Optional bool           `yaml:"optional"`
	Flatten  bool           `yaml:"flatten"`
	Vars     map[string]Var `yaml:"vars"`
	// Alias is a second name for this include's group, so `d.run` reaches
	// `db:backup:run` and two aliases can be stacked: `g.a` is `global.agents`.
	//
	// It is declared on the INCLUDE, not in the included file, because the
	// include is where the group is named — one file included twice is two
	// groups, and a name in the file would name both.
	Alias string `yaml:"alias"`
	// Parent nests this include's group under another group's address, instead
	// of the file that includes it: `parent: work` on include `db` makes
	// `work:db:run`. A project may not name `global` here — that would let a
	// cloned repo put a task in the machine's own tree, which is what
	// registration is for.
	Parent string `yaml:"parent"`
}

// Var is a variable value: a literal, a shell command to capture, a
// collection of literals for `for:` to iterate, or a config file to read.
//
// YAML accepts six forms:
//
//	FOO:      bar
//	FOO:      {sh: git rev-parse HEAD}
//	HOSTS:    [web1, web2]
//	PORTS:    {map: {web: 80, db: 5432}}
//	PROFILES: {json_file: '{{.TASKFILE_DIR}}/../profiles.json'}
//	HOMELAB:  {yaml_file: '?{{.TASKFILE_DIR}}/../homelab.yaml'}
//
// A map needs the `map:` key because a bare mapping is already the `{sh: …}`
// form. go-task requires the same key, so one file means the same thing to
// both.
type Var struct {
	Value string
	Sh    string
	// Kind is VarList or VarMap for the collection forms. It is what tells
	// `NAME: []`, an empty list, from `NAME: ""`, an empty string.
	Kind VarKind
	// List holds a list's elements and Map a map's entries, in the order they
	// are written. Each list item and map value is a template, rendered like
	// Value; map keys are taken as written.
	List []string
	Map  []MapEntry
	// File is the path template of a `json_file:` or `yaml_file:` variable, and
	// FileFormat which of the two ("json" or "yaml"). A leading "?" on the
	// rendered path makes a missing file an empty map instead of an error.
	File       string
	FileFormat string
}

// VarKind says which form a Var was written in.
type VarKind int

// Variable forms. The zero value is the scalar one, a literal or `sh:`.
const (
	VarScalar VarKind = iota
	VarList
	VarMap
)

// MapEntry is one key and value of a `{map: …}` variable.
type MapEntry struct {
	Key   string
	Value string
}

// JoinList is a list's string form: its elements separated by spaces. That is
// what `{{.HOSTS}}` renders and what `$HOSTS` holds, chosen so the existing
// shell idiom `for h in {{.HOSTS}}` keeps working when a string becomes a list —
// go-task prints Go's `[web1 web2]`, which no shell can use. A string passed on
// is split on whitespace again by `for:`, so the round trip is exact for
// elements without spaces.
func JoinList(items []string) string { return strings.Join(items, " ") }

// JoinMap is a map's string form: `key=value` pairs, space separated, in order.
func JoinMap(keys, values []string) string {
	pairs := make([]string, len(keys))
	for i, k := range keys {
		pairs[i] = k + "=" + values[i]
	}
	return strings.Join(pairs, " ")
}

// Literal returns the value a var holds without rendering or running anything:
// the text of a scalar, or the string form of a collection. Empty for `sh:`,
// whose value is not known until something runs it, and for a file variable,
// whose value is not known until the file is read.
func (v Var) Literal() string {
	if v.File != "" {
		return ""
	}
	switch v.Kind {
	case VarList:
		return JoinList(v.List)
	case VarMap:
		keys := make([]string, len(v.Map))
		values := make([]string, len(v.Map))
		for i, e := range v.Map {
			keys[i], values[i] = e.Key, e.Value
		}
		return JoinMap(keys, values)
	}
	return v.Value
}

// Task is one runnable unit.
type Task struct {
	Desc    string   `yaml:"desc"`
	Summary string   `yaml:"summary"`
	Aliases []string `yaml:"aliases"`
	Dir     string   `yaml:"dir"`
	// Silent suppresses chore's own progress notices for this task — which since
	// 0.11.0 means the "is up to date" line, and nothing else. It used to switch
	// off the echo of every command, back when commands were echoed by default;
	// they are not, so there is nothing left for it to quieten there.
	//
	// Kept because it is go-task's field and files in the wild set it. `--verbose`
	// outranks it, as that flag's help has always said.
	//
	// It has never suppressed the task's OWN output. A command's stdout and
	// stderr are the task's business and pass through untouched; this only ever
	// governed the lines chore prints about the task.
	Silent bool `yaml:"silent"`
	// Verbose makes this task print each command before it runs, with nobody
	// having to pass `--verbose`. The inverse of what `silent:` used to buy, now
	// that the default is quiet.
	//
	// It is for the task whose commands are part of what the operator is meant to
	// see — a deploy, a destructive migration, anything where "what exactly did
	// it run" is the question afterwards. Off everywhere else, because the person
	// at the terminal is usually the one who knows whether they want the scripts,
	// and `--verbose` is theirs.
	//
	// A task setting both this and `silent:` is refused when the file loads: one
	// of them would have to lose, and picking a winner silently is how a file
	// ends up meaning something nobody wrote. Across LEVELS there is no conflict
	// — a task's own setting outranks its file's, which is what lets one loud task
	// live in a quiet file.
	Verbose  bool `yaml:"verbose"`
	Internal bool `yaml:"internal"`
	// Interactive gives the task chore's own terminal: a real stdin, and the
	// foreground process group a full-screen program needs. Opt-in per task,
	// because it costs the cancellation guarantee every other task has — see
	// shell.Shell.Interactive.
	Interactive bool `yaml:"interactive"`
	// Concurrency is the name of a resource this task contends for — `cpu`,
	// `browser`, `port:5173`. Tasks naming the same group run one at a time, across
	// every chore on the machine, so that `chore check` twice at once is two runs in
	// sequence rather than two runs starving each other.
	//
	// The name is the RESOURCE, not the task: `shots` and `playtest` share `browser`
	// because they both want one, while a dev server contends for neither and never
	// waits. A task inside a group it already holds runs straight away, so a
	// coordinator built out of sub-tasks does not deadlock on itself.
	//
	// See `chore manual concurrency`.
	Concurrency string `yaml:"concurrency"`
	// Run is "always" (default) or "once": a task marked once executes one time
	// per invocation of chore, keyed on its rendered variables.
	Run         string   `yaml:"run"`
	IgnoreError bool     `yaml:"ignore_error"`
	Platforms   []string `yaml:"platforms"`
	Requires    []string `yaml:"requires"`

	Vars map[string]Var `yaml:"vars"`
	Env  map[string]Var `yaml:"env"`
	// Dotenv REPLACES the files its taskfile declares, and `dotenv: []` declines
	// them outright. A task that drives another project has no business loading
	// this one's environment: the root file requires a config's config.env, which
	// is right for every task that operates on a config and wrong for one whose
	// whole job is to hand off to a peer repository that owns its own.
	//
	// nil means "not declared" — inherit, which is what almost every task wants.
	Dotenv []string `yaml:"dotenv"`

	// Args declares the task's parameters, in positional order:
	//
	//	up:
	//	  args:
	//	    - config                 # shorthand for {name: config}
	//	    - name: follow
	//	      type: bool
	//	      desc: keep streaming
	//
	// invoked as `chore up mail4.test --follow`. This is the whole point of the
	// program: Task has no equivalent, so a config could only be selected by an
	// environment variable set before the command, and `task up CONFIG=x`
	// silently acted on something else.
	//
	// A Taskfile that does not use `args:` remains valid input to Task, so both
	// programs can be run against the same file and diffed.
	Args Args `yaml:"args"`

	// Passthrough makes the task a wrapper, in the way `sudo` and `env` are: chore
	// stops reading the command line at the task name. The first words fill any
	// declared `args:` positionally, and every word after them reaches
	// {{.CLI_ARGS}} as typed — no NAME=value variables, no --param binding, and
	// no `--help` answered for it — so
	//
	//	chore pulumi up --yes -c key=value
	//
	// hands `up --yes -c key=value` over whole, where any other task needs
	// `chore pulumi -- up --yes -c key=value` and would otherwise keep
	// `key=value` as a chore variable and answer `--help` itself.
	//
	// Opt-in per task, because for every other task those refusals are the
	// point: a task that does not read CLI_ARGS would drop the words silently.
	// It governs only how the command line is read; a `- task:` call is
	// unaffected. See `chore help invocation`.
	Passthrough bool `yaml:"passthrough"`

	Deps Deps `yaml:"deps"`
	Cmds Cmds `yaml:"cmds"`

	// Single is the task-level `cmd:`, a one-step spelling of `cmds:` that go-task
	// also accepts. Decode folds it into Cmds and clears it, so nothing after the
	// decoder ever reads it: one task has one list of steps.
	Single *Cmd `yaml:"cmd"`

	// Route, PTY, Forward, WithRoute and Exports are the ssh fields. Any task in
	// any file may use them — see routes.go and `chore help routes`.
	//
	// Route runs the task's steps at the far end of a route instead of here.
	Route string `yaml:"route"`
	// PTY allocates a remote terminal for a routed task, for an interactive
	// shell. Ordinary commands leave it off so their streams stay streams.
	PTY bool `yaml:"pty"`
	// Forward makes the task's body a tunnel rather than steps.
	Forward *Forward `yaml:"forward"`
	// WithRoute resolves a route and hands its details to the task's LOCAL steps
	// as CHORE_ROUTE_* environment, for a tool that does its own ssh.
	WithRoute string `yaml:"with_route"`
	// Exports absorbs `KEY=value` lines from the task's stdout into the
	// environment of everything that runs after it in this chore process.
	Exports bool `yaml:"exports"`

	// Preconditions refuse the task before hooks, dependencies and its body.
	// They remain active under --force and when lifecycle hooks are suppressed.
	Preconditions Preconditions `yaml:"preconditions"`

	// Confirm asks a person before the task's own commands — the last thing
	// before the work, where preconditions are the first. nil is the common
	// case: no question. See confirm.go for why it is not a precondition.
	Confirm *Confirm `yaml:"confirm"`

	// The per-task half of the lifecycle. Same four names the file-level block
	// uses, minus the `_all` that marks a hook as per-invocation, and they fire
	// every time the task runs — including when another task calls it. A hook
	// that must fire once per run belongs in `lifecycle:`, which is what that
	// block is for.
	//
	// Order, with the body in the middle:
	//
	//	before → deps → cmds → deferred steps → on_success|on_failure → after
	//
	// `before` precedes `deps:` rather than following them, which the first design
	// had the other way round. Two reasons, and the second is decisive: a gate is
	// cheaper the earlier it fails, and there is no dependency work to undo when
	// the toolchain check it guards has already said no. And a hook must fire even
	// when the task is up to date, while deps do NOT — so "deps then before" could
	// only hold for a task that was not skipped, making the gate's position depend
	// on the up-to-date result. A fixed position is worth more than the tidier
	// diagram.
	//
	// Before gates, exactly as before_all does: if it fails, cmds do not run,
	// and the task fails with the gate's status. The other three are
	// best-effort and cannot change it — on_failure especially, which is where
	// someone will reach to swallow a failure.
	//
	// Deferred steps unwind BEFORE the outcome branch, because `after` is the
	// finishing step and finishing something while it is still up is the wrong
	// way round: a task that brought a topology up has taken it down again by
	// the time `after` sweeps.
	Before    Cmds `yaml:"before"`
	OnSuccess Cmds `yaml:"on_success"`
	OnFailure Cmds `yaml:"on_failure"`
	// After runs whatever the outcome, IN ADDITION to on_success/on_failure
	// rather than instead of them, and reads {{.EXIT_CODE}} to tell which
	// happened. Without that variable the only way to write "always" would be
	// the same line in both outcome hooks — the duplication After exists to
	// remove.
	After Cmds `yaml:"after"`

	// ChildHooks, set false, suppresses the hooks of every task BELOW this one —
	// its deps, its `- task:` steps, and everything they reach in turn — while
	// leaving this task's own hooks alone.
	//
	// It is the coordinator's declaration that it is handling something for the
	// whole tree: `build:all` sweeps once in its own `after:` instead of letting
	// three `driver` runs sweep three times. Suppressing its OWN hooks is not
	// what it is for — a task that did not want those would delete them; the
	// hooks below cannot be deleted, because the same library task is right to
	// run them when it is the top of a run and wrong when it is nested inside
	// one, and only the caller knows which.
	//
	// Deep, and a child cannot opt back in: the guarantee is written at the
	// coordinator and has to be readable there. `defer:` is never suppressed at
	// any depth — that is what makes deep suppression safe, since all this can
	// silence is advice, never a teardown that pairs with something already
	// brought up.
	//
	// A pointer so "not declared" is distinguishable from an explicit `true`.
	ChildHooks *bool `yaml:"child_hooks"`

	// Timeout is the wall-clock budget for one run of this task, and OnTimeout is
	// what runs when it is spent:
	//
	//	timeout: 20m
	//	on_timeout: [ ./vm.sh destroy ]
	//
	// This is the net `defer:` cannot be. A deferred step runs when the task
	// reaches the step that registered it, so it covers a task that ENDS —
	// normally or with an error. It does not cover a task that HANGS, and a hang
	// is the common case: a build stalled on a lock, an ssh that never returns, a
	// test deadlocked. A hung task reaches nothing, so nothing it registered runs.
	//
	// Measured: a task booted a Vagrant VM, the task's process was killed, and
	// nothing tore the VM down. It held a global lock for thirteen hours. Three
	// safety nets existed and all three were PASSIVE — a `defer:` waiting for the
	// task to reach its step, a reaper waiting for a later invocation, a staleness
	// check waiting for another repository to try the lock. Each waited for
	// somebody else to act, and nobody did.
	//
	// Two details come from that failure and are the whole reason this is not just
	// context.WithTimeout:
	//
	//   - The handler is given the task's process GROUP, not its pid. `vagrant up`
	//     forks qemu and virtiofsd; killing the pid orphans both, which is exactly
	//     how a qemu process ended up holding the lock with no parent to clean up
	//     after it.
	//   - The clock is wall-clock from the start of the task, not time since the
	//     last output. A hung process very often still logs — progress ticks,
	//     keepalives, retries — so an idle-output timer is quiet on the one case
	//     worth catching.
	//
	// Neither is a hook: --no-lifecycle and `child_hooks: false` do not touch
	// them, for the same reason they never touch `defer:`. And none of it makes an
	// out-of-process backstop redundant — a timer dies with the process that owns
	// it, so a SIGKILL defeats this entirely. See `chore help timeouts`.
	Timeout   Duration `yaml:"timeout"`
	OnTimeout Cmds     `yaml:"on_timeout"`

	// Cache is how long this task's answer stays true:
	//
	//	cache: 5m
	//
	// A run that succeeds is recorded — everything it wrote to stdout, its deps,
	// hooks and `- task:` steps included — and for that long the task is not run
	// again: chore prints the recording and exits 0. A failure is never kept, so
	// it is never replayed. The key is the chorefile, the task, its arguments,
	// its declared variables and the text of its commands, never the process
	// environment, which differs from shell to shell. `--force` runs the task and
	// refreshes the recording. It is for tasks that read: a task whose point is
	// a side effect must not declare it. See `chore help cache`.
	Cache Duration `yaml:"cache"`

	// Up-to-date checks. Status is a list of shell commands: all exiting zero
	// means "already done, skip". Sources/Generates compare content checksums.
	Status    []string `yaml:"status"`
	Sources   []string `yaml:"sources"`
	Generates []string `yaml:"generates"`

	// Set by the loader.
	Name string `yaml:"-"` // namespaced name, e.g. "postgres:up"
	File *File  `yaml:"-"` // the file this task came from
}

// Duration is a wall-clock span, written the way Go writes one: `20m`, `90s`,
// `1h30m`. A unit is required, because `timeout: 30` means nothing on its own and
// guessing at seconds or minutes would be a safety net with a factor of sixty in
// it.
//
// Parsed when the file LOADS rather than when the task runs, and deliberately
// not templated: a typo in a deadline has to fail on the way in, not twenty
// minutes into the task it was supposed to guard.
type Duration time.Duration

// Cmds and Deps are named slice types purely so they can reject a null element.
// yaml.v3 zero-fills a null into a struct slice entry BEFORE any element
// unmarshaler runs, so a stray "- " in a cmds: list silently disappears — a step
// that vanishes without a word is the failure mode this program is built to
// eliminate, so the list itself has to catch it.
type Cmds []Cmd

// Deps is the dependency list; see Cmds for why it is a named type.
type Deps []Dep

// Dep is a prerequisite. Dependencies of one task run concurrently.
type Dep struct {
	Task   string         `yaml:"task"`
	Vars   map[string]Var `yaml:"vars"`
	Silent bool           `yaml:"silent"`
}

// Cmd is one step of a task: a shell command, an argv, or a call to another task.
type Cmd struct {
	Cmd string `yaml:"cmd"`
	// Argv is the list form, `- [kubectl, get, pods, -A]`: each word is rendered
	// as a template, then quoted by chore, so an argument containing a space or a
	// quote arrives whole. Cmd and Argv are never both set.
	Argv        []string       `yaml:"-"`
	Task        string         `yaml:"task"`
	Vars        map[string]Var `yaml:"vars"`
	Silent      bool           `yaml:"silent"`
	IgnoreError bool           `yaml:"ignore_error"`
	// Defer marks a step written as `- defer: …`, which runs when the task
	// finishes — in reverse order, and whether or not the task succeeded. It is
	// how a task that brings a topology up guarantees it comes back down.
	Defer bool `yaml:"-"`
	// For repeats the step once per item, so a loop over hosts or drivers is a
	// list chore walks rather than a bash `for` it cannot see into. nil for the
	// ordinary step. See `chore help loops`.
	For *For `yaml:"-"`
}

// For is a step's loop:
//
//	for: [api, worker]                    # a literal list
//	for: {var: HOSTS}                     # a list, map or string variable
//	for: {var: CSV, split: ',', as: NAME} # a string split on ','; item in NAME
//
// The spelling is go-task's, so a file using it means the same to both.
type For struct {
	// Items is the literal list. Each item is a template.
	Items []string
	// Var names the variable to iterate. Empty for a literal list.
	Var string
	// Split separates the items of a STRING variable. Empty means any run of
	// whitespace, so `{sh: ls}` output and `NAMES: a b c` both work unchanged.
	// A list or map variable is never split: its items are already apart.
	Split string
	// As names the variable that holds the item. Empty means ITEM.
	As string
}

// ItemName is the variable each iteration's item is bound to.
func (f *For) ItemName() string {
	if f.As != "" {
		return f.As
	}
	return "ITEM"
}

// Args is a task's parameter list.
type Args []Arg

// Arg is one declared parameter.
//
// Type is declared rather than inferred. Inferring "boolean" from a true/false
// default was tried first and is subtly wrong: a string parameter whose default
// happens to be "false" would silently become a flag, and a flag would then stop
// consuming its value. An explicit type also lets `--help` say what a task takes.
type Arg struct {
	Name string `yaml:"name"`
	// Short is a single-letter alias, so `-f` can mean `--force`. Opt-in per
	// parameter, because a single-dash word is otherwise DATA — `chore logs -f
	// api` passes -f to the task — and deriving shorts automatically would
	// silently change what every existing file does.
	Short string `yaml:"short"`
	Type  string `yaml:"type"` // "" or "string" (default), "bool", "int"
	Desc  string `yaml:"desc"`
}

// IsBool reports whether the parameter is a flag: present or absent, no value.
func (a Arg) IsBool() bool { return a.Type == TypeBool }

// Parameter types.
const (
	TypeString = "string"
	TypeBool   = "bool"
	TypeInt    = "int"
)

// Names returns the parameter names in declared order.
func (as Args) Names() []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.Name
	}
	return out
}

// Shorts returns the declared short flags, dash included, in declared order.
func (as Args) Shorts() []string {
	var out []string
	for _, a := range as {
		if a.Short != "" {
			out = append(out, "-"+a.Short)
		}
	}
	return out
}

// ParseSemver reads MAJOR.MINOR.PATCH, with an optional leading v, into
// comparable parts. ok is false for anything else — including chore's own
// "dev+a581449", which is deliberately not a version and must not be treated as
// one.
func ParseSemver(s string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(s), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		if p == "" {
			return out, false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// SemverLess compares parts numerically, so 0.10.0 is newer than 0.4.0 — which a
// string comparison gets backwards.
func SemverLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// ValidShort reports whether s can be a short flag: exactly one ASCII letter.
// Digits are excluded because `-5` is a negative number reaching an int
// parameter, and that has to stay data.
func ValidShort(s string) bool {
	if len(s) != 1 {
		return false
	}
	c := s[0]
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// Find returns the declaration for a name, matched case-insensitively because a
// parameter answers to both its declared spelling and its uppercase form.
func (as Args) Find(name string) (Arg, bool) {
	for _, a := range as {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return Arg{}, false
}

// DefaultFor returns the literal default declared for a parameter, in any
// spelling, from the task or the file it lives in. A `sh:` var is not a default
// for this purpose: its value is not known until something runs it.
func (t *Task) DefaultFor(name string) (string, bool) {
	for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
		if v, ok := t.Vars[spelling]; ok && v.Sh == "" && v.File == "" {
			return v.Literal(), true
		}
		if t.File != nil {
			if v, ok := t.File.Vars[spelling]; ok && v.Sh == "" && v.File == "" {
				return v.Literal(), true
			}
		}
	}
	return "", false
}

// ParamIsBool reports whether a parameter is a flag rather than a value.
func (t *Task) ParamIsBool(name string) bool {
	a, ok := t.Args.Find(name)
	return ok && a.IsBool()
}

// NormalizeBool renders a boolean parameter the way both consumers of a variable
// expect: "true" when set, EMPTY when not.
//
// Empty rather than "false" because a Go template treats any non-empty string as
// true — `{{if .VERBOSE}}` would fire on the string "false" — and because the
// shell idiom is `[ -n "$VERBOSE" ]`. One value that reads correctly in both.
func NormalizeBool(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "0", "false", "no", "off":
		return ""
	}
	return "true"
}

// BoolLiteral reports whether s is a word NormalizeBool can READ as a boolean,
// rather than one it merely coerces.
//
// NormalizeBool has to answer for every value a variable can arrive with —
// defaults, dotenv, environment — so "anything not false is true" is the right
// rule there. At the command line it is the wrong one: it makes every typo a
// `true`. `chore deploy typo` set a `live` flag, and so did `-x`, because the
// text was never a boolean and nothing said so. This is the vocabulary a caller
// is allowed to type, and the caller-facing checks reject the rest.
func BoolLiteral(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "0", "false", "no", "off", "1", "true", "yes", "on":
		return true
	}
	return false
}

// RunOnce reports whether the task should execute at most once per invocation.
func (t *Task) RunOnce() bool { return t.Run == "once" }

// SuppressesChildHooks reports whether this task turns off hooks for everything
// it invokes. Absent means no: hooks run unless a coordinator says otherwise.
func (t *Task) SuppressesChildHooks() bool {
	return t.ChildHooks != nil && !*t.ChildHooks
}

// HasHooks reports whether the task declares any lifecycle hook at all, so the
// runner can skip the whole apparatus for the overwhelming majority of tasks
// that declare none.
//
// `on_timeout:` is NOT one of them. It is part of the timeout, which is a safety
// net rather than advice: the things that switch hooks off — --no-lifecycle,
// `child_hooks: false` — must not switch it off, so it cannot be counted here.
func (t *Task) HasHooks() bool {
	return len(t.Before) > 0 || len(t.OnSuccess) > 0 || len(t.OnFailure) > 0 || len(t.After) > 0
}

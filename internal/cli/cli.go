// Package cli is the command line: flags, positional arguments, and listing.
//
// The grammar is the one thing this program will not compromise on. A bare word
// after the task name is an ARGUMENT, never another task name — so
// `chore up mail4.test` means what it looks like. Running several tasks is
// `chore a && chore b`, which is what people type anyway; inheriting make's
// multi-target grammar is what costs every other runner its arguments.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/antimatter-studios/chore/internal/buildinfo"
	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/global"
	"github.com/antimatter-studios/chore/internal/loader"
	"github.com/antimatter-studios/chore/internal/manual"
	"github.com/antimatter-studios/chore/internal/run"
	"github.com/antimatter-studios/chore/internal/ui"
)

// Version is the build's version string, set by main. Exported rather than
// linker-stamped here so the binary has one obvious place it comes from.
var Version = "dev"

// BuildDate is the commit date the release stamped in, empty for a build from
// source (where the toolchain's own vcs.time is used instead).
var BuildDate = ""

// chore:manual invocation
// title: Running tasks
// summary: how a command line is read, and where the task name ends
// aliases: usage, tasks, cli-args
// order: 10
//
// # Running tasks
//
//     chore [flags] <task> [args...] [-- extra]
//
// Flags are read up to the **first non-flag word**, and that word is the task
// name. Everything after it belongs to the task:
//
//     chore logs -f api          # -f is the TASK's, not chore's
//     chore -f other.yml logs    # -f is chore's, because it came first
//
// This is not a parser quirk to work around — it is the rule that makes a task
// able to take options of its own without chore claiming them first.
//
// Everything after `--` is left alone and arrives as `{{.CLI_ARGS}}`, so a task
// can forward arbitrary words to whatever it runs.
//
// With no task named, `chore` lists what is available — the same answer as
// `chore --list`, so running the bare command is never a mystery.
//
// `chore <task> --help` describes that task and **runs nothing**. It works in
// either position: `chore --help up` and `chore up --help` are the same
// question.
//
// ## Dotted task addresses
//
// Use dots in place of colons on the command line, for example
// `chore db.backup.run` for `chore db:backup:run`. This works for included
// project tasks and machine-wide tasks. An exact project task name wins.
// Otherwise, the matching address with the most colon separators wins. If
// matches tie, chore prints their explicit spellings so you can choose.
//
// ## Wrapping a command: `passthrough: true`
//
// `--` is what keeps a task's words apart from chore's. Without it chore reads
// `key=value` as one of its own variables and answers `--help` itself, and a
// task that never reads CLI_ARGS would drop the words silently, so it is the
// rule everywhere. A task that exists to wrap one command can opt out:
//
// ```yaml
// pulumi:
//   passthrough: true
//   cmds: ['pulumi {{.CLI_ARGS}}']
// ```
//
// Chore then stops reading at the task name, the way `sudo` and `env` stop at
// the command they run:
//
//     chore pulumi up --yes -c key=value     # CLI_ARGS: up --yes -c key=value
//     chore pulumi up --help                 # pulumi's help, not chore's
//     chore --help pulumi                    # chore's description of the task
//
// Declared `args:` fill from the first words, positionally — `--param` and
// `NAME=value` are not read — and CLI_ARGS is everything after them. A `--`
// where CLI_ARGS would begin is still chore's separator and is dropped, so
// `chore pulumi -- up --yes` means the same; one further along is passed on,
// so `chore pulumi config set -- key -1` reaches pulumi with its `--`.
//
// `{{.CLI_ARGS}}` is the words joined with spaces, and the shell running the
// script splits that again, so a word with a space, quotes or brackets in it
// does not arrive as typed. To forward the words exactly, quote them:
// `pulumi {{quote .CLI_ARGS}}` — each word becomes one shell word. See
// `chore help variables`.

// chore:manual flags
// title: Flags
// summary: every flag chore itself takes
// order: 10
//
// # Flags
//
//     -C, --dir DIR      change to DIR before looking for the taskfile
//     -f, --file FILE    file to read (default: chores.yml, searched upward)
//     -l, --list         list tasks with their descriptions
//         --dry          print what a task would run, without running it
//         --force        run even if up-to-date checks or a fresh cache: say the work is done
//     -v, --verbose      print each command before it runs
//         --no-color     plain output (also: NO_COLOR, or a non-terminal)
//         --no-lifecycle turn off hooks for this run — see `chore help hooks`
//     -y, --yes          answer every `confirm:` with yes, in advance
//         --register F   register F as global.<name>, with --as <name>
//         --unregister N remove that registered group
//         --freeze N     accept a registered group at its current content
//         --check        load everything and report what does not, without running
//     -h, --help         usage, or a task's own help when a task is named
//         --version      print the version
//
// ## A project elsewhere: --register
//
// `--register <file> --as <name>` records a taskfile that stays in its project
// as a global group, so `chore global.<name>.<task>` answers from anywhere and
// editing that project is visible immediately. `--unregister <name>` removes it.
// Both edit `~/.config/chore/config.yaml` and neither runs a task; a project
// cannot register itself, because only this file is read.
//
// `--freeze` records the group's content — the file and every file it includes
// — so a later change is a `frozen-mismatch` state rather than a silent
// substitution. `--check` loads this project and every global file and reports
// what does not load, without running anything. See `chore help global`.
//
// `--file` also accepts `--taskfile`, and `--no-color` accepts `--no-colour`.
// `--yes` is also read from `CHORE_YES`, for a caller whose command line you do
// not control. It answers questions and nothing else: it does not bypass a
// `preconditions:` check, which is not a question — see `chore help confirm`.
//
// A mistyped long flag is REFUSED rather than bound to something else. That
// matters more than it sounds: before 0.3.0 an unknown `--flag` was taken as a
// positional argument, so a typo silently set a different parameter.
//
// ## Commands are not printed unless you ask
//
// `--verbose` prints each command before it runs. Nothing does otherwise — a
// task's script is written for the shell, not for a reader, and a `case`
// dispatcher or a pipeline with a saved status in the middle of it is several
// lines of noise printed AHEAD of the work, where it cannot be skipped past and
// buries the output that was wanted. Up to 0.10.1 it was printed by default and
// every one of this project's own eleven curated examples switched it off, which
// is a fair verdict on the default.
//
// What that default was worth is kept: when a step fails, the step is printed
// then — after its own output, on stderr, and only when the failure is not being
// ignored. So a five-step task still says which line produced the status.
//
// `--dry` prints the commands INSTEAD of running them, and is unaffected.
//
// ## The four settings, in the order they settle
//
// ```
// a command's own silent:      never printed, --verbose included
// --verbose                    prints everything else
// the task's verbose:/silent:  a loud task in a quiet file, or the reverse
// the file's verbose:/silent:
// ```
//
// - **`verbose: true` on a task** prints its commands with nobody passing a
//   flag. For the task whose commands are part of what the operator is meant to
//   see: a deploy, a destructive migration, anything where "what exactly did it
//   run" is the question afterwards.
// - **`silent: true` on a command** is the only setting attached to THAT text,
//   so it is the only one that can promise it never reaches a screen — a token on
//   a command line. It outranks `--verbose`, and the failing-step report skips it
//   too, because a secret does not become printable by failing.
// - **A task setting both is refused when the file loads.** They are opposite
//   answers to one question; picking a winner silently is how a file ends up
//   meaning something nobody wrote. Across LEVELS there is no conflict, which is
//   what lets one loud task live in a quiet file.
// - **`silent:` on a task or a file** otherwise governs only chore's own progress
//   notices now — in practice the "is up to date" line. It has never touched a
//   command's own output: that is the task's business and passes through
//   untouched.

const usage = `chore — run tasks from a chores.yml

usage:
  chore [flags] <task> [args...] [-- extra]

  Dotted task addresses work for project and global tasks, e.g. chore db.backup.

flags:
  -C, --dir DIR     change to DIR before looking for the Taskfile
  -f, --file FILE   file to read (default: chores.yml, searched upward)
  -l, --list        list tasks with their descriptions
      --dry         print the commands a task would run, without running them
      --force       run even if up-to-date checks or a fresh cache: say the work is done
  -v, --verbose     print each command before it runs
      --no-color    plain output, no colour (also: NO_COLOR, or a non-terminal)
  -y, --yes         answer every confirm: with yes (also: CHORE_YES=1)
      --register <f> register a taskfile as global.<name>, with --as <name>
      --unregister <n>  remove a registered group
      --freeze <n>      accept a registered group at its current content
      --check           load everything and report what does not, without running
  -h, --help        this text
      --version     print the version

manual:
  chore help            list the built-in manual's topics
  chore help <topic>    read one, e.g. chore help hooks

machine-wide:
  chore global:                  the files in ~/.config/chore/global.d
  chore global:<file>:           the tasks in one
  chore global:<file>:<task>     run one from any directory, like any task
  chore global.<file>.<task>     dotted shortcut

arguments:
  A task declares its parameters and receives them positionally:

      up:
        args: [config]
        cmds: ['docker compose --project-name {{.CONFIG}} up']

      chore up mail4.test

  Everything after -- is available as {{.CLI_ARGS}}.
`

// Main runs the command line and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	// One UI per destination: stdout can be a pipe while stderr is still a
	// terminal, so each decides for itself whether to style.
	out, errUI := ui.New(stdout), ui.New(stderr)

	opts, rest, err := parseFlags(args)
	if err != nil {
		errUI.Errorf("%v", err)
		errUI.Raw("\n" + usage)
		return 2
	}
	if opts.noColor {
		out.SetPlain(true)
		errUI.SetPlain(true)
	}
	// --help is global and answers about what the command line NAMES: the program
	// when no task is given, that task when one is. Recognised in either position,
	// since `chore --help up` and `chore up --help` are the same question.
	if opts.help && len(rest) == 0 {
		out.Raw(usage)
		return 0
	}
	if opts.version {
		info := buildinfo.Get(Version, BuildDate)
		// stdout stays EXACTLY the bare version: the Homebrew formula matches on
		// this output, and anything scripted reads the first thing it prints. The
		// context goes to stderr, where it cannot break a pipeline.
		out.Raw(info.Version + "\n")
		errUI.Detail([][2]string{
			{"commit", commitOf(info)},
			{"dated", dated(info.Date)},
			{"built", info.Go + " " + info.Platform},
			{"file", foundTaskfile(opts.file)},
		})
		return 0
	}

	// Say so when this is not the installed release — see ui.Banner.
	if info := buildinfo.Get(Version, BuildDate); info.Dev {
		errUI.Banner("chore", info.Version)
	}

	if opts.dir != "" {
		if err := os.Chdir(opts.dir); err != nil {
			errUI.Errorf("%v", err)
			return 1
		}
	}

	// `--register` and `--unregister` edit the machine's config.yaml. They are
	// not tasks — a project must not be able to add itself — so they are handled
	// before any taskfile is looked for, and they work from any directory.
	if opts.register != "" || opts.unregister != "" || opts.freeze != "" {
		return manageRegistry(out, errUI, opts)
	}
	if opts.check {
		return checkAll(out, errUI, opts)
	}

	// `chore help [topic]` reads the built-in manual, and does so BEFORE a
	// taskfile is required: the manual describes chore, not this project, and
	// someone reading `chore help hooks` to find out how to write a lifecycle
	// block is by definition not standing in a directory that already has one.
	//
	// A project that defines its own `help` task still wins, the same way one
	// defining `version` does — but only when the file actually loads, so a broken
	// taskfile cannot make the manual unreachable.
	if len(rest) > 0 && rest[0] == "help" && !projectDefines("help", opts.file) {
		return manualHelp(out, errUI, rest[1:])
	}

	// `chore global:…` names a task in a file under global.d, so it can be run
	// from any working directory and does not depend on a project taskfile being
	// present. It is an ordinary task in every other respect.
	//
	// The prefix is mandatory rather than a fallback for an unresolved name: it
	// makes the call site readable without knowing what is installed on the
	// machine, and it means a project that happens to define a `homelab:`
	// namespace cannot shadow one silently.
	if len(rest) > 0 && strings.HasPrefix(rest[0], chorefile.GlobalPrefix) {
		return globalMain(stdout, stderr, out, errUI, rest, opts, nil)
	}

	// The config's `alias:` is a second name for the global root, so `g.a` can
	// mean `global.agents`. Read on its own first, without loading one group:
	// loading every global file to find out whether a word is an alias would make
	// a broken one fail for somebody who never asked for a global task.
	if len(rest) > 0 && !opts.list {
		if alias, err := global.RootAlias(); err == nil && alias != "" {
			if first, _, _ := strings.Cut(rest[0], "."); first == alias {
				globals, err := loadGlobals()
				if err != nil {
					errUI.Errorf("%v", err)
					return 1
				}
				_, exact := globalTasks(globals)[rest[0]]
				if expanded, whole := expand(rest[0], globalGroupIndex(globals), exact); expanded != rest[0] {
					// A global group is listed with a trailing colon —
					// `chore global:agents:` — and a task without one.
					rest[0] = expanded
					if whole {
						rest[0] += ":"
					}
					return globalMain(stdout, stderr, out, errUI, rest, opts, globals)
				}
			}
		}
	}

	var globals *global.Set
	if len(rest) > 0 && (rest[0] == "global" || strings.HasPrefix(rest[0], "global.")) {
		var err error
		globals, err = loadGlobals()
		if err != nil {
			errUI.Errorf("%v", err)
			return 1
		}
		// `chore global` and `chore global.` both ask what is installed: the
		// global root is a group, not a task in one.
		if rest[0] == "global" || rest[0] == "global." {
			globals.ListNamespaces(out.Writer())
			return 0
		}
		tasks := globalTasks(globals)
		r := resolveName(tasks, globalGroups(globals), rest[0])
		switch {
		case len(r.ambiguous) > 0:
			errUI.Errorf("ambiguous global address %q; use one of: %s", rest[0], strings.Join(r.ambiguous, ", "))
			return 1
		case r.task != "":
			if projectDefines(rest[0], opts.file) {
				// The project's own task with this exact spelling wins, as an
				// exact task name always does — but the global one still exists
				// and is now unreachable from here, so say so.
				errUI.Warnf("%q is a task in this project and also the global task %s — ran the project's task", rest[0], r.task)
				break
			}
			rest[0] = r.task
			if r.shadowed != "" {
				errUI.Warnf("%q is both a task and the group %s: — ran the task; `chore %s.` lists the group", rest[0], r.shadowed, rest[0])
			}
			return globalMain(stdout, stderr, out, errUI, rest, opts, globals)
		case r.group != "":
			if projectDefines(rest[0], opts.file) {
				errUI.Warnf("%q is a task in this project and also the group %s: — ran the task; `chore %s.` lists the group", rest[0], r.group, rest[0])
				break
			}
			p, err := globalProject(globals, r.group)
			if err != nil {
				errUI.Errorf("%v", err)
				return 1
			}
			listGroup(out, p, r.group)
			return 0
		default:
			if strings.HasSuffix(rest[0], ".") {
				base := strings.TrimSuffix(rest[0], ".")
				if _, ok := tasks[base]; ok {
					errUI.Errorf("no global group %q — %q is a task; drop the dot to run it", base, base)
				} else {
					errUI.Errorf("no global group %q and no task of that name", base)
				}
				return 1
			}
			if projectDefines(rest[0], opts.file) {
				break
			}
			if name, st, ok := globals.ProblemOf(rest[0]); ok {
				errUI.Errorf("global group %q is %s: %s", name, st.Problem, st.Detail)
				return 1
			}
			errUI.Errorf("no global task or group %q", rest[0])
			return 1
		}
	}

	path, err := findTaskfile(opts.file)
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	if base := filepath.Base(path); strings.EqualFold(base, "Taskfile.yml") || strings.EqualFold(base, "Taskfile.yaml") {
		errUI.Errorf("reading %s — rename it to %s; go-task ignores `args:` and mishandles `task <task> VAR=value`, so one file for both runners is a trap",
			base, Filenames[0])
	}

	project, err := loader.Load(path)
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	if len(rest) > 0 && !opts.list && !strings.Contains(rest[0], ":") {
		name := rest[0]
		r := resolveName(project.Tasks, projectGroups(project), name)
		switch {
		case len(r.ambiguous) > 0:
			what := "task address"
			if r.groupAmbig {
				what = "group address"
			}
			errUI.Errorf("ambiguous %s %q; use one of: %s", what, name, strings.Join(r.ambiguous, ", "))
			return 1
		case r.task != "":
			rest[0] = r.task
			if r.shadowed != "" {
				errUI.Warnf("%q is both a task and the group %s: — ran the task; `chore %s.` lists the group", name, r.shadowed, name)
			}
		case r.group != "":
			listGroup(out, project, r.group)
			return 0
		case strings.HasSuffix(name, "."):
			// The dot asked for a group and there is none. Say what the name
			// is instead of "no task \"db.\"", which reads like a typo.
			base := strings.TrimSuffix(name, ".")
			if _, ok := project.Tasks[base]; ok {
				errUI.Errorf("no group %q — %q is a task; drop the dot to run it", base, base)
			} else {
				errUI.Errorf("no group %q and no task of that name", base)
			}
			return 1
		}
	}
	// Every global file, on every run: a project task can depend on
	// `global:ssh:unlock` or travel `route: global:homelab:pi`.
	if globals == nil {
		globals, err = loadGlobals()
	}
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}

	if err == nil {
		err = globals.Attach(project)
	}
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}

	// A project that asks to be registered is offered here, once, before it
	// runs — so the answer decides whether its tasks answer from anywhere.
	freshDir, dirErr := effectiveGlobalDir()
	if dirErr != nil {
		freshDir = ""
	}
	consent(out, errUI, globals, project, path, freshDir, opts)

	// Now that both trees are in, an alias can be spelled out: `d.run` reaches
	// an include aliased `d`, and `global.agents` keeps meaning what it always
	// did. An exact task name still wins over every translation.
	if len(rest) > 0 && !opts.list {
		exact := false
		if _, ok := project.Tasks[rest[0]]; ok {
			exact = true
		}
		if t, ok := globalTasks(globals)[rest[0]]; ok && t != nil {
			exact = true
		}
		groups := append(projectGroupIndex(project), globalGroupIndex(globals)...)
		if expanded, _ := expand(rest[0], groups, exact); expanded != rest[0] {
			rest[0] = expanded
		}
	}

	return runProject(project, rest, opts, stdout, stderr, out, errUI)
}

// stdinReader and ttyOverride let a test answer a prompt and say that a
// terminal is there, the same way globalDirOverride points the loader at a temp
// directory. Production reads os.Stdin and asks the real one.
var (
	stdinReader io.Reader = os.Stdin
	ttyOverride *bool
)

func stdinIsTTY() bool {
	if ttyOverride != nil {
		return *ttyOverride
	}
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// consent offers to register a project that asks to be, and records the answer.
//
// Only when the project ROOT is the working directory: registering makes its
// tasks answer from ANY directory, so offering it from a subdirectory would
// offer something broader than the command that was just run. Never without a
// terminal, and never answered by `--yes` — `--yes` confirms what a task asks,
// and must not install somebody's repository machine-wide.
func consent(out, errUI *ui.UI, globals *global.Set, project *chorefile.Project, path, dir string, opts options) {
	if !project.Root.Register || opts.yes || opts.dry || opts.list || opts.check || !stdinIsTTY() {
		return
	}
	cwd, err := os.Getwd()
	if err != nil || filepath.Dir(path) != cwd {
		return
	}
	name := filepath.Base(filepath.Dir(path))
	if err := chorefile.CheckGroupName(name); err != nil {
		// A directory name that cannot be a group name needs `--register --as`,
		// so asking here would be asking a question with one answer.
		return
	}
	if _, known := globals.Registered[name]; known {
		return
	}
	if !ask(errUI, fmt.Sprintf("register this project as global.%s, so its tasks answer from any directory?", name)) {
		if err := global.Disable(name, path); err != nil {
			errUI.Errorf("%v", err)
			return
		}
		out.Dim("declined global.%s; `chore --register %s --as %s` re-opens it", name, path, name)
		return
	}
	if err := global.Register(name, path, dir); err != nil {
		errUI.Errorf("%v", err)
		return
	}
	out.Dim("registered global.%s", name)
}

// ask puts one question with a no by default, so the key pressed without
// reading it cannot do anything.
func ask(errUI *ui.UI, question string) bool {
	fmt.Fprint(errUI.Writer(), question+" [y/N] ")
	line, _ := bufio.NewReader(stdinReader).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// manageRegistry answers `--register` and `--unregister`. Both edit one file the
// user owns, and neither needs a project or a taskfile.
func manageRegistry(out, errUI *ui.UI, opts options) int {
	switch {
	case opts.register != "" && opts.unregister != "":
		errUI.Errorf("--register and --unregister are different jobs; do one at a time")
		return 2
	case opts.freeze != "":
		if err := global.Freeze(opts.freeze); err != nil {
			errUI.Errorf("%v", err)
			return 1
		}
		out.Dim("froze global.%s at its current content; a later change is a mismatch", opts.freeze)
		return 0
	case opts.unregister != "":
		if err := global.Unregister(opts.unregister); err != nil {
			errUI.Errorf("%v", err)
			return 1
		}
		out.Dim("unregistered global.%s", opts.unregister)
		return 0
	}
	if opts.as == "" {
		errUI.Errorf("--register needs `--as <name>` — the word after `global.`")
		return 2
	}
	dir, err := effectiveGlobalDir()
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	if err := global.Register(opts.as, opts.register, dir); err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	out.Dim("registered global.%s from %s", opts.as, opts.register)
	return 0
}

// checkAll loads this project and the machine's own files, and reports what does
// not load, without running anything.
//
// Its whole purpose is answering "is everything fine?", so anything that is not
// ok exits 1 — including a registered group that is merely degraded. That is
// the one place a degraded group should fail: inspection is asked for, and an
// unrelated task run is not.
func checkAll(out, errUI *ui.UI, opts options) int {
	code := 0

	if path, err := findTaskfile(opts.file); err != nil {
		out.Dim("project  none here")
	} else if _, err := loader.Load(path); err != nil {
		errUI.Errorf("project  %s\n%v", path, err)
		code = 1
	} else {
		out.Dim("project  ok  %s", path)
	}

	dir, err := effectiveGlobalDir()
	if err != nil {
		errUI.Errorf("%v", err)
		return 1
	}
	set, err := global.Load(dir)
	if err != nil {
		errUI.Errorf("global  %s\n%v", dir, err)
		return 1
	}
	if err := global.AttachRegistry(set); err != nil {
		errUI.Errorf("global  %s\n%v", dir, err)
		code = 1
	}
	if bad := set.Check(out.Writer()); bad > 0 {
		code = 1
	}
	return code
}

// runProject is THE task invocation path: a project's tasks and a global file's
// both come through here, so there is one way arguments are bound, one --help,
// one --dry, and one way an interrupt is reported.
func runProject(project *chorefile.Project, rest []string, opts options, stdout, stderr io.Writer, out, errUI *ui.UI) int {
	// No task named, or an explicit --list: describe what is available. This is
	// the same answer, so `chore` on its own is never a mystery.
	if len(rest) == 1 && rest[0] == "version" {
		if _, ok := project.Tasks["version"]; !ok {
			out.Raw(buildinfo.Get(Version, BuildDate).Version + "\n")
			return 0
		}
	}

	if opts.list || len(rest) == 0 {
		out.List(listing(project))
		return 0
	}

	r := run.New(project, stdout, stderr)
	if dialerOverride != nil {
		r.Dialer = *dialerOverride
	}
	r.DryRun, r.Force, r.Verbose = opts.dry, opts.force, opts.verbose
	r.ChoreExe, r.ChoreVersion = choreExe(), buildinfo.Get(Version, BuildDate).Version
	r.NoLifecycle = opts.noLifecycle
	r.Yes = opts.yes || choreYes()
	r.CLIArgs = opts.cliArgs
	r.CacheDir = cacheDir()

	// Words after the task name are its positional arguments, except NAME=value
	// and --param value for a parameter the task declares. All three are bound
	// before `dotenv:` is resolved, so `chore config:check CONFIG=mail4.test` acts
	// on mail4.test. Task accepts the NAME=value syntax but resolves dotenv while
	// parsing, before CLI variables exist, so it silently used the default.
	// `chore <task> --help` describes the TASK, and never runs it. Everything after
	// a task name is otherwise the task's data, so --help was binding as a
	// positional argument and `chore instance:up --help` STARTED a stack. A flag
	// that reads as "tell me about this" must never do anything. Text after `--` is
	// left alone, so a task that genuinely needs to pass --help along still can.
	//
	// A `passthrough:` task is the exception to all of it: the words after its
	// name are the wrapped command's, `--help` included, so only `chore --help
	// <task>` describes it.
	task, known := project.Tasks[rest[0]]
	passthrough := known && task.Passthrough
	if opts.help || (!passthrough && wantsHelp(rest[1:])) {
		taskHelp(out, project, rest[0])
		return 0
	}

	// Checked here, not at load: --list and --help are inspection, and someone
	// staring at a version refusal needs to be able to read the file that caused
	// it. Everything that RUNS passes through this point.
	if err := checkChoreVersion(project, buildinfo.Get(Version, BuildDate)); err != nil {
		errUI.Errorf("%v", err)
		return 1
	}

	var args []string
	var callVars map[string]string
	if passthrough {
		args, r.CLIArgs = passthroughWords(task, rest[1:], opts)
	} else {
		var err error
		args, callVars, err = splitArgs(rest[1:], declaredParams(project, rest[0]))
		if err != nil {
			errUI.Errorf("%v", err)
			return 2
		}
	}

	// The same NAME=value pairs are ALSO global for the run, so they survive into
	// the tasks this one calls — `chore down CONFIG=mail1` has to reach the
	// `- task: postgres:down` inside `down`.
	r.CLIVars = callVars

	ctx, stopSignals, interruptedBy := signalContext()
	defer stopSignals()

	if err := r.Invoke(ctx, rest[0], args, callVars); err != nil {
		// An interrupted run is not a failed one, and the error it produced is
		// "context canceled" — true and useless. Report the interrupt, and exit
		// 128+signal, which is what every shell reports for a signalled command
		// and what a caller checking $? already knows how to read.
		if sig := interruptedBy(); sig != 0 {
			verb := "interrupted"
			if sig == syscall.SIGTERM {
				verb = "terminated"
			}
			errUI.Errorf("%s: stopped %s and anything it started", verb, rest[0])
			return 128 + int(sig)
		}
		// A timeout has already reported itself, at the moment it happened and with
		// the detail this line could not carry — which process group it signalled.
		// Saying it again here is one identical line under another; the status is
		// what is left to report, and that is the return below.
		var timedOut *run.TimeoutError
		var refused *run.RefusalError
		var declined *run.DeclineError
		if errors.As(err, &refused) || errors.As(err, &declined) {
			errUI.Raw(fmt.Sprintf("task: %v\n", err))
		} else if !errors.As(err, &timedOut) {
			errUI.Errorf("%v", err)
		}
		return run.ExitCode(err)
	}
	return 0
}

// chore:manual interrupts
// title: Ctrl-C and cleanup
// summary: what an interrupt stops, and what still runs afterwards
// aliases: ctrl-c, signals, cleanup
// order: 10
//
// # Ctrl-C and cleanup
//
// **An interrupt stops the task, not just chore.** A script runs in its OWN
// process group, which is what lets cancellation kill what the script started
// rather than only the shell — but the terminal signals the FOREGROUND group,
// which is chore. So SIGINT and SIGTERM are caught, cancel the run, and take the
// group with them.
//
// Without that, `chore app:run` exited instantly and left `flutter run` behind:
// chore died from the default action, and the hook that would have killed the
// group never fired because nothing ever cancelled the context.
//
// **`interactive: true` trades that away, deliberately.** A child in its own
// process group is a BACKGROUND group as far as the terminal is concerned: it
// cannot take the foreground, so a full-screen program draws nothing until it
// dies and reading /dev/tty raises SIGTTIN. A task that must prompt therefore
// shares chore's group, and cancelling it signals the process rather than the
// group — so what THAT task starts is not swept up. It is opt-in per task for
// exactly this reason: the guarantee above is worth more than a prompt almost
// everywhere.
//
// Exit status is 128+signal, which is what every shell reports for a signalled
// command and what a caller checking `$?` already knows how to read. An
// interrupted run is reported as interrupted, not as the failure its internal
// error would suggest.
//
// **Teardown survives the interrupt.** `defer:` steps and every best-effort hook
// run afterwards on a FRESH context with a bounded grace budget, because a
// cancelled context cannot start a process — teardown issued on one would be
// silently skipped at the exact moment it matters most.
//
// **A second signal is not caught.** Someone pressing Ctrl-C twice has stopped
// waiting for a tidy shutdown, so the default action takes over and there is
// always a way out.

// signalContext returns a context cancelled by SIGINT or SIGTERM, a function to
// release the handler, and one reporting which signal arrived (0 if none).
//
// Without this, Ctrl-C left processes running. A task's script runs in its OWN
// process group (see internal/shell), so the terminal's SIGINT — which reaches
// only the foreground process group — never touches it; chore died instantly
// from the default action, and the Cancel hook that would have killed the
// group never fired because nothing ever cancelled the context. `chore app:run`
// exited while `flutter run` carried on.
//
// A SECOND signal is deliberately not caught: someone pressing Ctrl-C twice has
// stopped waiting for a tidy shutdown, and the default action takes over.
func signalContext() (context.Context, func(), func() syscall.Signal) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)

	// done releases the waiter when the run ends without a signal. Without it the
	// goroutine blocks on the channel forever — invisible in a CLI that is about
	// to exit, but Main is called hundreds of times in one test binary.
	var got atomic.Int32
	done := make(chan struct{})
	go func() {
		select {
		case s := <-ch:
			if sig, ok := s.(syscall.Signal); ok {
				got.Store(int32(sig))
			}
			// Stop catching: a SECOND Ctrl-C means the person has stopped waiting
			// for a tidy shutdown, and the default action should take over.
			signal.Stop(ch)
			cancel()
		case <-done:
		}
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
			cancel()
		})
	}
	return ctx, stop, func() syscall.Signal { return syscall.Signal(got.Load()) }
}

type options struct {
	dir, file                                                      string
	list, dry, force, verbose, help, version, noColor, noLifecycle bool
	yes                                                            bool
	cliArgs                                                        []string
	// register and unregister are the registry commands: they edit config.yaml
	// rather than run anything, so they do not need a taskfile.
	register, unregister, as string
	// freeze records a registered group's content, so a later change to it is
	// a state rather than a silent substitution.
	freeze string
	// check loads everything and reports what does not load, without running
	// anything: it is how a project or a registry entry is inspected.
	check bool
	// dashDash records that `--` was typed at all. cliArgs alone cannot say:
	// `chore t --` and `chore t` both leave it empty, and a passthrough task has
	// to know where the `--` stood to decide whose it was.
	dashDash bool
}

// parseFlags reads flags up to the first non-flag word, which is the task name.
// Anything after it belongs to the task, so `chore logs -f api` passes -f to the
// task rather than to chore. Anything after `--` becomes CLI_ARGS.
func parseFlags(args []string) (options, []string, error) {
	var o options
	var rest []string

	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			o.cliArgs, o.dashDash = args[i+1:], true
			return o, rest, nil
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		need := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("flag -%s needs a value", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "C", "dir":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.dir = v
		case "f", "file", "taskfile":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.file = v
		case "l", "list":
			o.list = true
		case "register":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.register = v
		case "unregister":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.unregister = v
		case "check":
			o.check = true
		case "freeze":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.freeze = v
		case "as":
			v, err := need()
			if err != nil {
				return o, nil, err
			}
			o.as = v
		case "no-color", "no-colour":
			o.noColor = true
		case "dry", "dry-run":
			o.dry = true
		case "force":
			o.force = true
		case "v", "verbose":
			o.verbose = true
		case "no-lifecycle":
			o.noLifecycle = true
		case "y", "yes":
			o.yes = true
		case "h", "help":
			o.help = true
		case "version", "V":
			o.version = true
		default:
			return o, nil, fmt.Errorf("unknown flag %q", a)
		}
	}

	for ; i < len(args); i++ {
		if args[i] == "--" {
			o.cliArgs, o.dashDash = args[i+1:], true
			break
		}
		rest = append(rest, args[i])
	}
	return o, rest, nil
}

// passthroughWords reads the words after a `passthrough:` task's name the way
// `sudo` reads its command: the first fill the task's declared parameters
// positionally, and the rest are CLI_ARGS exactly as typed.
//
// parseFlags has already split the line at the first `--`, so this decides
// whose that `--` was. Where CLI_ARGS would begin, or before, it is chore's
// separator as for any task and is dropped, so the spelling every other task
// needs — `chore pulumi -- up --yes` — keeps working. Further along it is the
// wrapped command's own: `chore pulumi config set -- key -1` must reach pulumi
// with its `--`.
func passthroughWords(t *chorefile.Task, words []string, opts options) ([]string, []string) {
	all := append([]string(nil), words...)
	if opts.dashDash {
		if len(all) > len(t.Args) {
			all = append(all, "--")
		}
		all = append(all, opts.cliArgs...)
	}
	n := min(len(t.Args), len(all))
	return all[:n], all[n:]
}

// choreYes reads CHORE_YES, the environment spelling of --yes.
//
// It exists for the caller whose command line you do not control — a scheduler,
// a wrapper, a CI step invoking someone else's script. Any value but the empty
// string and the usual noes counts, because an environment variable set at all
// is a deliberate act, and a run that stopped on a question because the value
// was `1` rather than `true` would be a worse surprise than the strictness is
// worth.
func choreYes() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CHORE_YES"))) {
	case "", "0", "no", "false":
		return false
	}
	return true
}

// choreExe is the path of the running binary, for {{.CHORE_EXE}}. It falls back to
// the bare name: on the rare platform where the path cannot be determined,
// letting PATH answer is better than interpolating an empty string, which would
// silently produce a command that runs the next word instead.
func choreExe() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return "chore"
}

// checkChoreVersion enforces `chore_min_version`, which a file uses to say what
// it is written against.
//
// The need is real: a Taskfile's safety can rest on the RUNNER. One driving
// money declared every dangerous flag as a string compared to "true" purely
// because chore < 0.4.0 bound an unknown --flag positionally and let a bool take
// any value, so `--robot-name x` set an unrelated flag and spent a one-shot
// resource. With the floor stated, the file can drop the workaround.
//
// A dev build is exempt. It is built from source, has no version to compare, and
// already announces itself with a banner on every run — judging it against a
// floor would only stop chore from running its own Taskfile.
func checkChoreVersion(p *chorefile.Project, info buildinfo.Info) error {
	need, from := choreVersionFloor(p)
	if need == "" || info.Dev {
		return nil
	}
	want, _ := chorefile.ParseSemver(need) // decode rejected anything else
	have, ok := chorefile.ParseSemver(info.Version)
	if !ok {
		// Not a release and not flagged dev: nothing to compare, so refuse rather
		// than assume, the same way the rest of this program treats unknown.
		return fmt.Errorf("%s requires chore_min_version %s, and this build reports"+
			" %q, which is not a version — refusing rather than assuming", from, need, info.Version)
	}
	if chorefile.SemverLess(have, want) {
		return fmt.Errorf("chore %s is too old: %s requires chore_min_version %s.\n"+
			"  Upgrade with `brew upgrade chore`, or run an older copy of the file.",
			info.Version, from, need)
	}
	return nil
}

// choreVersionFloor returns the strictest floor any loaded file declares, and
// the file that declared it. Includes are covered: a floor belongs to the file
// that needs it, and the tasks it contributes are still run by this binary.
func choreVersionFloor(p *chorefile.Project) (need, from string) {
	var best [3]int
	consider := func(f *chorefile.File) {
		if f == nil || f.ChoreMinVersion == "" {
			return
		}
		v, ok := chorefile.ParseSemver(f.ChoreMinVersion)
		if !ok || !chorefile.SemverLess(best, v) {
			return
		}
		best, need, from = v, f.ChoreMinVersion, f.Path
	}
	consider(p.Root)
	for _, t := range p.Tasks {
		consider(t.File)
	}
	return need, from
}

// declaredParams returns the parameter names a task declares, lowercased for
// matching. An unknown task yields none, so the runner reports the bad name
// rather than the parser complaining about its arguments.
func declaredParams(p *chorefile.Project, task string) map[string]param {
	t, ok := p.Tasks[task]
	if !ok {
		return nil
	}
	out := make(map[string]param, len(t.Args))
	for _, a := range t.Args {
		p := param{name: a.Name, boolean: a.IsBool()}
		out[paramKey(a.Name)] = p
		if a.Short != "" {
			// Keyed WITH its dash. A parameter name cannot contain one (it has to
			// be usable as {{.Name}}), so a short can never collide with a name,
			// and one map answers both lookups.
			out["-"+a.Short] = p
		}
	}
	return out
}

// param is a declared parameter as the parser needs to see it: what to call it,
// and whether it takes a value.
type param struct {
	name    string
	boolean bool
}

// flagSpelling renders a parameter name the way a caller types it: hyphens where
// the declaration must use underscores.
func flagSpelling(name string) string {
	return strings.ReplaceAll(name, "_", "-")
}

// paramKey normalises a parameter spelling for matching: case-folded, with `-`
// folded onto `_`.
//
// A declared name cannot contain a hyphen — it has to be a usable variable
// name, and the loader rejects `args: [train-bars]` for that reason — so a
// two-word parameter is always `train_bars` in the file. On the command line
// the convention is the opposite: nobody types --train_bars. Without this fold
// the underscore spelling is the only one that reaches the parameter, and
// --train-bars silently becomes a positional instead.
func paramKey(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "-", "_")
}

// chore:manual arguments
// title: Task arguments
// summary: declaring parameters, and the three ways to supply one
// aliases: args, parameters, params
// order: 20
//
// # Task arguments
//
// This is the feature chore exists for. go-task has no equivalent, so a value
// could only reach a task as an environment variable set before the command.
//
// A task declares its parameters in positional order:
//
// ```yaml
// up:
//   args:
//     - config                     # shorthand for {name: config}
//     - name: follow
//       short: f
//       type: bool
//       desc: keep streaming
//   cmds:
//     - docker compose -p {{.CONFIG}} up {{if .FOLLOW}}--follow{{end}}
// ```
//
// A parameter is readable as `{{.CONFIG}}` and as `$CONFIG` in the script.
//
// ## The three call forms
//
// ```
// chore up mail4.test              # positional
// chore up CONFIG=mail4.test       # named
// chore up --config mail4.test     # flag, or -c with `short: c`
// ```
//
// All three bind BEFORE `dotenv:` is resolved, so a `dotenv:` path may be keyed
// on a parameter: `dotenv: ['config/{{.CONFIG}}/config.env']`. go-task resolves
// dotenv while parsing, before CLI variables exist, which is why the same line
// there silently loads the default config and acts on the wrong stack.
//
// The same `NAME=value` pairs are also global to the run, so they reach the
// tasks this one calls. `chore down CONFIG=mail1` has to arrive at the
// `- task: postgres:down` inside `down`, or the child renders a container name
// with a hole in it and matches nothing.
//
// ## Types
//
// ```
// type: string   (default)
// type: bool     a flag: present or absent, no value
// type: int
// ```
//
// The type is declared, never inferred. Inferring "boolean" from a `false`
// default was tried and is subtly wrong: a string parameter whose default
// happens to be "false" would become a flag and stop consuming its value.
//
// A bool takes `true`/`false`/`1`/`0`/`yes`/`no` and REFUSES anything else,
// rather than treating every value as true.
//
// ## Short flags
//
// Opt-in per parameter, with `short: f`. Not derived automatically, because a
// single-dash word is otherwise the task's DATA — `chore logs -f api` passes
// `-f` to the task — and inventing shorts would change what existing files do.
// Shorts bundle: `-abc`. `-h` cannot be claimed; it is answered before the task
// runs, so the parameter would be unreachable.

// splitArgs sorts the words after a task name into positional arguments and
// variables. Three forms are accepted:
//
//	chore up mail4.test           positional, in the order `args:` declares
//	chore up CONFIG=mail4.test    a variable, as Task spells it
//	chore up --config mail4.test  a named parameter, if the task declares `config`
//
// A flag is only consumed when it names a DECLARED parameter; anything else
// stays a positional word and reaches the task, so `chore logs -f api` still
// passes -f to the task rather than being rejected here.
//
// Nothing is rejected HERE, but a word left over that is spelled like a long
// flag is refused when it is bound (see bindArgs): reaching that point means it
// names no parameter the task has, which makes it a typo, and binding it anyway
// is silent — for a bool parameter NormalizeBool reads the flag's own text as
// "true".
func splitArgs(words []string, params map[string]param) ([]string, map[string]string, error) {
	var args []string
	vars := map[string]string{}

	for i := 0; i < len(words); i++ {
		w := words[i]

		if strings.HasPrefix(w, "--") && len(w) > 2 {
			name, value, hasValue := strings.Cut(w[2:], "=")
			if declared, ok := params[paramKey(name)]; ok {
				switch {
				case declared.boolean:
					// Presence is the value. Crucially it must not eat the next
					// word: `chore logs --follow api` leaves api as a positional.
					//
					// Checked before normalising, which is the only point the
					// text still exists: NormalizeBool would have turned
					// --live=maybe into "true" and nothing downstream could
					// tell it from --live=yes.
					if hasValue && !chorefile.BoolLiteral(value) {
						return nil, nil, fmt.Errorf(
							"--%s must be true or false, got %q", name, value)
					}
					value = chorefile.NormalizeBool(valueOr(value, hasValue, "true"))
				case !hasValue:
					if i+1 >= len(words) {
						return nil, nil, fmt.Errorf("--%s needs a value", name)
					}
					i++
					value = words[i]
				}
				setParam(vars, declared.name, value)
				continue
			}
		}

		// A short flag, but only one a parameter opted into with `short:`. An
		// undeclared single-dash word stays data, which is what keeps `chore logs
		// -f api` and `tar -xzf` working in files that declare no shorts.
		if strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && len(w) > 1 {
			letters, value, hasValue := strings.Cut(w[1:], "=")

			if len(letters) == 1 {
				if declared, ok := params["-"+letters]; ok {
					switch {
					case declared.boolean:
						if hasValue && !chorefile.BoolLiteral(value) {
							return nil, nil, fmt.Errorf("-%s must be true or false, got %q", letters, value)
						}
						value = chorefile.NormalizeBool(valueOr(value, hasValue, "true"))
					case !hasValue:
						if i+1 >= len(words) {
							return nil, nil, fmt.Errorf("-%s needs a value", letters)
						}
						i++
						value = words[i]
					}
					setParam(vars, declared.name, value)
					continue
				}
			} else if !hasValue {
				bundled, err := bundledShorts(letters, params)
				if err != nil {
					return nil, nil, err
				}
				if bundled != nil {
					for _, declared := range bundled {
						setParam(vars, declared.name, "true")
					}
					continue
				}
			}
		}

		if name, value, ok := strings.Cut(w, "="); ok && chorefile.IsName(name) {
			vars[name] = value
			// If it names a declared parameter, set the declared spelling too, so
			// {{.config}} and {{.CONFIG}} cannot disagree inside one task — a
			// supplied value must beat the default in BOTH cases.
			if declared, isParam := params[paramKey(name)]; isParam {
				if declared.boolean {
					if !chorefile.BoolLiteral(value) {
						return nil, nil, fmt.Errorf(
							"%s must be true or false, got %q", name, value)
					}
					value = chorefile.NormalizeBool(value)
				}
				setParam(vars, declared.name, value)
			}
			continue
		}
		args = append(args, w)
	}

	if len(vars) == 0 {
		return args, nil, nil
	}
	return args, vars, nil
}

// bundledShorts resolves `-abc` into the parameters those letters name.
//
// It returns nil (and no error) unless EVERY letter is a declared short, because
// a word chore does not recognise has to stay data — `tar -xzf archive` is not
// its business. When every letter is declared but one of them takes a value, the
// bundle is refused instead of guessed: `-abo file` could reasonably mean either
// `-a -b -o file` or an -o whose value is the letters after it, and picking one
// silently is how a flag ends up set to a filename.
func bundledShorts(letters string, params map[string]param) ([]param, error) {
	out := make([]param, 0, len(letters))
	for _, c := range letters {
		declared, ok := params["-"+string(c)]
		if !ok {
			return nil, nil
		}
		if !declared.boolean {
			return nil, fmt.Errorf(
				"-%s takes a value, so it cannot be bundled in -%s; write it on its own",
				string(c), letters)
		}
		out = append(out, declared)
	}
	return out, nil
}

// setParam records a parameter under the declared spelling and its uppercase
// form, so {{.config}} and {{.CONFIG}} cannot disagree.
func setParam(vars map[string]string, name, value string) {
	vars[name] = value
	if upper := strings.ToUpper(name); upper != name {
		vars[upper] = value
	}
}

func valueOr(value string, has bool, fallback string) string {
	if has {
		return value
	}
	return fallback
}

// Filenames are the names looked for, in order.
//
// chores.yml rather than Taskfile.yml because the two runners are no longer
// interchangeable: chore reads `args:` and go-task ignores it, and go-task's
// silent mishandling of `task <t> CONFIG=x` is a trap a shared filename invites
// people to walk into. Taskfile.yml is still accepted last, so a repository can
// migrate without a flag day — with a notice, because a file that two programs
// might claim should not be ambiguous for long.
var Filenames = []string{"chores.yml", "chores.yaml", "Taskfile.yml", "Taskfile.yaml"}

// findTaskfile resolves the file to read, searching upward from the working
// directory so `chore` works from a subdirectory.
func findTaskfile(explicit string) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); err != nil {
			return "", err
		}
		return abs, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		for _, name := range Filenames {
			candidate := filepath.Join(dir, name)
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s here or in any parent directory", Filenames[0])
		}
		dir = parent
	}
}

// listing groups the project's tasks by namespace for rendering, hiding internal
// ones and listing each canonical name once. The description is the task's
// `desc`, so there is nothing to keep in sync.
//
// Grouping only — how it LOOKS is internal/ui's business, including the padding.
// The width used to be computed here with %-*s, which counts bytes, so a task
// name containing anything outside ASCII pushed every later description out of
// column.
func listing(p *chorefile.Project) []ui.Group {
	// The root file's own tree, which is what `chore --list` asks about: a
	// project's tasks, or one global file's. Every global task is attached to
	// every run, but they are listed by `chore global:`, not here.
	within := ""
	if p.Root != nil && p.Root.Namespace != "" {
		within = p.Root.Namespace + ":"
	}
	groups := map[string][]ui.Task{}
	for name, t := range p.Tasks {
		if t.Internal || name != t.Name { // skip aliases: list the canonical name once
			continue
		}
		if !strings.HasPrefix(name, within) || within == "" && chorefile.IsGlobalRef(name) {
			continue
		}
		ns := "(root)"
		if i := strings.LastIndex(name, ":"); i >= 0 {
			ns = name[:i]
		}
		groups[ns] = append(groups[ns], ui.Task{Name: name, Desc: t.Desc})
	}

	out := make([]ui.Group, 0, len(groups))
	for ns, tasks := range groups {
		out = append(out, ui.Group{Name: ns, Tasks: tasks})
	}
	return out
}

// dated renders the commit date with its age, which is the question someone
// actually has: not "what is the timestamp" but "how old is this". The age is
// computed at RUN time — only the stamp has to be fixed for a rebuild to produce
// identical bytes.
func dated(iso string) string {
	if iso == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return fmt.Sprintf("%s (%s)", t.Format("2006-01-02 15:04 MST"), age(time.Since(t)))
}

// age says roughly how long ago, in the largest unit that is still informative.
func age(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute")
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour")
	case d < 60*24*time.Hour:
		return plural(int(d.Hours()/24), "day")
	default:
		return plural(int(d.Hours()/24/30), "month")
	}
}

func plural(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s ago", unit)
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}

// commitOf renders the revision for the --version block, marking a tree that had
// uncommitted changes.
//
// Empty — so Detail drops the row — in two cases: the build recorded no revision
// (a release, built with -buildvcs=false so that two builds of the same source are
// byte-identical, with the stamped version as its identity instead), or the
// version string already contains it, which is every dev build. Printing
// "dev+8e37399-dirty" and then "commit 8e37399 (uncommitted changes)" underneath
// says one thing twice.
func commitOf(i buildinfo.Info) string {
	if i.Commit == "" || strings.Contains(i.Version, i.Commit) {
		return ""
	}
	if i.Dirty {
		return i.Commit + " (uncommitted changes)"
	}
	return i.Commit
}

// foundTaskfile reports which file chore would read from here, so `--version` also
// answers "and is it even looking at the project I think it is". Not an error if
// there is none — asking for a version outside a project is normal.
func foundTaskfile(flag string) string {
	path, err := findTaskfile(flag)
	if err != nil {
		return ""
	}
	return path
}

// wantsHelp reports whether -h/--help appears among a task's words, before any `--`
// that hands the rest to the task verbatim.
func wantsHelp(words []string) bool {
	for _, w := range words {
		if w == "--" {
			return false
		}
		if w == "-h" || w == "--help" {
			return true
		}
	}
	return false
}

// hasDefault reports whether a parameter has a value to fall back on: in the task's
// own vars, or in the vars of the file it is written in, under either spelling.
func hasDefault(t *chorefile.Task, name string) bool {
	for _, vars := range []map[string]chorefile.Var{t.Vars, fileVars(t)} {
		for _, n := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			if _, ok := vars[n]; ok {
				return true
			}
		}
	}
	return false
}

func fileVars(t *chorefile.Task) map[string]chorefile.Var {
	if t.File == nil {
		return nil
	}
	return t.File.Vars
}

// taskHelp prints what a task takes, from its own declarations — the desc, its
// parameters with their types and descriptions, and the ways it can be called.
func taskHelp(u *ui.UI, p *chorefile.Project, name string) {
	t, ok := p.Tasks[name]
	if !ok {
		u.Errorf("no task %q", name)
		return
	}
	u.Title("chore "+name, "")
	if t.Desc != "" {
		u.Dim("%s", "  "+t.Desc)
	}
	if t.Passthrough {
		passthroughHelp(u, t, name)
		return
	}
	if len(t.Args) == 0 {
		u.Dim("\n  takes no arguments")
		return
	}

	rows := make([][2]string, 0, len(t.Args))
	for _, a := range t.Args {
		kind := a.Type
		if kind == "" {
			kind = "string"
		}
		// Whether a parameter is optional follows from the declaration rather than
		// from a marker: a default anywhere in scope makes it optional. The task's
		// own vars are not enough — this project defaults CONFIG at the FILE level,
		// so reading only t.Vars called it required while its description says
		// otherwise.
		req := "required"
		// A flag is never required — its absence IS its value — so saying so
		// here would describe a check that does not exist.
		if hasDefault(t, a.Name) || a.IsBool() {
			req = "optional"
		}
		desc := a.Desc
		if desc == "" {
			desc = "(no description)"
		}
		label := a.Name
		if a.Short != "" {
			label += " (-" + a.Short + ")"
		}
		rows = append(rows, [2]string{label, fmt.Sprintf("%s, %s — %s", kind, req, desc)})
	}
	u.Raw("\n")
	u.Dim("  arguments:")
	u.Detail(rows)

	first := t.Args[0]
	// A bool is complete on its own, so showing it as `--flag <value>` taught the
	// one spelling that is now an error; and the flag form is hyphenated, which is
	// what a caller types even though the declaration cannot be.
	positional := fmt.Sprintf("chore %s <%s>", name, first.Name)
	flag := fmt.Sprintf("chore %s --%s <value>", name, flagSpelling(first.Name))
	if first.IsBool() {
		positional = fmt.Sprintf("chore %s <true|false>", name)
		flag = fmt.Sprintf("chore %s --%s", name, flagSpelling(first.Name))
	}
	forms := [][2]string{
		{"positional", positional},
		{"flag", flag},
	}
	if first.Short != "" {
		short := fmt.Sprintf("chore %s -%s <value>", name, first.Short)
		if first.IsBool() {
			short = fmt.Sprintf("chore %s -%s", name, first.Short)
		}
		forms = append(forms, [2]string{"short flag", short})
	}
	forms = append(forms,
		[2]string{"variable", fmt.Sprintf("chore %s %s=<value>", name, strings.ToUpper(first.Name))},
		[2]string{"passthrough", fmt.Sprintf("chore %s -- <words for {{.CLI_ARGS}}>", name)},
	)
	u.Raw("\n")
	u.Dim("  called as:")
	u.Detail(forms)
}

// passthroughHelp describes a `passthrough:` task. The other help would teach
// --param and NAME=value forms this task does not read, so it has its own: the
// parameters it fills positionally, then the words it hands on.
func passthroughHelp(u *ui.UI, t *chorefile.Task, name string) {
	usage := "chore " + name
	if len(t.Args) > 0 {
		rows := make([][2]string, 0, len(t.Args))
		for _, a := range t.Args {
			desc := a.Desc
			if desc == "" {
				desc = "(no description)"
			}
			usage += " <" + a.Name + ">"
			rows = append(rows, [2]string{a.Name, "positional — " + desc})
		}
		u.Raw("\n")
		u.Dim("  arguments:")
		u.Detail(rows)
	}
	u.Raw("\n")
	u.Dim("  passes every further word to {{.CLI_ARGS}} as typed, --help included")
	u.Raw("\n")
	u.Dim("  called as:")
	u.Detail([][2]string{{"passthrough", usage + " <words for {{.CLI_ARGS}}>"}})
}

// manualHelp answers `chore help [topic]`: the topic list, or one page.
//
// The page is printed as it was written — markdown, unstyled. Rendering it would
// mean a markdown engine in a task runner, and the text is already readable as
// source; that is the property markdown has and the reason it is what the blocks
// are written in.
func manualHelp(out, errUI *ui.UI, words []string) int {
	topics := manual.All()
	if len(topics) == 0 {
		errUI.Errorf("this build carries no manual")
		return 1
	}

	if len(words) == 0 {
		var groups []ui.Group
		var entries []ui.Task
		for _, t := range topics {
			entries = append(entries, ui.Task{Name: t.Name, Desc: t.Summary})
		}
		groups = append(groups, ui.Group{Name: "topics", Tasks: entries})
		out.ListUnder("manual", groups)
		out.Raw("\nread one with: chore help <topic>\n")
		return 0
	}

	name := words[0]
	t, ok := manual.Lookup(name)
	if !ok {
		near := manual.Suggest(name)
		switch {
		case len(near) == 1:
			errUI.Errorf("no manual topic %q (did you mean: %s?)", name, near[0])
		case len(near) > 1:
			errUI.Errorf("no manual topic %q (did you mean: %s?)", name, strings.Join(near, ", "))
		default:
			var all []string
			for _, x := range topics {
				all = append(all, x.Name)
			}
			errUI.Errorf("no manual topic %q — try: %s", name, strings.Join(all, ", "))
		}
		return 1
	}
	out.Raw(t.Body + "\n")
	// Where the text came from, on stderr so it never lands in a pipe. A reader
	// who thinks a page is wrong needs the code that page was extracted from, and
	// the whole point of the format is that they are the same edit.
	if len(t.Sources) > 0 {
		errUI.Dim("\nfrom %s\n", strings.Join(t.Sources, ", "))
	}
	return 0
}

// projectDefines reports whether the project in reach defines a task by this
// name, so a built-in word never shadows one someone wrote.
//
// Best-effort on purpose: any failure to find or load a taskfile answers "no",
// because the caller's fallback is a built-in that needs no project at all.
func projectDefines(name, file string) bool {
	path, err := findTaskfile(file)
	if err != nil {
		return false
	}
	p, err := loader.Load(path)
	if err != nil {
		return false
	}
	_, ok := p.Tasks[name]
	return ok
}

// cacheDir is where `cache:` keeps its replays: $XDG_CACHE_HOME when it is an
// absolute path, as the XDG base directory specification requires, otherwise
// $HOME/.cache. Not os.UserCacheDir, which answers ~/Library/Caches on macOS:
// one rule on every platform, so whoever needs to find or clear the cache can.
// Empty when neither is known, and then no task is replayed.
func cacheDir() string {
	if d := os.Getenv("XDG_CACHE_HOME"); filepath.IsAbs(d) {
		return d
	}
	if h := os.Getenv("HOME"); h != "" {
		return filepath.Join(h, ".cache")
	}
	return ""
}

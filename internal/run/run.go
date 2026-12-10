// Package run schedules and executes tasks.
//
// The variable scope is assembled once per invocation, in the order the spec
// documents, with positional arguments at the top — which is the difference
// that motivated this program. Task resolves `dotenv:` while parsing its
// Taskfile, before command-line variables exist, so a config could only be
// selected by an environment variable set before the command.
package run

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/fingerprint"
	"github.com/antimatter-studios/chore/internal/global"
	"github.com/antimatter-studios/chore/internal/shell"
	"github.com/antimatter-studios/chore/internal/tmpl"
)

// Runner executes tasks from a loaded project.
type Runner struct {
	Project *chorefile.Project
	// Out and Err must tolerate concurrent writes. Concurrent `deps:` each stream
	// from their own script, and a `timeout:` reports from the timer that fired
	// it. os.Stderr is fine; a plain bytes.Buffer is not, and it LOSES writes
	// rather than complaining about them — two goroutines appending from a stale
	// length, last one wins — so a test that wraps one in a mutex is not being
	// fussy.
	Out io.Writer
	Err io.Writer

	DryRun  bool
	Force   bool
	Verbose bool
	// NoLifecycle turns off the file's `lifecycle:` hooks for this run (--no-lifecycle).
	NoLifecycle bool
	// Yes answers every `confirm:` in advance (--yes, or CHORE_YES). It is the
	// ONLY thing that does: with no terminal and no Yes, a task that asks is
	// refused rather than assumed to be approved. See confirm.go.
	Yes     bool
	CLIArgs []string // everything after `--`, word by word

	// Stdin is what an `interactive: true` task reads from. Defaulted to
	// os.Stdin by New; a test supplies its own.
	Stdin io.Reader

	// ChoreExe and ChoreVersion describe the binary actually running, published
	// to tasks as {{.CHORE_EXE}} and {{.CHORE_VERSION}}.
	//
	// Not {{.CHORE}}: that name is already the ENV var set to 1 so a Taskfile can
	// tell this runner from go-task.
	//
	// A task that has to invoke chore — a launchd plist needing an absolute
	// ProgramArguments path, a wrapper, a self-check — otherwise resolves the word
	// `chore` through PATH, which answers "the one I would get if I typed it",
	// not "the one running me". Those differ exactly when it matters: a file whose
	// env: pins PATH, or a dev binary run from a checkout, silently writes the
	// installed copy into the plist instead of itself.
	ChoreExe     string
	ChoreVersion string

	// CLIVars are the NAME=value pairs typed on the command line.
	//
	// They are global to the RUN, not to the task named, and they outrank anything
	// written in the file. What you typed is what you meant: `chore down
	// CONFIG=mail1` has to reach the `- task: postgres:down` that `down` calls, or
	// the child renders `mailref-{{.CONFIG}}-postgres` as "mailref--postgres",
	// matches no container, and reports success having stopped nothing. That is the
	// exact class of silent-wrong-target failure this program exists to remove.
	//
	// The one thing above them is vars a parent passes EXPLICITLY to a child
	// (`- task: x` with `vars:`), because a file that names a value for one step is
	// describing that step, not taking a guess: e2e brings up two reference servers
	// by passing each its own name, and a global must not collapse them into one.
	CLIVars map[string]string

	// once tracks `run: once` tasks by name plus rendered variables, so the same
	// task invoked with different arguments still runs twice.
	onceMu sync.Mutex
	once   map[string]*onceEntry

	// warned tracks dotenv files already reported missing, so a run of 20 tasks
	// that share a config does not print the same line 20 times.
	warnMu sync.Mutex
	warned map[string]bool

	// Dialer travels a task's `route:`. The zero value uses $SSH_AUTH_SOCK and
	// ~/.ssh/known_hosts; a test points it at its own agent and server.
	Dialer global.Dialer

	// preds holds each route predicate's answer for this run. See ask.
	predMu sync.Mutex
	preds  map[string]*predicate

	checkMu sync.Mutex
	checks  map[string]*checkEntry

	// answers holds each `confirm:` answer for this run, by task and rendered
	// question, so a confirm on a shared dependency is asked once. The mutex is
	// held for the whole exchange, not just the map: there is one keyboard, and
	// two concurrent deps must not ask at the same time.
	askMu   sync.Mutex
	answers map[string]bool

	// exported is what `exports:` tasks have set so far. See applyExports.
	exportMu sync.Mutex
	exported map[string]string

	// CacheDir is the user's cache directory, under which `cache:` keeps its
	// entries (chore/cache/). Empty means there is nowhere to keep one, and a
	// task that declares a cache simply runs. See cache.go.
	CacheDir string
	// Now is the clock `cache:` reads; nil is time.Now. A test moves its own.
	Now func() time.Time
}

// New returns a Runner writing to out and errOut.
func New(p *chorefile.Project, out, errOut io.Writer) *Runner {
	return &Runner{
		Project: p,
		Out:     out,
		Err:     errOut,
		Stdin:   os.Stdin,
		once:    map[string]*onceEntry{},
		warned:  map[string]bool{},
	}
}

// Invoke is the top-level entry for the one task named on the command line. It
// runs the file's lifecycle hooks around that task — before_all before it,
// after_all/on_error after — then defers to Run for the task itself. Sub-tasks
// (deps and `- task:` steps) go through Run directly and are NOT re-wrapped, so
// the hooks fire exactly once per `chore` invocation.
//
// Backward compatible: with no `lifecycle:` block (or --no-lifecycle) this is
// just Run.
func (r *Runner) Invoke(ctx context.Context, name string, args []string, callVars map[string]string) (err error) {
	// `internal: true` means "callable, but not by a person": a helper factored out
	// of two tasks is part of their implementation, not part of the command
	// surface. Hiding it from --list said that and did not enforce it, so the
	// promise was documentation. Refusing it HERE and not in Run is the whole
	// distinction — Invoke is the command line's entry point and has exactly one
	// caller, while deps: and `- task:` steps go through Run, which is untouched.
	//
	// Refused before before_all, because a run that will not happen should not run
	// a setup gate for it.
	// EXCEPT when chore is the caller. CHORE=1 is exported to every task script
	// (see shell()), so a nested `{{.CHORE_EXE}} _helper` reaching this point is
	// chore calling itself from inside a run — which is the documented way to
	// capture a helper's VALUE, since a `- task:` step returns nothing. Refusing
	// it would have broken the one pattern that makes an internal helper useful
	// for anything but side effects. The rule is "callable by chore, not by a
	// person", and this is chore.
	if t, ok := r.Project.Tasks[name]; ok && t.Internal && os.Getenv("CHORE") == "" {
		return fmt.Errorf("%s is internal: a task can call it with deps:, `- task:`, or `{{.CHORE_EXE}} %s` — but it cannot be run from the command line", name, name)
	}

	lc := r.lifecycle()
	if lc == nil {
		return r.Run(ctx, name, args, callVars)
	}

	// One defer, not two, because the order matters and defers run LIFO: the
	// outcome hook fires FIRST and after_all LAST, so they cannot be two
	// independent traps. `entered` is what keeps after_all off a run that
	// before_all gated — there is nothing to tear down — while still letting
	// on_failure_all see that gate's failure.
	entered := false
	defer func() {
		if err != nil {
			r.runHookBestEffort(ctx, "on_failure_all", lc.OnFailure, name, nil)
		} else {
			r.runHookBestEffort(ctx, "on_success_all", lc.OnSuccess, name, nil)
		}
		if entered {
			r.runHookBestEffort(ctx, "after_all", lc.AfterAll, name, exitVars(err))
		}
	}()

	if e := r.runHook(ctx, "before_all", lc.BeforeAll, name, nil); e != nil {
		// A setup gate that did not pass stops the run — the task never starts and
		// there is nothing for after_all to tear down.
		err = fmt.Errorf("before_all: %w", e)
		return err
	}
	entered = true

	err = r.Run(ctx, name, args, callVars)
	return err
}

// exitVars is the variable a finishing hook needs and no other hook does: the
// status of the thing it is finishing. "0" for success, the script's own code
// otherwise, so `[ "$EXIT_CODE" = 0 ]` and {{if eq .EXIT_CODE "0"}} both read it.
//
// Only `after` and `after_all` get it. on_success/on_failure already know the
// outcome by virtue of having been chosen, and before_all runs when there is no
// outcome yet — publishing a meaningless 0 there would invite a hook to branch
// on it.
func exitVars(err error) map[string]string {
	return map[string]string{"EXIT_CODE": strconv.Itoa(shell.ExitCode(err))}
}

// lifecycle returns the file's lifecycle hooks, or nil when there are none or the
// run opted out with --no-lifecycle.
func (r *Runner) lifecycle() *chorefile.Lifecycle {
	if r.NoLifecycle || r.Project == nil || r.Project.Root == nil {
		return nil
	}
	return r.Project.Root.Lifecycle
}

// runHook runs one lifecycle hook — a list of steps (shell lines or `- task:`
// calls) — as if it were a tiny internal task of the root file. trigger is the
// name of the invoked task, exposed to the hook as {{.TASK}}. An empty hook is a
// no-op. A step failure is returned so before_all can gate the run.
func (r *Runner) runHook(ctx context.Context, hook string, cmds chorefile.Cmds, trigger string, extra map[string]string) error {
	if len(cmds) == 0 {
		return nil
	}
	t := &chorefile.Task{
		Name:     "lifecycle:" + hook,
		Cmds:     cmds,
		Internal: true,
		File:     r.Project.Root,
	}
	// {{.TASK}} in a hook is the task the run is about, not the synthetic hook task,
	// so callers can log or branch on it. CLIVars ride along like any other run.
	cv := map[string]string{"TASK": trigger}
	for k, v := range r.CLIVars {
		if k != "TASK" {
			cv[k] = v
		}
	}
	// extra is the hook's own context — {{.EXIT_CODE}} for after_all — and outranks
	// a CLI variable of the same name, because it describes this run's outcome
	// rather than an input to it.
	maps.Copy(cv, extra)
	scope, err := r.scope(ctx, t, nil, cv, trigger)
	if err != nil {
		return fmt.Errorf("lifecycle %s: %w", hook, err)
	}
	if err := r.execute(ctx, t, scope); err != nil {
		return fmt.Errorf("lifecycle %s: %w", hook, err)
	}
	return nil
}

// runHookBestEffort runs a teardown/notify hook whose own failure must not mask
// the run's outcome; it only reports the failure.
func (r *Runner) runHookBestEffort(ctx context.Context, hook string, cmds chorefile.Cmds, trigger string, extra map[string]string) {
	// after_all and the outcome hooks are teardown, so they run on the way out of
	// an INTERRUPTED run too — the same reason deferred steps get a grace context.
	ctx, done := cleanupContext(ctx)
	defer done()
	if err := r.runHook(ctx, hook, cmds, trigger, extra); err != nil {
		fmt.Fprintf(r.errorOutput(ctx), "chore: %v\n", err)
	}
}

// Run executes a task by name. args are its positional parameters; callVars are
// variables supplied by a `- task:` reference or a dependency.
func (r *Runner) Run(ctx context.Context, name string, args []string, callVars map[string]string) error {
	t, ok := r.Project.Tasks[name]
	if !ok {
		return fmt.Errorf("no task %q%s", name, r.suggest(name))
	}

	if checkStack(ctx)[t.Name] {
		return fmt.Errorf("precondition cycle through task %q", name)
	}

	// Before anything reads them: a value handed over by a caller must answer to
	// the same spellings as one typed at a prompt. See foldCallVars.
	callVars, err := foldCallVars(t, callVars)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	scope, err := r.scope(ctx, t, args, callVars, name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	if skip, why := skipPlatform(t); skip {
		if r.Verbose {
			fmt.Fprintf(r.output(ctx), "  skipping %s (%s)\n", name, why)
		}
		return nil
	}
	if err := checkArgs(t, args, callVars, scope); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := checkRequires(t, scope); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	// `run: once` is keyed on the rendered variables, not just the name: two
	// invocations with different arguments are different work.
	//
	// The hooks go INSIDE the Once with the body, not around it: they are part of
	// one run of the task, and a task that runs once has its hooks fire once.
	if t.RunOnce() {
		e := r.onceEntry(onceKey(name, scope))
		e.once.Do(func() { e.err = r.runTask(ctx, t, scope) })
		return e.err
	}
	return r.runTask(ctx, t, scope)
}

// hooksOffKey marks a context as being inside a subtree whose hooks a coordinator
// has switched off with `child_hooks: false`.
type hooksOffKey struct{}

// suppressChildHooks returns a context in which no task's hooks run. It is only
// ever set, never cleared: a task inside a suppressed subtree cannot opt itself
// back in, because the guarantee is written at the coordinator and has to be
// readable there.
func suppressChildHooks(ctx context.Context) context.Context {
	return context.WithValue(ctx, hooksOffKey{}, true)
}

func childHooksSuppressed(ctx context.Context) bool {
	on, _ := ctx.Value(hooksOffKey{}).(bool)
	return on
}

// runTask checks eligibility, then runs one task with its own lifecycle hooks:
//
//	preconditions → before → up-to-date → deps → confirm → cmds → deferred steps → on_success|on_failure → after
//
// deps and the deferred steps are inside execute; what this adds is the four
// hooks. `before` gates, exactly as before_all does at the run level. The other
// three are best-effort and cannot change the task's status.
//
// Hooks sit OUTSIDE execute's up-to-date check on purpose: a hook is not the
// task's prerequisite, so — like before_all, and unlike a `deps:` entry — it runs
// even when the task itself is skipped as up to date. That is the whole reason
// `before` is not a slower spelling of `deps:`.
//
// `timeout:` is armed here too, around the same span. It is NOT a hook, so
// neither --no-lifecycle nor `child_hooks: false` touches it: those silence
// advice, and a safety net is not advice — the same rule that keeps `defer:`
// running inside a suppressed subtree.
func (r *Runner) runTask(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope) error {
	// A replay stands in for the whole of the task — its gate, hooks, deps and
	// commands — so it is decided before any of them. See cache.go.
	if t.Cache > 0 {
		return r.cached(ctx, t, scope)
	}
	return r.runTaskBody(ctx, t, scope)
}

// runTaskBody is runTask without the replay: the task actually run.
func (r *Runner) runTaskBody(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope) error {
	// The gate before anything else, including `before:`. A gate that compiles
	// something is part of the heavy work the group is protecting, and a task that
	// took the lock only for its body would run half of itself alongside the very
	// thing it was told to wait for. See concurrency.go.
	ctx, release, err := r.hold(ctx, t.Concurrency, t.Name)
	if err != nil {
		return err
	}
	defer release()

	// Whether THIS task's hooks run was settled by an ancestor. Whether its
	// children's do is settled here, and only ever downwards.
	run := t.HasHooks() && !r.NoLifecycle && !childHooksSuppressed(ctx)
	inner := ctx
	if t.SuppressesChildHooks() {
		inner = suppressChildHooks(ctx)
	}
	if !run && t.Timeout <= 0 && len(t.Preconditions) == 0 {
		return r.execute(inner, t, scope)
	}

	dir, err := r.taskDir(t, scope)
	if err != nil {
		return fmt.Errorf("%s: %w", t.Name, err)
	}

	// The clock starts before the gate, not after it: a `before:` that hangs is a
	// task that never starts and never ends, which is the case this is for.
	inner, deadline := r.arm(inner, t, scope, dir)
	defer func() {
		deadline.disarm()
		deadline.release()
	}()

	if err := r.preconditions(inner, t, scope, dir); err != nil {
		err = deadline.explain(err)
		deadline.disarm()
		deadline.settle()
		return err
	}

	var runErr error
	if run {
		runErr = r.taskHook(inner, t, scope, dir, "before", t.Before, nil)
	}
	if runErr == nil {
		runErr = r.execute(inner, t, scope)
	}
	// Whatever the body reported, a task whose budget ran out failed for that
	// reason — see deadline.explain. Decided before the outcome hooks, so
	// on_failure fires for a timeout and {{.EXIT_CODE}} in `after` reads 124.
	runErr = deadline.explain(runErr)
	// And the budget is over: the hooks below are the finishing steps, and killing
	// those is not what a deadline is for.
	deadline.disarm()
	// A deadline that fired is still working when the body returns — the handler,
	// the kill, the escalation behind it. Wait for it here, so the run neither
	// reports the task over while chore is still killing it nor prints a line
	// about it after moving on to the next thing.
	deadline.settle()

	if !run {
		return runErr
	}

	// A failed gate is still an outcome, so the outcome hooks fire for it — the
	// same rule the run level already follows, where on_failure_all catches a
	// before_all failure.
	if runErr != nil {
		r.taskHookBestEffort(inner, t, scope, dir, "on_failure", t.OnFailure, nil)
	} else {
		r.taskHookBestEffort(inner, t, scope, dir, "on_success", t.OnSuccess, nil)
	}
	// after runs IN ADDITION to the outcome hook, never instead of it, and is the
	// one that is told which outcome it was.
	r.taskHookBestEffort(inner, t, scope, dir, "after", t.After, exitVars(runErr))
	return runErr
}

// taskHook runs one per-task hook's steps in the TASK's own scope — its
// variables, its parameters, its directory — which is the difference from a
// file-level hook and the reason `after: echo done {{.NAME}}` reads the argument
// the task was called with.
func (r *Runner) taskHook(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope, dir, hook string, cmds chorefile.Cmds, extra map[string]string) error {
	if len(cmds) == 0 {
		return nil
	}
	s := scope
	if len(extra) > 0 {
		s = scope.Push(extra)
	}
	// The shell is built from the pushed scope so {{.EXIT_CODE}} and $EXIT_CODE
	// are the same value; r.shell exports every scope name that can be one.
	sh := r.shell(ctx, dir, s)
	sh.Interactive, sh.In = t.Interactive, r.Stdin
	if hook == hookOnTimeout {
		// on_timeout is the one hook that runs while the body is STILL RUNNING —
		// that is the whole point of it, since the process group it is handed has
		// to be alive. So it does not get the task's terminal even on an
		// `interactive: true` task: two processes reading one stdin is a fight over
		// the keystrokes, and a net that fires without being asked has no business
		// prompting anybody anyway.
		sh.Interactive, sh.In = false, nil
	}
	for i, c := range cmds {
		if err := r.command(ctx, t, s, sh, nil, c); err != nil {
			if c.IgnoreError {
				fmt.Fprintf(r.errorOutput(ctx), "task: %s: %s step %d failed, ignored: %v\n", t.Name, hook, i+1, err)
				continue
			}
			return fmt.Errorf("%s: %s failed: %w", t.Name, hook, err)
		}
	}
	return nil
}

// taskHookBestEffort runs a hook whose failure must not mask the task's outcome.
// It reports the failure and returns nothing — on_failure in particular is where
// someone will reach to swallow a failure, and it cannot.
func (r *Runner) taskHookBestEffort(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope, dir, hook string, cmds chorefile.Cmds, extra map[string]string) {
	if len(cmds) == 0 {
		return
	}
	// Teardown outlives an interrupt, the same as a deferred step.
	ctx, done := cleanupContext(ctx)
	defer done()
	if err := r.taskHook(ctx, t, scope, dir, hook, cmds, extra); err != nil {
		fmt.Fprintf(r.errorOutput(ctx), "task: %v\n", err)
	}
}

func (r *Runner) execute(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope) error {
	dir, err := r.taskDir(t, scope)
	if err != nil {
		return fmt.Errorf("%s: %w", t.Name, err)
	}
	sh := r.shell(ctx, dir, scope)
	// The flag belongs to the task, so it covers every command the task runs.
	// Capture ignores it, so the up-to-date check below cannot eat a keystroke.
	sh.Interactive, sh.In = t.Interactive, r.Stdin

	// The deadline THIS task armed, if it armed one, and never an ancestor's: a
	// sub-task reaching the end of its work is not the coordinator reaching the
	// end of a budget, so it must not stop that clock or answer for it.
	own := deadlineFrom(ctx)
	if own != nil && own.task != t {
		own = nil
	}

	if !r.Force {
		up, err := fingerprint.UpToDate(ctx, t, scope, sh, dir, r.fingerprintDir())
		if err != nil {
			return fmt.Errorf("%s: up-to-date check: %w", t.Name, err)
		}
		if up {
			if !r.silent(t) {
				fmt.Fprintf(r.output(ctx), "task: %s is up to date\n", t.Name)
			}
			// Nothing ran, so there is nothing left to time out.
			own.disarm()
			return nil
		}
	}

	if err := r.deps(ctx, t, scope); err != nil {
		own.disarm()
		return own.explain(err)
	}
	// The shell was built before the deps ran, and one of them may have been an
	// `exports:` task — the unlock whose SSH_AUTH_SOCK this task exists to use.
	sh.Env = append(sh.Env, r.exportedEnv()...)

	// The last thing before the work, where preconditions were the first: every
	// check has passed, every dependency is built, and a task that was up to date
	// returned above without asking. See confirm.go.
	if err := r.confirm(ctx, t, scope, dir); err != nil {
		own.disarm()
		return own.explain(err)
	}

	// Where the body runs. A `route:` puts every step at the far end of one
	// connection; `forward:` makes the body a tunnel; `with_route:` hands a
	// route's details to steps that stay here. --dry prints the route and resolves
	// nothing, since resolving can mean running a predicate.
	var rem *remote
	switch {
	case r.DryRun && (t.Route != "" || t.WithRoute != ""):
		r.dryRoute(t, scope)
		if t.Forward != nil {
			own.disarm()
			return nil
		}
	case t.Forward != nil:
		err := r.forward(ctx, t, scope)
		own.disarm()
		return own.explain(err)
	case t.Route != "":
		var err error
		if rem, err = r.connect(ctx, t, scope); err != nil {
			own.disarm()
			return own.explain(err)
		}
		defer rem.client.Close()
	case t.WithRoute != "":
		resolved, err := r.resolveRoute(ctx, t.File, t.WithRoute, scope)
		if err != nil {
			own.disarm()
			return own.explain(fmt.Errorf("%s: %w", t.Name, err))
		}
		if resolved.Why != "" && r.Verbose {
			fmt.Fprintf(r.errorOutput(ctx), "chore: route %s -> %s [%s]\n", t.WithRoute, resolved.Name, resolved.Why)
		}
		sh.Env = append(slices.Clone(sh.Env), resolved.Env()...)
	}
	// With `exports:` the stdout is the point, so it is captured rather than
	// shown. stderr still streams: that is where such tools put the messages a
	// person is meant to read.
	var captured strings.Builder
	if t.Exports && !r.DryRun {
		sh.Out = &captured
	}

	// Deferred steps run when the task finishes, in reverse order, whether or not
	// it succeeded — which is the only reason a task can promise to tear down
	// what it brought up.
	var deferred []chorefile.Cmd
	var runErr error

	for i, c := range t.Cmds {
		if c.Defer {
			deferred = append(deferred, c)
			continue
		}
		if err := r.command(ctx, t, scope, sh, rem, c); err != nil {
			if c.IgnoreError || t.IgnoreError {
				fmt.Fprintf(r.errorOutput(ctx), "task: %s: cmd %d failed, ignored: %v\n", t.Name, i+1, err)
				continue
			}
			runErr = err
			break
		}
	}

	// The body is over, so the budget is: everything below is teardown, and a
	// deadline that killed the teardown it had just triggered would leave exactly
	// the resource behind that it fired to reclaim.
	own.disarm()

	// Teardown outlives an interrupt. Once the run's context is cancelled,
	// exec.CommandContext refuses to START a process, so passing ctx straight
	// through would silently skip every deferred step at the one moment they
	// matter most: Ctrl-C on a task that brought a topology up. The grace budget
	// is bounded so a hung teardown cannot wedge the tool — and a second Ctrl-C
	// is not caught at all, so there is always a way out.
	// Through the deadline, which is what keeps a FIRED timeout from cancelling
	// the teardown it fired to trigger — see deadline.cleanupContext. Without a
	// deadline it is the plain cleanupContext above.
	cleanupCtx, endCleanup := own.cleanupContext(ctx)
	defer endCleanup()

	for i := len(deferred) - 1; i >= 0; i-- {
		// A deferred step runs even after a failure, and its own failure must not
		// hide why the task failed in the first place.
		if err := r.command(cleanupCtx, t, scope, sh, rem, deferred[i]); err != nil {
			fmt.Fprintf(r.errorOutput(ctx), "task: %s: deferred step failed: %v\n", t.Name, err)
			if runErr == nil {
				runErr = err
			}
		}
	}
	// A killed task reports the timeout rather than the cancellation it saw, and a
	// task whose every step declared `ignore_error` reports it rather than nothing
	// at all. Before the fingerprint below, because recording work as done is the
	// one thing a task that was cut short must not do.
	runErr = own.explain(runErr)
	if runErr != nil {
		return runErr
	}
	if t.Exports && !r.DryRun {
		r.applyExports(captured.String())
	}

	if len(t.Sources) > 0 || len(t.Generates) > 0 {
		// SaveWith, with the SAME scope UpToDate was given. Saving without a
		// renderer hashes `sources: ['src/*.{{.EXT}}']` verbatim, which matches
		// nothing, so the recorded digest is the digest of the empty set — and it
		// can never equal the digest of the rendered set the check computes. The
		// task rebuilds on every invocation for ever and reports nothing; two
		// tasks with different templated patterns even store the same hash,
		// because both hashed nothing. `generates:` fails the same way, and
		// worse: the raw pattern matches no file, so the recorded output list is
		// EMPTY and the "every file the last run produced must still exist" check
		// passes vacuously.
		if err := fingerprint.SaveWith(t, scope, dir, r.fingerprintDir()); err != nil {
			return fmt.Errorf("%s: recording fingerprint: %w", t.Name, err)
		}
	}
	return nil
}

// chore:manual hooks
// order: 20
//
// ## `defer:` — the positional one
//
// `defer:` is a STEP inside `cmds:`, not a field, and that is the point: where
// you put it is information.
//
// ```yaml
// cmds:
//   - docker compose up -d
//   - defer: docker compose down     # only registers if `up` was reached
//   - ./run-tests.sh
// ```
//
// If `up` fails the `defer:` is never reached, so `down` never registers and
// never runs — correct, because nothing came up. An unconditional `after:` field
// would tear down a topology that never existed. Move the `defer:` above the
// `up` and it runs unconditionally; that choice is what the position is for.
//
// ```
// defer registered BEFORE a failing step   -> it RUNS
// defer registered AFTER  a failing step   -> it does NOT run, and never registered
// ```
//
// Defers accumulate as a LIFO stack — `D1 D2 D3` unwinds `D3 D2 D1` — and one
// that fails does not stop the others, because a cleanup stack that stopped at
// the first failure would leak everything registered beneath it.
//
// Three things `defer:` does not do:
//
// - **It does not run for a task that was up to date.** Nothing was entered, so
//   nothing registered. Hooks DO still run in that case; the asymmetry is
//   deliberate.
// - **It does not see the script's shell.** A deferred step runs in a fresh
//   process, so it reads chore's variables and none of the script's.
// - **It does not cover a task that HANGS — unless that task has a `timeout:`.**
//   Registration is positional, so a task stuck on a step reaches nothing below
//   it, and with no deadline nothing unwinds at all. A `timeout:` turns the hang
//   into an ending, and the deferred steps then run like any other ending. Worth
//   saying because the reasonable guess is the other way: a field test written
//   against a hung VM predicted its `defer:` would be lost and it was not. See
//   `chore help timeouts`.
//
// A failing `defer:` FAILS an otherwise-green task, with the defer's own status.
// A failing best-effort hook only prints. That difference is deliberate: a
// teardown that did not happen is a resource left behind.

// cleanupGrace bounds teardown that runs after the run's context is already
// cancelled. Long enough for a `docker rm` or an `rm -f`, short enough that a
// wedged teardown is not the thing keeping someone at the terminal.
const cleanupGrace = 15 * time.Second

// cleanupContext returns a context fit for teardown. While the run is healthy it
// is the run's own context, so nothing changes. Once that context is cancelled —
// an interrupt, or a deadline — it is a FRESH one with a bounded budget, because
// teardown issued on a cancelled context never starts.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), cleanupGrace)
}

// deps runs a task's dependencies concurrently. The first failure cancels the
// rest, and its error is what the task reports.
func (r *Runner) deps(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope) error {
	if len(t.Deps) == 0 {
		return nil
	}
	g, gctx := errgroup.WithContext(ctx)
	for _, d := range t.Deps {
		d := d
		g.Go(func() error {
			name, err := scope.Render(d.Task)
			if err != nil {
				return fmt.Errorf("%s: dep name: %w", t.Name, err)
			}
			name = chorefile.Reference(t.File, name)
			vars, err := scope.Resolve(gctx, d.Vars, r.shell(gctx, r.Project.RootDir, scope))
			if err != nil {
				return fmt.Errorf("%s: dep %s vars: %w", t.Name, name, err)
			}
			return r.Run(gctx, name, nil, vars)
		})
	}
	return g.Wait()
}

// command runs one step: a call to another task, or a script — here, or at the
// far end of rem when the task has a `route:`.
func (r *Runner) command(ctx context.Context, t *chorefile.Task, scope *tmpl.Scope, sh shell.Shell, rem *remote, c chorefile.Cmd) error {
	if c.For != nil {
		return r.loop(ctx, t, scope, sh, rem, c)
	}
	if c.Task != "" {
		name, err := scope.Render(c.Task)
		if err != nil {
			return fmt.Errorf("%s: cmd task name: %w", t.Name, err)
		}
		name = chorefile.Reference(t.File, name)
		vars, err := scope.Resolve(ctx, c.Vars, sh)
		if err != nil {
			return fmt.Errorf("%s: cmd task %s vars: %w", t.Name, name, err)
		}
		return r.Run(ctx, name, nil, vars)
	}

	var script string
	var err error
	if len(c.Argv) > 0 {
		script, err = renderArgv(t, scope, c.Argv)
	} else if script, err = scope.Render(c.Cmd); err != nil {
		err = fmt.Errorf("%s: rendering cmd: %w", t.Name, err)
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(script) == "" {
		return nil
	}

	// --dry prints the command INSTEAD of running it, which is the whole point of
	// the flag and is unaffected by everything below.
	if r.DryRun {
		fmt.Fprintf(r.output(ctx), "%s\n", script)
		return nil
	}
	// Nothing is echoed unless somebody asked. A task's script is written for the
	// shell, not for a reader: a `case` dispatcher, or a pipeline with a saved
	// status and a `|| true` in the middle of it, is several lines of noise
	// printed AHEAD of the work — so it cannot be skipped past, and it buries the
	// output that was actually wanted. Measured on a `chore test collisions` that
	// printed a six-line dispatcher and a compound one-liner before vitest said
	// anything at all.
	//
	// `--verbose` prints them, and so does `verbose:` on the task or its file —
	// see echoes for the order those settle in.
	echoed := r.echoes(t, c)
	if echoed {
		fmt.Fprintf(r.output(ctx), "%s\n", script)
	}
	if rem != nil {
		err = rem.run(ctx, script, sh.Out, sh.Err)
	} else {
		err = sh.Run(ctx, script)
	}
	if err != nil {
		// Name the step that failed, since it was not printed on the way in. This
		// is the one thing echoing everything bought, and the only part worth
		// keeping: a five-step task otherwise reports a status and leaves the
		// reader to work out which line produced it.
		//
		// Not for a failure that is about to be ignored — `ignore_error` says the
		// step is allowed to fail, and the caller already reports that in one
		// line. Printing the script there would put the noise back for the steps
		// least likely to deserve it.
		if !echoed && !c.Silent && !c.IgnoreError && !t.IgnoreError && !answering(ctx) {
			fmt.Fprintf(r.errorOutput(ctx), "chore: %s: failing step:\n%s\n", t.Name, indentScript(script))
		}
		return fmt.Errorf("%s: %w", t.Name, err)
	}
	return nil
}

// echoes reports whether a command is printed before it runs.
//
// The order is what makes the four knobs answerable in one place, and each step
// of it earns its position:
//
//  1. A command's own `silent: true` wins over everything, `--verbose` included.
//     It is the only setting attached to THIS text, so it is the only one that
//     can mean "this particular line must not reach a screen" — a token on a
//     command line, say. It also keeps the failing-step report off that command,
//     because a secret does not become printable by failing.
//  2. `--verbose` next: the flag belongs to the person at the terminal, and it
//     outranks a `silent:` task, exactly as its help has always said.
//  3. Then the task's own `verbose:`/`silent:`, which is why a loud task can live
//     in a quiet file and the other way round. A task setting both is refused at
//     load, so there is nothing to arbitrate here.
//  4. Then the file's.
//
// Default false, which is the whole point of 0.11.0: a script is written for the
// shell, not for a reader.
func (r *Runner) echoes(t *chorefile.Task, c chorefile.Cmd) bool {
	switch {
	case c.Silent:
		return false
	case r.Verbose:
		return true
	case t.Verbose:
		return true
	case t.Silent:
		return false
	case t.File != nil:
		return t.File.Verbose
	}
	return false
}

// indentScript indents a script so a failure report cannot be mistaken for the
// command's own output, which is the line above it on the same stream.
func indentScript(script string) string {
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "    " + l
	}
	return strings.Join(lines, "\n")
}

// chore:manual variables
// title: Variables
// summary: where a value can come from, and which one wins
// aliases: vars, templates, env
// order: 10
//
// # Variables
//
// Templating is Go `text/template` with `if`/`else`/`range` and two added
// functions, `default` and `quote`. No sprig.
//
// ## Quoting a value for the shell: `quote`
//
// A value spliced into a command is split and interpreted again by the shell
// that runs it, so a space, a quote, a bracket or a `$` in it does not reach the
// program as written. `{{quote .X}}` makes it one single-quoted word that does:
//
// ```yaml
// vars:
//   KEY: 'runners["rest-mail"].token'
// cmds:
//   - echo "reading {{.KEY}}"                 # inside quoted text: no quote
//   - pulumi config get --path {{quote .KEY}} # an argument: quote
// ```
//
// A list variable is quoted item by item, so each item is one word — which is
// what a wrapper wants from CLI_ARGS, itself a list of the words as typed:
//
// ```yaml
// pulumi:
//   passthrough: true
//   cmds: ['pulumi {{quote .CLI_ARGS}}']   # or {{.CLI_ARGS | quote}}
// ```
//
// That item-by-item reading applies when `quote` is given the variable itself.
// Given an expression — `{{quote (print .HOSTS)}}` — it quotes the one string
// the expression produced. An empty list quotes to no words at all; an empty
// string to one empty word, `''`.
//
// ## Precedence, lowest first
//
// ```
// process environment
// dotenv files
// file vars:          (with the include's vars: merged in)
// task vars:
// vars: passed by a caller  (- task: x, or a deps: entry)
// NAME=value typed on the command line
// positional arguments
// ```
//
// Nothing later shadows something earlier, and it is all resolved at ONE point.
// That single evaluation is the fix for go-task's `dotenv:`, which resolves while
// parsing — before command-line variables exist — so `task up CONFIG=x` loads the
// default config's environment and acts on the wrong stack.
//
// The one thing above a command-line variable is a value a parent passes
// EXPLICITLY to a child, because a file naming a value for one step is describing
// that step rather than guessing: a task that brings up two servers by passing
// each its own name must not have both collapsed into one by a global.
//
// ## Six forms
//
// ```yaml
// vars:
//   NAME:     literal
//   SHA:      {sh: git rev-parse HEAD}      # captured from a shell command
//   HOSTS:    [web1, web2]                  # a list
//   PORTS:    {map: {web: 80, db: 5432}}    # a map, kept in written order
//   PROFILES: {json_file: '{{.TASKFILE_DIR}}/../profiles.json'}   # a config file
//   HOMELAB:  {yaml_file: '?{{.TASKFILE_DIR}}/../homelab.yaml'}   # optional
// ```
//
// A list or map is for `for:` to walk — see `chore help loops`. Everywhere
// else it reads as a string: `{{.HOSTS}}` and `$HOSTS` are `web1 web2`, and
// `{{.PORTS}}` is `web=80 db=5432`. That includes `range`: a template cannot
// iterate a list, because all it is ever given is the string.
//
// ## Config files: `json_file:` and `yaml_file:`
//
// Code and config apart: a chore file that is the same on every machine reads
// what differs per machine from a file beside it. chore parses the file itself,
// and the two forms give the same result — the format is never guessed from the
// extension, so a YAML file named in `json_file:` is an error.
//
// - **Templates get the tree.** `{{.PROFILES.work.directory}}`, `{{range
//   .PROFILES.hosts}}`, `{{index .PROFILES "a-key"}}`. Numbers print as they
//   are written (`0.50` stays `0.50`). An object or array printed whole is
//   compact JSON.
// - **A key the file does not have is an error**, naming it — a typo must not
//   render as an empty host. Probe an optional key with `index`, which gives
//   nothing rather than failing: `{{with index .HOMELAB "lan"}}…{{end}}`.
// - **The environment gets compact JSON**, in the file's own order:
//   `printf '%s' "$PROFILES" | jq …` still works.
// - **`for:` walks the top level**: an object's keys in written order (each value
//   in `{{.ITEM}}`, as text or compact JSON), or an array's items.
// - **A missing file is an error** that names the variable and the path. `?`
//   before the path makes a missing file an empty object instead; a file that
//   exists but does not parse is always an error, `?` or not. The path is a
//   template, and a relative one is taken from the chorefile's directory.
// - The top of the file is an object or an array. Duplicate keys, YAML merge
//   keys (`<<`) and more than one YAML document are refused.
//
// ## Provided by chore
//
// ```
// {{.ROOT_DIR}}          directory of the root taskfile
// {{.TASKFILE_DIR}}      directory of the file this task came from
// {{.USER_WORKING_DIR}}  where the person actually was
// {{.TASK}}              the task's own name
// {{.GROUP}}             the group it lives in: `db:backup` for `db:backup:run`
// {{.ADDRESS}}           its full address, e.g. `db:backup:run`
// {{.INVOKED_AS}}        the spelling the caller typed for it
// {{.CLI_ARGS}}          everything after --
// {{.CHORE_EXE}}         path of the binary running, NOT what PATH answers
// {{.CHORE_VERSION}}     its version
// {{.EXIT_CODE}}         in `after` and `after_all` only
// ```
//
// `CHORE_EXE` matters when a task must invoke chore — a launchd plist needs an
// absolute path. Resolving the word `chore` through PATH answers "the one I would
// get if I typed it", not "the one running me", and those differ exactly when it
// matters: a file whose `env:` pins PATH, or a dev binary run from a checkout.
//
// Every variable whose name can be one is also exported to the script as an
// environment variable, so `$CONFIG` and `{{.CONFIG}}` are the same value.
//
// ## `$VAR` in values chore reads itself
//
// A shell expands `$VAR` in the text it runs. Some values are read by chore and
// never reach a shell, so chore expands `$` there instead, in the task's scope
// (its variables over chore's environment):
//
// ```
// dir:                      the task's directory
// env:                      each value (not a `sh:` one)
// dotenv:                   each path
// sources: / generates:     each glob
// for:                      each item of an inline list
// cmd: [ … ]                each argv word
// routes: hops, forward:    host, user, port, addresses
// ```
//
// Everywhere else `$` is left exactly as written: a `cmd:` string, a
// precondition's `sh:` and `confirm: show:` belong to the shell, which is the
// only thing that knows its environment when it runs; and a `vars:` value is an
// indirection, kept as text so it can feed a shell unchanged.
//
// A value a template inserts is data, never expanded a second time: a secret
// from a dotenv that contains `$`, or an argument somebody typed, arrives as
// written. So `dir: '{{.SRC}}'` with `SRC: '$HOME/src'` is the literal text
// `$HOME/src`; a var meant for a path says `SRC: '{{.HOME}}/src'`.
//
// ```
// {{.VAR}}       empty if unset
// $VAR, ${VAR}   an error if unset; empty if set to ""
// ${VAR:?}       an error if unset OR empty
// ${VAR:?msg}    the same, with msg as the error
// $$             a literal $
// ```
//
// So `dir: $HOME/src` and `env: {PATH: '$PATH:/opt/bin'}` do what they say, and
// `${TOKEN:?put TOKEN in .env}` refuses to run without one. Quoting in the YAML
// makes no difference: `'$X'`, `"$X"` and `$X` are the same string to chore.
// Other shell syntax (`${X:-y}`) is left as written. `$` inside `{{…}}` is the
// template's own.
//
// `{{.PWD}}` and `$PWD` are the environment's `PWD`, which can be stale; for where
// chore was run use `{{.USER_WORKING_DIR}}`, and for a path under the task's
// directory a relative `dir:` is enough.

// scope assembles the variables for one invocation.
//
// invokedAs is the spelling the user typed for this task — the name passed to Run,
// or the task a lifecycle hook fired for. It differs from t.Name when a task is
// reachable by more than one name (a namespaced task, an alias, a group member),
// and is what {{.INVOKED_AS}} reports; {{.TASK}} always stays t.Name.
//
// Lowest priority first: process environment, dotenv, the task's file vars
// (which the loader has already merged its include's vars into), task vars, vars
// passed by the caller, then positional arguments. Nothing later shadows
// something earlier, and it is all resolved here — there is no second, earlier
// evaluation point of the kind that made Task's dotenv see stale values.
func (r *Runner) scope(ctx context.Context, t *chorefile.Task, args []string, callVars map[string]string, invokedAs string) (*tmpl.Scope, error) {
	// chore's own variables are a layer of their own directly above the process
	// environment: the same precedence as writing them into it, but distinct
	// from it, so Scope.Declared — the key `cache:` replays by — sees CLI_ARGS
	// and USER_WORKING_DIR while still ignoring whatever the shell carried.
	// GROUP is the address of the group this task lives in: everything before
	// the task's own name, cut at the LAST ':' so a nested task keeps all of its
	// parent's segments ("db:backup:run" -> "db:backup"). A root task lives in
	// no group, and its GROUP is empty rather than its own name.
	group := ""
	if i := strings.LastIndex(t.Name, ":"); i >= 0 {
		group = t.Name[:i]
	}
	// INVOKED_AS is the spelling the caller typed — a namespaced address, an
	// alias, a group member — while TASK stays the task's canonical name. When
	// nothing was handed in (an internal caller), the two are the same.
	if invokedAs == "" {
		invokedAs = t.Name
	}
	builtins := map[string]string{
		"ROOT_DIR":      r.rootDir(t),
		"TASK":          t.Name,
		"GROUP":         group,
		"ADDRESS":       t.Name,
		"INVOKED_AS":    invokedAs,
		"CHORE_EXE":     r.ChoreExe,
		"CHORE_VERSION": r.ChoreVersion,
	}
	if wd, err := os.Getwd(); err == nil {
		builtins["USER_WORKING_DIR"] = wd
	}
	if t.File != nil {
		builtins["TASKFILE_DIR"] = t.File.Dir
	}
	base := tmpl.New(os.Environ()).Push(builtins)
	// A list, so `{{quote .CLI_ARGS}}` quotes word by word and `for:` walks the
	// words as typed. Its string form — what `{{.CLI_ARGS}}` and $CLI_ARGS read —
	// is the words joined with spaces, exactly as before.
	base = base.PushValues(map[string]tmpl.Value{"CLI_ARGS": tmpl.ListValue(r.CLIArgs)})

	// Arguments bind before dotenv is resolved, so a dotenv path may reference
	// them: dotenv: ['config/{{.CONFIG}}/config.env'].
	argVars, err := bindArgs(t, args)
	if err != nil {
		return nil, err
	}
	if err := checkArgConflicts(t, argVars, callVars); err != nil {
		return nil, err
	}
	// Positional values are checked as they bind; named ones arrive by another
	// route and would otherwise skip the check entirely.
	if err := checkNamedTypes(t, callVars); err != nil {
		return nil, err
	}
	early := base.Push(r.CLIVars).Push(argVars).Push(callVars)

	sh := r.shell(ctx, r.Project.RootDir, early)

	// A declared parameter's DEFAULT has to be available before the dotenv path is
	// rendered, because the path is usually keyed on that very parameter
	// (dotenv: ['config/{{.CONFIG}}/config.env']). Task vars as a whole cannot be
	// resolved this early — they are allowed to read dotenv values — so resolve
	// just the parameter defaults, and only those the caller did not supply.
	paramDefaults, err := early.Resolve(ctx, parameterVars(t, argVars, callVars), sh)
	if err != nil {
		return nil, fmt.Errorf("parameter defaults: %w", err)
	}
	// A boolean default becomes "" rather than "false", so {{if .VERBOSE}} and
	// [ -n "$VERBOSE" ] both read it correctly — a template treats the string
	// "false" as true.
	for k, v := range paramDefaults {
		if t.ParamIsBool(k) {
			paramDefaults[k] = chorefile.NormalizeBool(v)
		}
	}
	// A default is written in one case; the path that consumes it may use the
	// other. `vars: {config: x}` must satisfy dotenv: ['config/{{.CONFIG}}/…'].
	for k, v := range maps.Clone(paramDefaults) {
		if upper := strings.ToUpper(k); upper != k {
			if _, ok := paramDefaults[upper]; !ok {
				paramDefaults[upper] = v
			}
		}
		if lower := strings.ToLower(k); lower != k {
			if _, ok := paramDefaults[lower]; !ok {
				paramDefaults[lower] = v
			}
		}
	}

	// File vars are resolved with arguments visible, so the self-defaulting idiom
	// CONFIG: '{{.CONFIG | default "x"}}' picks up a caller's value. But when the
	// dotenv PATH is rendered the caller must outrank the file outright:
	// otherwise a literal `vars: {CONFIG: a}` loads config a's environment while
	// the task runs with CONFIG=b — the silent wrong-stack failure this program
	// exists to remove, reintroduced one layer down.
	dotenvVars, err := r.dotenv(ctx, t, base.Push(r.CLIVars).Push(paramDefaults), callVars, argVars, sh)
	if err != nil {
		return nil, err
	}

	// File vars are resolved AFTER dotenv, because they routinely read it: an
	// include maps `ADMIN_PROJECT: '{{.RESTMAIL_PROJECT}}'`, and RESTMAIL_PROJECT
	// exists only once the config's env file is loaded. Resolving them earlier
	// yields empty strings and container names like "-postgres".
	//
	// The dotenv PATHS above are rendered from the same vars but resolved without
	// dotenv in scope — a path may depend on the argument, never on the contents
	// of the file it is about to load.
	// A file's variables, and the ones an include MAPPED into it.
	//
	// The two are resolved in different scopes, which is the whole point. An
	// include's `vars: {IP: '{{.POSTGRES_IP}}'}` is written in the parent and means
	// the parent's POSTGRES_IP, so it is rendered walking DOWN from the root: each
	// file's own variables form the scope in which its includes' mappings are
	// rendered. A file's own `vars:` then resolve seeing only the outside world and
	// what was mapped to it — never the parent's other variables, because an
	// include seeing everything above it is exactly the bleed this file format is
	// famous for. (`inherit:` is how a file will opt into that deliberately.)
	//
	// Resolved the other way round, `{{.POSTGRES_IP}}` renders as "" and a reference
	// mail server starts as "mailref-mail1-postgres @" with no address.
	outside := base.Push(dotenvVars).Push(paramDefaults).Push(r.CLIVars).
		Push(callVars).Push(argVars)

	// Walk the include chain from the root down. Two scopes, deliberately:
	//
	//   effective — everything the file at this level ends up contributing. The
	//               NEXT level's mappings are rendered against it, because
	//               `vars: {IP: '{{.POSTGRES_IP}}'}` is written HERE and means
	//               this file's POSTGRES_IP.
	//   visible   — what the file at this level may SEE while resolving its own
	//               `vars:`. Just the mapping, unless the include says `inherit:`.
	//
	// Keeping them apart is the whole point. Collapsing them lets an included file
	// silently read every variable above it, which is the bleed this format is
	// known for and which rest-mail's own comments warn about: two includes of one
	// file then differ by whatever their parents happened to define.
	fileVars := map[string]tmpl.Value{}
	effective := map[string]tmpl.Value{}
	for _, f := range fileChain(t.File) { // root first, the task's file last
		mapped := map[string]tmpl.Value{}
		if len(f.IncludeVars) > 0 {
			mapped, err = outside.PushValues(effective).ResolveValues(ctx, f.IncludeVars, sh)
			if err != nil {
				return nil, fmt.Errorf("include vars for %s: %w", f.Path, err)
			}
		}

		visible := mapped
		if f.Inherit {
			// Opt-in: the including file's values, with the mapping on top.
			visible = merged(effective, mapped)
		}
		own, err := outside.PushValues(visible).ResolveValues(ctx, f.Vars, sh)
		if err != nil {
			return nil, fmt.Errorf("file vars: %w", err)
		}
		// The mapping outranks the file's own value: the file states what it needs
		// by default, the include states what it is being handed. An inherited
		// value sits below both — a file always wins on a name it defines itself.
		fileVars = merged(merged(visible, own), mapped)
		effective = fileVars
	}

	// `env:` is the process environment, so unlike `vars:` it is INHERITED rather
	// than scoped: the ROOT file's env reaches a task in an included file. That is
	// what this exists for — one `OUTPUT` at the root, consumed by every image
	// build in tasks/*.yml as `>$OUTPUT`. Scoping it the way include vars are
	// scoped would leave those redirects empty, which is bash's "ambiguous
	// redirect" and a failed task.
	//
	// Resolved after dotenv, so an env value may read a config's variables, and
	// before the task's own vars, so those can read it. A value is a Var like any
	// other — `sh:` belongs to the VALUE, not to the key it sits under, so it works
	// here for the same reason it works in `vars:`, through the same resolver.
	fileEnv := map[string]string{}
	for _, f := range envFiles(r.rootOf(t), t) {
		resolved, err := base.Push(dotenvVars).Push(fileEnv).Push(paramDefaults).
			Push(r.CLIVars).Push(callVars).Push(argVars).ResolveEnv(ctx, f.Env, sh)
		if err != nil {
			return nil, fmt.Errorf("file env: %w", err)
		}
		maps.Copy(fileEnv, resolved)
	}

	// Above fileVars: where a file sets the same name in both, `env:` is what the
	// shell would see under go-task, and a template disagreeing with the shell
	// about one name is worse than either answer.
	scope := base.Push(dotenvVars).PushValues(fileVars).Push(fileEnv).Push(paramDefaults)
	taskVars, err := scope.Push(argVars).Push(callVars).ResolveValues(ctx, t.Vars, sh)
	if err != nil {
		return nil, fmt.Errorf("task vars: %w", err)
	}
	taskEnv, err := scope.PushValues(taskVars).Push(argVars).Push(callVars).ResolveEnv(ctx, t.Env, sh)
	if err != nil {
		return nil, fmt.Errorf("task env: %w", err)
	}
	// The caller stays on top of both: flipping a toggle per invocation
	// (`chore up VERBOSE=1`) is the reason these values are variable at all.
	// Typed values above everything the file says, and above the task's own vars:
	// a `vars:` block is a default, not a veto on the command line.
	final := scope.PushValues(taskVars).Push(taskEnv).Push(r.CLIVars).Push(callVars).Push(argVars)

	// Boolean parameters are normalised HERE, not only where their default is
	// resolved: the task's own vars are pushed on top afterwards and would
	// otherwise put the raw "false" back, making {{if .FOLLOW}} fire on a flag
	// nobody passed.
	for _, spec := range t.Args {
		name := spec.Name
		if !spec.IsBool() {
			continue
		}
		for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			if v, ok := final.Get(spelling); ok {
				final.Set(spelling, chorefile.NormalizeBool(v))
			}
		}
	}

	// A parameter's DEFAULT comes from vars, which the author writes in one case
	// only. Mirror it to the other so `args: [config]` with `vars: {config: x}`
	// still answers to {{.CONFIG}}, exactly as a supplied argument does — the
	// alternative is a value that works when passed and vanishes when defaulted.
	for _, spec := range t.Args {
		name := spec.Name
		other := strings.ToUpper(name)
		if other == name {
			other = strings.ToLower(name)
		}
		if other == name {
			continue
		}
		have, ok := final.Get(name)
		mirror, mirrorSet := final.Get(other)
		switch {
		case ok && have != "" && mirror == "":
			final.Set(other, have)
		case mirrorSet && mirror != "" && have == "":
			final.Set(name, mirror)
		}
	}
	return final, nil
}

// declaresDefault reports whether the task or its file defines a variable for
// the parameter, in any spelling — presence, not emptiness.
func declaresDefault(t *chorefile.Task, name string) bool {
	for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
		if _, ok := t.Vars[spelling]; ok {
			return true
		}
		if t.File != nil {
			if _, ok := t.File.Vars[spelling]; ok {
				return true
			}
		}
	}
	return false
}

// checkArgConflicts rejects a parameter given twice with different values, e.g.
// `chore up mail4.test --config restmail.test`. One of the two was going to be
// ignored, and picking a winner silently is how you act on a config you did not
// mean to name.
func checkArgConflicts(t *chorefile.Task, argVars, callVars map[string]string) error {
	for _, spec := range t.Args {
		name := spec.Name
		positional, given := argVars[name]
		if !given {
			continue
		}
		for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			named, ok := callVars[spelling]
			if ok && named != positional {
				return fmt.Errorf("%s given twice: %q positionally and %q as %s",
					name, positional, named, spelling)
			}
		}
	}
	return nil
}

// foldCallVars gives a value passed by a `- task:` or `deps:` reference exactly
// the spellings the command line gives the same value.
//
// internal/cli's setParam writes a supplied parameter under BOTH the declared
// spelling and its uppercase form, so `chore staticlib out=/p` reaches {{.out}}
// and {{.OUT}} alike. A call var arrived under the one spelling the file happened
// to write, and the mirror at the end of scope() only fills a spelling that is
// currently EMPTY — so with an `OUT` defined anywhere lower (a file var, the
// process environment, dotenv), `- task: staticlib` with `vars: {out: /right}`
// left {{.OUT}} reading the OLD value. Not blank: wrong. The build lands in
// another directory, exit 0, nothing on stderr. Measured on chore 0.6.0:
//
//	vars: {OUT: /wrong/dir} in the file
//	- task: staticlib, vars: {out: /right/path}   ->  {{.OUT}} = /wrong/dir
//	chore staticlib out=/right/path               ->  {{.OUT}} = /right/path
//
// Two call paths for one declaration is what made that possible, so the fix is
// to fold in one place both paths reach rather than to teach the mirror another
// case: Run is where every `- task:`, every `deps:` entry and the command line
// itself arrive.
//
// Matching is case-insensitive, as Args.Find already is — `vars: {Out: …}`
// against `args: [out]` was refused as a missing argument while the identical
// command line bound it.
//
// Only DECLARED parameters are folded. An undeclared name is an ordinary
// variable and is left exactly as written, which is what the command line does
// with one too: `chore t out=x` invents no OUT either.
func foldCallVars(t *chorefile.Task, callVars map[string]string) (map[string]string, error) {
	if len(callVars) == 0 || len(t.Args) == 0 {
		return callVars, nil
	}
	// Sorted, so an error names the same two spellings on every run rather than
	// whichever two the map handed over first.
	spellings := make([]string, 0, len(callVars))
	for k := range callVars {
		spellings = append(spellings, k)
	}
	sort.Strings(spellings)

	out := maps.Clone(callVars)
	for _, spec := range t.Args {
		var given []string
		for _, k := range spellings {
			if strings.EqualFold(k, spec.Name) {
				given = append(given, k)
			}
		}
		if len(given) == 0 {
			continue
		}
		// Folding must not pick a winner. One parameter carrying two different
		// values under two spellings is the caller naming two things, which is the
		// failure checkArgConflicts already refuses for the positional case.
		value := callVars[given[0]]
		for _, k := range given[1:] {
			if callVars[k] != value {
				return nil, fmt.Errorf("%s given twice: %q as %s and %q as %s",
					spec.Name, value, given[0], callVars[k], k)
			}
		}
		for _, want := range []string{spec.Name, strings.ToUpper(spec.Name)} {
			if _, ok := out[want]; !ok {
				out[want] = value
			}
		}
	}
	return out, nil
}

// parameterVars picks out the task vars that define defaults for declared
// parameters the caller did not supply. Under both spellings, since a parameter
// answers to either.
func parameterVars(t *chorefile.Task, supplied ...map[string]string) map[string]chorefile.Var {
	given := func(name string) bool {
		for _, m := range supplied {
			if _, ok := m[name]; ok {
				return true
			}
			if _, ok := m[strings.ToUpper(name)]; ok {
				return true
			}
		}
		return false
	}
	out := map[string]chorefile.Var{}
	for _, spec := range t.Args {
		name := spec.Name
		if given(name) {
			continue
		}
		for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			if v, ok := t.Vars[spelling]; ok {
				out[spelling] = v
			}
		}
	}
	return out
}

// bindArgs maps positional arguments onto the names the task declares. Fewer
// arguments than parameters is allowed — the remaining names fall through to
// vars, which is how a default value works. More is an error, because it means
// the caller expected something the task will not do.
func bindArgs(t *chorefile.Task, args []string) (map[string]string, error) {
	out := map[string]string{}
	if len(args) > len(t.Args) {
		if len(t.Args) == 0 {
			return nil, fmt.Errorf("task %s takes no arguments, got %d (%s)",
				t.Name, len(args), strings.Join(args, " "))
		}
		return nil, fmt.Errorf("task %s takes %d argument(s) (%s), got %d",
			t.Name, len(t.Args), strings.Join(t.Args.Names(), ", "), len(args))
	}
	for i, value := range args {
		spec := t.Args[i]
		name := spec.Name
		if err := checkFlagShaped(t, value); err != nil {
			return nil, err
		}
		if err := checkArgType(t, spec, value); err != nil {
			return nil, err
		}
		a := value
		out[name] = a
		// Go templates are case-sensitive and Taskfile convention is uppercase, so
		// `args: [config]` must also answer to {{.CONFIG}}. Binding only the name
		// as written means a Taskfile copied from this program's own usage text
		// interpolates an empty string — the exact silent default it exists to
		// prevent.
		if upper := strings.ToUpper(name); upper != name {
			out[upper] = a
		}
	}
	return out, nil
}

// checkArgs fails when a declared parameter was neither supplied nor defaulted.
// Running with an empty value is how a command ends up addressing nothing at
// all, so an unsupplied parameter with no default is an error, not a blank.
func checkArgs(t *chorefile.Task, args []string, callVars map[string]string, scope *tmpl.Scope) error {
	var missing []string

	for i, a := range t.Args {
		name := a.Name
		if i < len(args) || suppliedByName(name, callVars) {
			continue
		}
		// A flag is never required: its absence IS its value. Demanding one would
		// mean writing `chore logs --follow=false` to say nothing at all.
		if a.IsBool() {
			continue
		}
		if v, _ := scope.Get(name); v != "" {
			continue
		}
		if v, _ := scope.Get(strings.ToUpper(name)); v != "" {
			continue
		}
		// A DECLARED default satisfies the parameter even when it is empty:
		// `vars: {filter: ""}` is the author saying this one is optional. That is
		// also why there is no required/optional marker in `args:` — the presence
		// of a default already says which it is.
		if declaresDefault(t, name) {
			continue
		}
		missing = append(missing, name)
	}
	if len(missing) > 0 {
		return fmt.Errorf("needs argument(s) %s — pass positionally (chore %s <%s>), as %s=value, or give it a default in vars",
			strings.Join(missing, ", "), t.Name, missing[0], strings.ToUpper(missing[0]))
	}
	return nil
}

// checkFlagShaped refuses a positional argument spelled like a long flag.
//
// A --word that reaches binding named no parameter the task declares — the
// lookup in splitArgs already had its chance — so it is a mistake, and binding
// it is the worst available answer: it becomes the value of an unrelated
// parameter, and for a bool NormalizeBool reads anything outside
// {"", "0", "false", "no", "off"} as "true". Measured on a Taskfile driving a
// trading platform, `chore tick --total-nonsense` rendered a live `tick`, and
// `chore backtest --robot-name x` set both holdout and force — a mistyped flag
// turning on flags nobody named. It is the same failure that once made
// `chore instance:up --help` START a stack, generalised past --help.
//
// Single-dash words are deliberately left alone, because `chore logs -f api`
// means "run logs with -f and api", and `--` still hands everything after it
// to the command verbatim.
func checkFlagShaped(t *chorefile.Task, value string) error {
	// A task that declares `short:` anywhere has opted into short-flag parsing,
	// so a single-dash letter it does not know is a typo, whatever the parameter
	// it would land on: with a string first, `-z` would silently BE the value.
	// Files that declare no shorts keep the data behaviour entirely — that is
	// what `chore logs -f api` relies on — and a bundle or a negative number is
	// left alone either way.
	if len(value) == 2 && value[0] == '-' && chorefile.ValidShort(value[1:]) {
		if shorts := t.Args.Shorts(); len(shorts) > 0 {
			return fmt.Errorf("task %s: %s is not one of its short flags (%s)",
				t.Name, value, strings.Join(shorts, ", "))
		}
	}
	if !strings.HasPrefix(value, "--") || len(value) <= 2 {
		return nil
	}
	// Named back in the spelling a caller would type: hyphens fold onto the
	// declared underscores, so --dry-run is what to suggest for `dry_run`.
	spellings := make([]string, len(t.Args))
	for i, a := range t.Args {
		spellings[i] = "--" + strings.ReplaceAll(a.Name, "_", "-")
	}
	return fmt.Errorf(
		"task %s: %s is not one of its parameters (%s); to pass it along as data instead: chore %s -- %s",
		t.Name, value, strings.Join(spellings, ", "), t.Name, value)
}

// checkArgType rejects a value the parameter cannot mean. Only int is checked:
// a string takes anything, and a bool is set by presence rather than by a value
// the caller types.
func checkArgType(t *chorefile.Task, spec chorefile.Arg, value string) error {
	if spec.IsBool() {
		if chorefile.BoolLiteral(value) {
			return nil
		}
		// A bool was the one declared type nothing validated, so any word bound
		// to it became "true".
		hint := ""
		if strings.HasPrefix(value, "-") {
			// The single-dash case earns the longer explanation: it binds by
			// POSITION, not by letter, so `chore t -c` set the FIRST parameter
			// whatever letter was typed — and coercion hid it by making the
			// answer "true" either way.
			hint = " (a single-dash word is data, and binds by position, not by letter)"
		}
		return fmt.Errorf(
			"task %s: %s must be true or false, got %q; a flag is supplied as --%s%s",
			t.Name, spec.Name, value, strings.ReplaceAll(spec.Name, "_", "-"), hint)
	}
	if spec.Type != chorefile.TypeInt {
		return nil
	}
	if _, err := strconv.Atoi(strings.TrimSpace(value)); err != nil {
		return fmt.Errorf("task %s: %s must be a whole number, got %q", t.Name, spec.Name, value)
	}
	return nil
}

// checkNamedTypes validates values supplied as --name or NAME=value.
func checkNamedTypes(t *chorefile.Task, callVars map[string]string) error {
	for _, spec := range t.Args {
		for _, spelling := range []string{spec.Name, strings.ToUpper(spec.Name), strings.ToLower(spec.Name)} {
			v, ok := callVars[spelling]
			if !ok {
				continue
			}
			if err := checkArgType(t, spec, v); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// suppliedByName reports whether the caller named the parameter, in any spelling.
func suppliedByName(name string, callVars map[string]string) bool {
	for _, spelling := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
		if _, ok := callVars[spelling]; ok {
			return true
		}
	}
	return false
}

// dotenv loads the env files declared by the root file and, if different, the
// task's own file. A missing file is an error: silently continuing with
// defaults is how an entire stack ends up running against unset variables. A
// path prefixed with `?` is optional.
// dotenvSource is one file's dotenv declaration together with the variables its
// paths must be rendered against — its OWN. A path in the root Taskfile means
// what the root file says, even when the task being run came from an include:
// rendering `{{.CONFIG_DIR}}` against an included file's variables produces
// "/config.env" and loads nothing, which is how nearly every namespaced task
// would silently run with no environment.
type dotenvSource struct {
	dir     string
	entries []string
	vars    map[string]chorefile.Var
}

func (r *Runner) dotenv(ctx context.Context, t *chorefile.Task, base *tmpl.Scope, callVars, argVars map[string]string, sh shell.Shell) (map[string]string, error) {
	var sources []dotenvSource
	// A task that declares `dotenv:` speaks for itself and inherits nothing —
	// including `dotenv: []`, which loads nothing at all. Rendered against its own
	// file's vars, like any other source.
	if t.Dotenv != nil {
		if len(t.Dotenv) == 0 {
			return map[string]string{}, nil
		}
		dir := r.Project.RootDir
		vars := map[string]chorefile.Var{}
		if t.File != nil {
			dir, vars = t.File.Dir, t.File.Vars
		}
		return r.loadDotenv(ctx, []dotenvSource{{dir: dir, entries: t.Dotenv, vars: vars}}, base, callVars, argVars, sh)
	}
	// The root's dotenv applies to every task, including those in included files.
	//
	// Tried the other way — each file answering only for its own `dotenv:` — and it
	// broke the stack: an include maps `POSTGRES_IP: '{{.MAIL3_POSTGRES_IP}}'`, and
	// that name comes from the root's config.env. A child's MAPPING therefore
	// depends on the PARENT's dotenv, so scoping dotenv per file would need it
	// resolved per level of the chain, not merely per task. Until then the root's
	// applies throughout, and a task that must not require it says so with
	// `dotenv: []` — which is what a hand-off to a peer project does.
	//
	// "The root" is the root of the task's OWN tree. For a project's tasks that is
	// the project's chores.yml; for a file in global.d it is that file, so a
	// global task a project depends on does not start requiring the project's
	// config.env.
	root := r.rootOf(t)
	if root != nil {
		sources = append(sources, dotenvSource{dir: root.Dir, entries: root.Dotenv, vars: root.Vars})
	}
	if t.File != nil && (root == nil || t.File.Path != root.Path) {
		sources = append(sources, dotenvSource{dir: t.File.Dir, entries: t.File.Dotenv, vars: t.File.Vars})
	}
	return r.loadDotenv(ctx, sources, base, callVars, argVars, sh)
}

// loadDotenv reads one or more declarations, reporting a miss rather than
// silently continuing with defaults.
func (r *Runner) loadDotenv(ctx context.Context, sources []dotenvSource, base *tmpl.Scope, callVars, argVars map[string]string, sh shell.Shell) (map[string]string, error) {
	out := map[string]string{}
	declared, loaded := 0, 0
	var missing []string

	for _, src := range sources {
		if len(src.entries) == 0 {
			continue
		}
		// The caller still outranks the file: an argument selects the config, and
		// the file only says how to spell the path.
		fileVars, err := base.Push(callVars).Push(argVars).Resolve(ctx, src.vars, sh)
		if err != nil {
			return nil, fmt.Errorf("dotenv vars: %w", err)
		}
		scope := base.Push(fileVars).Push(callVars).Push(argVars)
		dir := src.dir

		for _, e := range src.entries {
			optional := strings.HasPrefix(e, "?")
			e = strings.TrimPrefix(e, "?")
			path, err := scope.Expand("dotenv path", e)
			if err != nil {
				return nil, fmt.Errorf("dotenv path %q: %w", e, err)
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			if !optional {
				declared++
			}
			vars, err := parseDotenv(path)
			if err != nil {
				if os.IsNotExist(err) {
					if !optional {
						missing = append(missing, path)
					}
					continue
				}
				return nil, err
			}
			loaded++
			for k, v := range vars {
				out[k] = v
			}
		}
	}

	// The property worth guaranteeing is that a task never runs against a config
	// with NO environment at all — that is how every value silently becomes a
	// default, container names resolve to "-suffix", and commands match nothing.
	// A single missing file among several is ordinary: secrets are frequently
	// absent by design. So: nothing loaded is fatal, a partial miss is reported.
	if declared > 0 && loaded == 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("no environment loaded — none of these exist: %s",
			strings.Join(missing, ", "))
	}
	for _, m := range missing {
		if r.warnOnce(m) {
			fmt.Fprintf(r.errorOutput(ctx), "chore: %s does not exist, continuing without it (prefix the path with ? to silence this)\n", m)
		}
	}
	return out, nil
}

// warnOnce reports whether this is the first time path has been warned about.
func (r *Runner) warnOnce(path string) bool {
	r.warnMu.Lock()
	defer r.warnMu.Unlock()
	if r.warned[path] {
		return false
	}
	r.warned[path] = true
	return true
}

func (r *Runner) taskDir(t *chorefile.Task, scope *tmpl.Scope) (string, error) {
	// The ROOT directory, not the directory of the file the task is written in.
	//
	// A task in an included file runs where the project runs — that is what
	// go-task does, and it is why {{.TASKFILE_DIR}} exists at all: you ask for the
	// file's own directory when you actually want it. Using it as the working
	// directory instead meant every relative path in an included file silently
	// pointed one level down: in rest-mail `-v $(pwd):/app` bind-mounted tasks/ as
	// the application, so the api container restarted forever on "open .air.toml:
	// no such file or directory", and `docker build … -f Dockerfile .` beside it
	// had the wrong build context.
	//
	// An include that declares `dir:` is the exception, and the one case where
	// moving is intended. The loader records that in WorkDir, and only then.
	dir := r.Project.RootDir
	// A global task runs where chore was started: it belongs to the machine, and
	// `chore global:tools:fmt` formats what you are standing in, not global.d.
	if t.File != nil && t.File.Global {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	if t.File != nil && t.File.WorkDir != "" {
		dir = t.File.WorkDir
	}
	if t.Dir != "" {
		d, err := scope.Expand("dir", t.Dir)
		if err != nil {
			return "", fmt.Errorf("rendering dir: %w", err)
		}
		if filepath.IsAbs(d) {
			dir = d
		} else {
			dir = filepath.Join(dir, d)
		}
	}
	return dir, nil
}

// setEnv replaces any binding of name, so the value given here is the one the
// script sees. Appending alone leaves two entries and the program keeps the
// first: a `CHORE=` in the environment that started chore reached the script as
// empty, which is how `chore test` lost the marker its own test checks. Every
// layer above the process environment is meant to WIN, so each one replaces.
func setEnv(env []string, name, value string) []string {
	prefix := name + "="
	out := env[:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return append(out, prefix+value)
}

// shell builds a shell whose environment carries the resolved variables, so a
// script can use $VAR as well as {{.VAR}} — the target project relies on that
// for things like `>$OUTPUT`.
//
// It takes a context for one reason: every script chore starts registers its
// process group with the `timeout:` deadline in scope, and this is the single
// place a script becomes a process. Wiring that at the call sites instead would
// mean remembering it at each of them, and the one forgotten is a hang the
// handler is then told nothing about.
func (r *Runner) shell(ctx context.Context, dir string, scope *tmpl.Scope) shell.Shell {
	// The declaration layers, highest last, so a later one wins — and Declared,
	// not All: All includes the process environment again, so every variable the
	// shell that started chore carried was exported a second time, arriving
	// AFTER chore's own values. That is how `CHORE=` in the invoking shell
	// reached the script as empty while chore believed it had said `1`.
	env := os.Environ()
	for k, v := range scope.Declared() {
		if chorefile.IsName(k) {
			env = setEnv(env, k, v)
		}
	}
	// Last, so what an `exports:` task set outranks the value this task's scope
	// captured before that task ran.
	for _, kv := range r.exportedEnv() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env = setEnv(env, k, v)
		}
	}
	// Last of all, because these are chore's own identity rather than a variable
	// a task declared: CHORE=… in a taskfile must not change what is running
	// it, and setEnv replaces rather than appends, so a value the invoking
	// shell carried cannot shadow it.
	//
	// CHORE_BIN is THIS binary's path, so a task that has to drive another
	// project recurses with the runner it was launched with. Without it a task
	// shells out to whatever `chore` is first on PATH — the Homebrew build while
	// you are testing a local one, which is how a fix appears not to work.
	if exe, err := os.Executable(); err == nil {
		env = setEnv(env, "CHORE_BIN", exe)
	}
	// CHORE_HELD is which concurrency groups this task is already inside, so a
	// chore that a task STARTS does not queue behind the chore that started it.
	// See concurrency.go, "a task never waits for itself".
	if groups := heldList(heldIn(ctx)); groups != "" {
		env = setEnv(env, "CHORE_HELD", groups)
	}
	// Identify the runner, so a Taskfile can tell which one is executing it. The
	// concrete need: guards written to catch Task's "CLI variables do not reach
	// dotenv" trap must not fire here, where the trap does not exist and the
	// invocation they reject is the correct one.
	env = setEnv(env, "CHORE", "1")
	sh := shell.Shell{Dir: dir, Env: env, Out: r.output(ctx), Err: r.errorOutput(ctx)}
	// A task under a `timeout:` — its own, or an ancestor's, since a hang is
	// usually in a dep rather than in the coordinator — has every script it
	// starts report what to signal if the budget runs out.
	if d := deadlineFrom(ctx); d != nil {
		sh.Started, sh.Stopped = d.start, d.end
	}
	return sh
}

// silent reports whether chore's own progress notices are suppressed for this
// task — which since 0.11.0 is all `silent:` does, because commands are not
// echoed unless `--verbose` asks for them. What is left for it to quieten is the
// "is up to date" line.
//
// Kept rather than retired: it is go-task's field, files in the wild set it, and
// refusing it would break them to no purpose. `--verbose` still outranks it, as
// its own help text has always said.
func (r *Runner) silent(t *chorefile.Task) bool {
	if r.Verbose {
		return false
	}
	if t.Silent {
		return true
	}
	return t.File != nil && t.File.Silent
}

func (r *Runner) fingerprintDir() string { return filepath.Join(r.Project.RootDir, ".chore") }

// onceEntry is one `run: once` task's single execution, shared by every caller
// that asks for it.
//
// sync.Once, rather than a "have I run this?" flag, is what makes the guarantee
// hold: deps run concurrently, so two of them reach the same task before either
// has finished it, and a flag recorded only after execution would let both
// start. The second caller waits for the first and takes its result.
type onceEntry struct {
	once sync.Once
	err  error
}

// onceEntry returns the shared record for key, creating it on first ask.
func (r *Runner) onceEntry(key string) *onceEntry {
	r.onceMu.Lock()
	defer r.onceMu.Unlock()
	e := r.once[key]
	if e == nil {
		e = &onceEntry{}
		r.once[key] = e
	}
	return e
}

func onceKey(name string, scope *tmpl.Scope) string {
	all := scope.All()
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	for _, k := range keys {
		b.WriteString("\x1f")
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(all[k])
	}
	return b.String()
}

func checkRequires(t *chorefile.Task, scope *tmpl.Scope) error {
	var missing []string
	for _, name := range t.Requires {
		if v, ok := scope.Get(name); !ok || v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("required variable(s) not set: %s", strings.Join(missing, ", "))
	}
	return nil
}

// skipPlatform reports whether the task declares platforms and none of them
// match the host. Entries are "os", "arch", or "os/arch".
func skipPlatform(t *chorefile.Task) (bool, string) {
	if len(t.Platforms) == 0 {
		return false, ""
	}
	for _, p := range t.Platforms {
		os_, arch, _ := strings.Cut(p, "/")
		switch {
		case os_ != "" && arch != "":
			if os_ == runtime.GOOS && arch == runtime.GOARCH {
				return false, ""
			}
		case os_ == runtime.GOOS || os_ == runtime.GOARCH:
			return false, ""
		}
	}
	return true, fmt.Sprintf("not for %s/%s", runtime.GOOS, runtime.GOARCH)
}

// suggest offers near matches for an unknown task name, since a namespaced
// project has 150+ of them and a typo is the likeliest cause.
func (r *Runner) suggest(name string) string {
	var near []string
	for k := range r.Project.Tasks {
		if strings.Contains(k, name) || strings.Contains(name, k) {
			near = append(near, k)
		}
	}
	if len(near) == 0 {
		return ""
	}
	sort.Strings(near)
	if len(near) > 5 {
		near = near[:5]
	}
	return " (did you mean: " + strings.Join(near, ", ") + "?)"
}

// fileChain returns f and its ancestors, ROOT FIRST, so a walk resolves each
// include's mapping in the scope of the file that wrote it.
func fileChain(f *chorefile.File) []*chorefile.File {
	var up []*chorefile.File
	for cur := f; cur != nil; cur = cur.Parent {
		up = append(up, cur)
	}
	slices.Reverse(up)
	return up
}

// merged returns a copy of a with b's entries on top.
func merged[V any](a, b map[string]V) map[string]V {
	if len(b) == 0 {
		return a
	}
	out := make(map[string]V, len(a)+len(b))
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

// envFiles lists the files whose `env:` applies to a task, lowest priority first:
// the root of the task's tree, then the task's own file when that is a different
// one. Deliberately NOT the whole include chain — a task's file and its root are
// the two scopes a reader can see from where the task is written.
func envFiles(root *chorefile.File, t *chorefile.Task) []*chorefile.File {
	var files []*chorefile.File
	if root != nil && len(root.Env) > 0 {
		files = append(files, root)
	}
	if t.File != nil && t.File != root && len(t.File.Env) > 0 {
		files = append(files, t.File)
	}
	return files
}

// rootOf is the root of the tree a task was loaded from: the project's
// chores.yml, or the global.d file it came from. A task with no file — a
// lifecycle hook's — belongs to the project.
func (r *Runner) rootOf(t *chorefile.Task) *chorefile.File {
	if t.File != nil {
		return chorefile.RootOf(t.File)
	}
	return r.Project.Root
}

// rootDir is {{.ROOT_DIR}} for a task: its own tree's root directory.
func (r *Runner) rootDir(t *chorefile.Task) string {
	if t.File != nil && t.File.Global {
		if root := chorefile.RootOf(t.File); root.Path != "" {
			return filepath.Dir(root.Path)
		}
	}
	return r.Project.RootDir
}

// ExitCode reports the process exit code an error should produce.
//
// One rule, held in internal/shell: an error that names its own status answers
// for it. Two copies of that rule is how a new error type — a timeout, say —
// ends up exiting 124 through one path and 1 through the other.
func ExitCode(err error) int { return shell.ExitCode(err) }

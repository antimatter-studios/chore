# Task groups — plan and progress

A name on the command line is either a **task** to run or a **group** to list.
The group is the container a task lives in: the file that declares it, or the
prefix its address shares with its neighbours. Group metadata (alias, parent,
source, acceptance) lives at the **declaration site** — the registry entry, the
include entry, or the file's own top level — never on the shared parse.

Terms, one word each:

- **group** — an address prefix with tasks beneath it. Replaces "namespace" in docs.
- **address** — the dotted path to a group or task.
- **file** — a source on disk. Declares tasks and group metadata; proves nothing about grouping.
- **project** — the load root chore starts from. Contains groups; is not itself a group.

## A. Address resolution — done

- [x] Dotted name resolves to a task or a group
- [x] Task wins; a group of the same name is reported on stderr
- [x] A trailing dot is only necessary when a task and group share a name
- [x] Group = any address prefix with tasks beneath it (so a task-key prefix works)
- [x] Project groups listable, not just global ones
- [x] `chore global` lists the global groups
- [x] Redundant trailing dot names the task instead of `no task "db."`

## B. Registry core — done (file: only)

- [x] `$XDG_CONFIG_HOME/chore/config.yaml` with a `global:` map
- [x] `file:` entries loaded as global groups, by entry name
- [x] Registered groups are tolerant: missing/broken is a state, not a failure
- [x] `chore global` shows each registered group's state, path, and that it is registered
- [x] A registry name that a `global.d` file already claims is refused
- [x] A `global:` registry name with a dot is refused: a dot separates an
      address, so a registered name is one segment (`parent:` is how nesting is
      written). Task names still use `:` and `.` freely — this applies only to
      `config.yaml`.
- [ ] `dir:` entries — deferred, because a child named `entry.file` would make
      `global.entry` ambiguous with a nested address. It needs `parent:` first.
- [ ] `--register <file> --as <name>` / `--unregister <name>`

## C. Group identity — alias and parent

- [x] `alias:` at the declaration sites: an include entry, a global file's top level, and the config root
- [x] Alias expansion is segment by segment, so `g.a` is `global.agents`
- [x] A real group or task name always beats an alias
- [x] Two groups claiming one alias under one parent is a load error
- [x] `parent:` on an include nests its group under another address
- [x] `parent:` on a **global file** — the namespace is `parent:filename`, the
      includes move with it, and a group that only contains others lists them
- [x] A project include may not name `global:` as a parent
- [x] A project file may not declare `alias:` — the include names the group
- [x] A project file may not declare `parent:` — the include nests it

## D. Acceptance — `frozen`

- [x] `frozen: sha256:…` over the **load closure**, not just the root file
- [x] A mismatch is a state, not a failure: unrelated runs proceed, and the
      failure lands on the invocation that needs the group
- [x] `--freeze` records it, and running it again accepts a wanted change
- [x] Documented that a `link:` freeze covers the taskfile closure, not what a
      `cmd:` runs
- [ ] A `git:` freeze whose resolved sha covers the whole tree — with the
      `git:` source, since a fetched entry is what has a tree to hash
- [ ] `--check` and `--diff`

## E. Consent

- [x] Offered only when the project root is the CWD
- [x] Never without a TTY; `--yes` never answers it
- [x] A decline is a `disabled: true` entry keyed on the resolved path
- [x] `--register` re-opens a decline, and the strategy runs either way
- [ ] A `register:` on a project **include** is refused (only the project's
      own file may ask) — done; and a `global.d` file may not ask either

## F. Inspection

- [x] `chore --check` — everything: this project and every global file, without running anything
- [ ] `chore global --check` / `chore <group> --check` — one group
- [ ] `chore --diff <group>` — what changed since it last loaded, which needs
      a last-seen record beside the frozen one
- [ ] `--check` and `--diff` are flags, not tasks: built-ins must never take a
      name out of the task namespace

## G. Variables

- [ ] `{{.TASK}}` is the task's own name, not its address (matches the docs already)
- [ ] `{{.GROUP}}` is the group address
- [ ] `{{.ADDRESS}}` is the old value of `{{.TASK}}`
- [ ] `{{.INVOKED_AS}}` is the spelling used on the command line

## H. Cleanup

- [ ] Split `File` into immutable content and per-site binding
- [ ] Stop `register` mutating `Task.Name` and `Task.File`; index instead
- [ ] Delete `global.ListTasks` (dead since `listing()` became the only renderer)
- [ ] One parse per file, even when it is both the project and a registered group

## Rules that hold throughout

- A project may request registration; only the user grants it.
- A degraded group is reported, never fatal to unrelated runs; the failure lands
  on the invocation that needs it.
- A `global.d` file failing is a bug (strict). A registered file failing is an
  environment change (tolerant).

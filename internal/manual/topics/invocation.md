<!-- Generated from `chore:manual` comments. Do not edit; run `chore manual`. -->
<!-- sources: internal/cli/cli.go:42 -->
---
title: Running tasks
summary: how a command line is read, and where the task name ends
aliases: usage tasks cli-args
---

# Running tasks

    chore [flags] <task> [args...] [-- extra]

Flags are read up to the **first non-flag word**, and that word is the task
name. Everything after it belongs to the task:

    chore logs -f api          # -f is the TASK's, not chore's
    chore -f other.yml logs    # -f is chore's, because it came first

This is not a parser quirk to work around — it is the rule that makes a task
able to take options of its own without chore claiming them first.

Everything after `--` is left alone and arrives as `{{.CLI_ARGS}}`, so a task
can forward arbitrary words to whatever it runs.

With no task named, `chore` lists what is available — the same answer as
`chore --list`, so running the bare command is never a mystery.

`chore <task> --help` describes that task and **runs nothing**. It works in
either position: `chore --help up` and `chore up --help` are the same
question.

## Dotted task addresses

Use dots in place of colons on the command line, for example
`chore db.backup.run` for `chore db:backup:run`. This works for included
project tasks and machine-wide tasks. An exact project task name wins.
Otherwise, the matching address with the most colon separators wins. If
matches tie, chore prints their explicit spellings so you can choose.

## Wrapping a command: `passthrough: true`

`--` is what keeps a task's words apart from chore's. Without it chore reads
`key=value` as one of its own variables and answers `--help` itself, and a
task that never reads CLI_ARGS would drop the words silently, so it is the
rule everywhere. A task that exists to wrap one command can opt out:

```yaml
pulumi:
  passthrough: true
  cmds: ['pulumi {{.CLI_ARGS}}']
```

Chore then stops reading at the task name, the way `sudo` and `env` stop at
the command they run:

    chore pulumi up --yes -c key=value     # CLI_ARGS: up --yes -c key=value
    chore pulumi up --help                 # pulumi's help, not chore's
    chore --help pulumi                    # chore's description of the task

Declared `args:` fill from the first words, positionally — `--param` and
`NAME=value` are not read — and CLI_ARGS is everything after them. A `--`
where CLI_ARGS would begin is still chore's separator and is dropped, so
`chore pulumi -- up --yes` means the same; one further along is passed on,
so `chore pulumi config set -- key -1` reaches pulumi with its `--`.

`{{.CLI_ARGS}}` is the words joined with spaces, and the shell running the
script splits that again, so a word with a space, quotes or brackets in it
does not arrive as typed. To forward the words exactly, quote them:
`pulumi {{quote .CLI_ARGS}}` — each word becomes one shell word. See
`chore help variables`.

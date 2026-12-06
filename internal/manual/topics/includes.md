<!-- Generated from `chore:manual` comments. Do not edit; run `chore manual`. -->
<!-- sources: internal/loader/load.go:41 -->
---
title: Includes
summary: pulling in another taskfile without variable bleed
aliases: include inherit namespaces
---

# Includes

```yaml
includes:
  monitoring:
    taskfile: tasks/monitoring.yml
    dir: ../monitoring          # where its tasks RUN
    vars: {IP: '{{.POSTGRES_IP}}'}
    optional: true
    inherit: false              # the default
    alias: mon                  # `chore mon.up` runs `monitoring:prometheus:up`
    parent: work                # `work:monitoring:…`, not `monitoring:…`
```

Tasks arrive namespaced: `monitoring:prometheus:up`.

**An included file sees ONLY what is mapped to it**, plus the outside world.
This is the structural fix. go-task flattens an included file's variables into
the parent's namespace, so two includes silently overwrite each other's
values — which is why one real project could not include a second at all and
had to shell out to another `task -d` instead.

`vars:` on the include is resolved where it is WRITTEN — in the parent — so
`{IP: '{{.POSTGRES_IP}}'}` means the parent's POSTGRES_IP. Resolving it inside
the include, which deliberately sees nothing, would yield an empty string and a
host address with a hole in it.

`inherit: true` brings the including file's variables in as a layer BELOW the
file's own, so a global config can be declared once at the root without every
include listing every name — and a file still wins on any name it defines
itself. Off by default, because a file that silently sees everything above it
is the bleed this format is known for.

`optional: true` tolerates the file being absent. `flatten: true` drops the
namespace prefix.

`alias:` is a second name for this include's group, so `mon.up` reaches
`monitoring:prometheus:up`. It is declared on the include and not in the
included file, because the include is where the group is NAMED: one file
included twice is two groups, and a name in the file would name both. Aliases
stack, because each one names a group in the tree: with the global root
aliased `g` in `config.yaml`, `global.agents` is `g.a`.

`parent:` nests this include's group under another group's address instead of
the including file's, so groups can be stacked where they are used rather than
only in a directory: `parent: work` on `monitoring` gives
`work:monitoring:…`. A project may not name `global:` here — that would let a
cloned repository add a task to the machine's own tree, which is what
`--register` is for.

A `lifecycle:` block in an included file is IGNORED. Only the root file's runs.

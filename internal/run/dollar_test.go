package run

import (
	"strings"
	"testing"
)

// `$VAR` is expanded by chore in the values chore consumes itself, and left for
// the shell in the text a shell runs. One test per kind of value, from YAML.

func TestDollarInDir(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {SUB: src}
tasks:
  t:
    dir: $SUB
    cmds: [ 'pwd > ../out.txt' ]
`)
	f.mkdir("src")
	f.mustRun("t", nil, nil)
	if got := strings.TrimSpace(f.read("out.txt")); !strings.HasSuffix(got, "/src") {
		t.Errorf("ran in %q, want .../src", got)
	}
}

func TestDollarInEnvAndCmdString(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {BASE: /etc/app}
tasks:
  t:
    env:
      CONFIG: $BASE/config
      PRICE: $$5
    vars:
      SCRIPT: 'echo "$CONFIG $PRICE" > out.txt'
    cmds: [ '{{.SCRIPT}}' ]
`)
	f.mustRun("t", nil, nil)
	// env: expanded by chore; the var's `$` reached the shell untouched.
	if got, want := f.read("out.txt"), "/etc/app/config $5\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

func TestDollarInForItems(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {A: one}
tasks:
  t:
    cmds:
      - for: [ '$A', 'two' ]
        cmd: echo "{{.ITEM}}" >> out.txt
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "one\ntwo\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

func TestDollarInDotenvPath(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {STAGE: prod}
dotenv: [ '.env.$STAGE' ]
tasks:
  t:
    cmds: [ 'echo "$FROM" > out.txt' ]
`)
	f.write(".env.prod", "FROM=prod\n")
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "prod\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

func TestDollarUnsetIsAnError(t *testing.T) {
	f := loopFixture(t, `version: '3'
tasks:
  t:
    dir: $CHORE_TEST_SURELY_UNSET/x
    cmds: [ 'true' ]
`)
	err := f.mustFail("t", nil, nil)
	if !strings.Contains(err.Error(), "$CHORE_TEST_SURELY_UNSET is not set") {
		t.Errorf("err = %v", err)
	}
}

func TestDollarNonEmptyRefusesEmpty(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {TOKEN: ''}
tasks:
  t:
    env: {TOKEN: '${TOKEN:?put TOKEN in .env}'}
    cmds: [ 'true' ]
`)
	err := f.mustFail("t", nil, nil)
	if !strings.Contains(err.Error(), "$TOKEN: put TOKEN in .env") {
		t.Errorf("err = %v", err)
	}
}

// A shell's text is the shell's: an unset variable there is empty, as always.
func TestDollarInCmdStringIsTheShells(t *testing.T) {
	f := loopFixture(t, `version: '3'
tasks:
  t:
    cmds: [ 'echo "[$CHORE_TEST_SURELY_UNSET]" > out.txt' ]
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "[]\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// ---- What must NOT change -------------------------------------------------

// The real pattern from fs-linux-test-harness: a var holding shell syntax,
// spliced into a cmd string. The var keeps its text; the shell expands it.
func TestDollarVarHoldingShellSyntaxReachesTheShell(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars:
  CACHE: '${CHORE_TEST_SURELY_UNSET:-${CHORE_TEST_ALSO_UNSET:-/fallback}/smoke}'
tasks:
  t:
    cmds: [ 'echo "{{.CACHE}}" > out.txt' ]
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "/fallback/smoke\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// A value a template inserts is data. A secret from a dotenv with a `$` in it,
// a CLI argument, a var: none of them is expanded a second time by chore.
func TestDollarInsertedValueIsData(t *testing.T) {
	f := loopFixture(t, `version: '3'
dotenv: [ '.env' ]
vars: {SUB: '$HOME'}
tasks:
  t:
    dir: 'd{{.SUB}}'
    env:
      SECRET: '{{.DB_PASS}}'
      ARG: '{{.ARG}}'
    cmds: [ 'printf "%s|%s|%s\n" "$SECRET" "$ARG" "$(basename "$PWD")" > ../out.txt' ]
`)
	f.write(".env", "DB_PASS='pa$word'\n")
	f.mkdir("d$HOME")
	f.mustRun("t", nil, map[string]string{"ARG": "$PATH"})
	if got, want := f.read("out.txt"), "pa$word|$PATH|d$HOME\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// The texts a shell runs keep every `$` for that shell: preconditions, status
// checks and env `sh:` scripts, where an unset variable is empty as always.
func TestDollarShellTextsAreTheShells(t *testing.T) {
	f := loopFixture(t, `version: '3'
tasks:
  t:
    preconditions:
      - sh: 'test -z "$CHORE_TEST_SURELY_UNSET"'
    status: [ 'test -n "$CHORE_TEST_SURELY_UNSET"' ]
    env:
      FROM_SH: {sh: 'echo "[$CHORE_TEST_SURELY_UNSET]"'}
    cmds: [ 'echo "$FROM_SH" > out.txt' ]
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "[]\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// The common literal `$`s in an env value survive: a regex anchor, a prompt.
func TestDollarLiteralsInEnvSurvive(t *testing.T) {
	f := loopFixture(t, `version: '3'
tasks:
  t:
    env:
      PATTERN: '^a$|^b$'
      PROMPT: '\w\$ '
      LATER: '${CHORE_TEST_SURELY_UNSET:-x}'
    cmds: [ 'printf "%s|%s|%s\n" "$PATTERN" "$PROMPT" "$LATER" > out.txt' ]
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "^a$|^b$|\\w\\$ |${CHORE_TEST_SURELY_UNSET:-x}\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// A `for:` over a variable walks the variable's items as they are: a list var
// is a `vars:` value, and keeps its `$`.
func TestDollarForOverAVarIsNotExpanded(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars:
  ITEMS: [ '$CHORE_TEST_SURELY_UNSET' ]
tasks:
  t:
    cmds:
      - for: {var: ITEMS}
        cmd: echo {{quote .ITEM}} > out.txt
`)
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "$CHORE_TEST_SURELY_UNSET\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// An argv word was already expanded by chore (no shell sees it unquoted), and an
// argument inserted into it is data. Unchanged; only `${X:?}` is new there.
func TestDollarInArgv(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {WHO: world}
tasks:
  t:
    cmds:
      - [ sh, -c, 'echo "$0 $1" > out.txt', '$WHO', '{{.ARG}}' ]
`)
	f.mustRun("t", nil, map[string]string{"ARG": "$HOME"})
	if got, want := f.read("out.txt"), "world $HOME\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

// ---- What changed, on purpose ---------------------------------------------

// env: PATH: '$PATH:…' used to hand the child the literal text `$PATH:/opt/x`,
// which broke every command it ran. It now extends the inherited PATH.
func TestDollarEnvExtendsInheritedPath(t *testing.T) {
	f := loopFixture(t, `version: '3'
tasks:
  t:
    env: {PATH: '$PATH:/opt/chore-test'}
    cmds: [ 'echo "$PATH" > out.txt' ]
`)
	f.mustRun("t", nil, nil)
	got := strings.TrimSpace(f.read("out.txt"))
	if !strings.HasSuffix(got, ":/opt/chore-test") || strings.Contains(got, "$PATH") {
		t.Errorf("PATH = %q, want the inherited one plus :/opt/chore-test", got)
	}
}

// `?` still marks a dotenv optional when its path names a variable: the one that
// exists is loaded, the one that does not is skipped.
func TestDollarOptionalDotenvPath(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {STAGE: prod, OTHER: dev}
dotenv: [ '?.env.$STAGE', '?.env.$OTHER' ]
tasks:
  t:
    cmds: [ 'echo "[$FROM]" > out.txt' ]
`)
	f.write(".env.prod", "FROM=prod\n")
	f.mustRun("t", nil, nil)
	if got, want := f.read("out.txt"), "[prod]\n"; got != want {
		t.Errorf("out.txt = %q, want %q", got, want)
	}
}

func TestDollarInArgvRefusesEmpty(t *testing.T) {
	f := loopFixture(t, `version: '3'
vars: {WHO: ''}
tasks:
  t:
    cmds:
      - [ echo, '${WHO:?}' ]
`)
	err := f.mustFail("t", nil, nil)
	mustContain(t, err.Error(), "$WHO is empty", "error")
}

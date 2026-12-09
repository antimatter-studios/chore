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

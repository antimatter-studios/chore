package run

import (
	"testing"

	"github.com/antimatter-studios/chore/internal/chorefile"
)

// TestGroupAddressAndInvokedAs pins the three address variables a task can read:
// GROUP, ADDRESS and INVOKED_AS. TASK is deliberately not asserted here, because
// its value does not change: it stays the task's own name. These tests exist to
// prove the new names are present, spelled correctly, and computed from the name
// the caller used.
//
// The probe prints each variable with a sentinel around a possibly empty value so
// a test can tell "empty" from "the variable was never provided", the same way a
// user would with `echo "[$GROUP]"`.
func TestGroupAddressAndInvokedAs(t *testing.T) {
	const probe = `printf '<%s>|<%s>|<%s>' '{{.GROUP}}' '{{.ADDRESS}}' '{{.INVOKED_AS}}' > out.txt`

	t.Run("namespaced task", func(t *testing.T) {
		// "db:backup:run" lives in the group "db:backup": the cut is at the
		// LAST colon, so a nested group keeps every segment before the task.
		f := newFixture(t, nil, map[string]*chorefile.Task{
			"db:backup:run": {Cmds: cmds(probe)},
		})
		f.mustRun("db:backup:run", nil, nil)
		if got, want := f.read("out.txt"), "<db:backup>|<db:backup:run>|<db:backup:run>"; got != want {
			t.Errorf("GROUP|ADDRESS|INVOKED_AS = %q, want %q", got, want)
		}
	})

	t.Run("root task has no group", func(t *testing.T) {
		// A name with no colon is in no group at all, so GROUP is empty rather
		// than the task's own name or a stray separator.
		f := newFixture(t, nil, map[string]*chorefile.Task{
			"build": {Cmds: cmds(probe)},
		})
		f.mustRun("build", nil, nil)
		if got, want := f.read("out.txt"), "<>|<build>|<build>"; got != want {
			t.Errorf("GROUP|ADDRESS|INVOKED_AS = %q, want %q", got, want)
		}
	})

	t.Run("invoked as is the spelling typed", func(t *testing.T) {
		// A task reached by an ALIAS reports the spelling the user typed as
		// INVOKED_AS, while ADDRESS and TASK stay the task's own name. The
		// loader registers every alias as a key of the project's task map, so
		// that is how the fixture builds it: same task, second key.
		f := newFixture(t, nil, map[string]*chorefile.Task{
			"db:backup:run": {Cmds: cmds(probe)},
		})
		f.r.Project.Tasks["b"] = f.r.Project.Tasks["db:backup:run"]
		f.mustRun("b", nil, nil)
		if got, want := f.read("out.txt"), "<db:backup>|<db:backup:run>|<b>"; got != want {
			t.Errorf("GROUP|ADDRESS|INVOKED_AS = %q, want %q", got, want)
		}
	})
}

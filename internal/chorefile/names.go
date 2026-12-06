package chorefile

import (
	"errors"
	"strings"
)

// CheckGroupName keeps one group's name to a single segment. It says nothing
// about a TASK name, which may contain both `:` and `.` as it always has.
//
// A colon separates an address and a dot is how an address is spelled on the
// command line, so a name containing either cannot be told apart from a nested
// group: `a:b` and a group literally called `a.b` are the same spelling.
// Nesting is what `parent:` is for, so a name is one word.
func CheckGroupName(name string) error {
	switch {
	case name == "":
		return errors.New("has no name")
	case strings.ContainsAny(name, ":\t "):
		return errors.New("may not contain a colon, a space, or a tab")
	case strings.Contains(name, "."):
		return errors.New("may not contain a dot — a dot separates an address, so a group name is one segment")
	}
	return nil
}

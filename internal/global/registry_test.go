package global

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/antimatter-studios/chore/internal/chorefile"
)

func TestCheckName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"agents", true},
		{"antimatter-vps", true},
		{"", false},
		{"a:b", false},
		{"a b", false},
		{"a\tb", false},
		{"a.b", false},
	} {
		if err := checkName(tc.name); (err == nil) != tc.ok {
			t.Errorf("checkName(%q) = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// `~`, $VARS, and a relative path all mean one place, however chore was
// started: the config's own directory is the base.
func TestExpandPathResolvesAgainstTheConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GROUP_ROOT", "/from/env")
	base := filepath.Join(home, "config")

	for _, tc := range []struct{ in, want string }{
		{"~/projects/x.yml", filepath.Join(home, "projects/x.yml")},
		{"$GROUP_ROOT/x.yml", "/from/env/x.yml"},
		{"relative/x.yml", filepath.Join(base, "relative/x.yml")},
		{"/absolute/x.yml", "/absolute/x.yml"},
	} {
		if got := expandPath(tc.in, base); got != tc.want {
			t.Errorf("expandPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// registry points XDG_CONFIG_HOME at a temp tree with this config.yaml, and
// returns a Set whose global.d is empty.
func registry(t *testing.T, body string) *Set {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	dir := filepath.Join(xdg, "chore", "global.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "chore", "config.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Set{Dir: dir, Namespaces: map[string]*chorefile.Project{}}
}

func TestAttachRegistryLoadsAFile(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "chores.yml")
	if err := os.WriteFile(path, []byte("tasks:\n  next:\n    cmd: echo next\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// `version:` and `config:` are accepted: chore reads only its own section.
	set := registry(t, "version: '1'\nconfig:\n  theme: dark\nglobal:\n  demo:\n    file: "+path+"\n")

	if err := AttachRegistry(set); err != nil {
		t.Fatal(err)
	}
	if _, ok := set.Namespaces["demo"]; !ok {
		t.Fatalf("demo did not load: %+v", set.Registered)
	}
	if st := set.Registered["demo"]; st.Problem != "" || st.Path != path {
		t.Errorf("demo state = %+v, want loaded at %s", st, path)
	}
}

func TestAttachRegistryRefusesAnUnknownKey(t *testing.T) {
	set := registry(t, "global:\n  demo:\n    files: x\n")
	err := AttachRegistry(set)
	if err == nil || !strings.Contains(err.Error(), "files") {
		t.Fatalf("err = %v, want an unknown `files` key", err)
	}
}

func TestAttachRegistryNeedsAFile(t *testing.T) {
	set := registry(t, "global:\n  demo: {}\n")
	err := AttachRegistry(set)
	if err == nil || !strings.Contains(err.Error(), "needs `file:`") {
		t.Fatalf("err = %v, want `file:` required", err)
	}
}

func TestAttachRegistryRecordsAMissingFile(t *testing.T) {
	set := registry(t, "global:\n  gone:\n    file: /nonexistent/x.yml\n")
	if err := AttachRegistry(set); err != nil {
		t.Fatal(err)
	}
	st := set.Registered["gone"]
	if st.Problem != "missing" {
		t.Errorf("state = %+v, want missing", st)
	}
	if _, ok := set.Namespaces["gone"]; ok {
		t.Error("a missing group must not be in Namespaces")
	}
}

func TestAttachRegistryRecordsABrokenFile(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "chores.yml")
	if err := os.WriteFile(path, []byte("tasks:\n  t:\n    route: nope\n    cmd: echo x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	set := registry(t, "global:\n  broken:\n    file: "+path+"\n")
	if err := AttachRegistry(set); err != nil {
		t.Fatal(err)
	}
	if st := set.Registered["broken"]; st.Problem != "broken" || st.Detail == "" {
		t.Errorf("state = %+v, want broken with a detail", st)
	}
	if _, ok := set.Namespaces["broken"]; ok {
		t.Error("a broken group must not be in Namespaces")
	}
}

func TestAttachRegistryRefusesANameGlobalDClaims(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "chores.yml")
	if err := os.WriteFile(path, []byte("tasks:\n  next:\n    cmd: echo next\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	set := registry(t, "global:\n  agents:\n    file: "+path+"\n")
	set.Namespaces["agents"] = &chorefile.Project{Root: &chorefile.File{Path: "/global.d/agents.yaml"}}

	err := AttachRegistry(set)
	if err == nil || !strings.Contains(err.Error(), "cannot share a name") {
		t.Fatalf("err = %v, want the name refused", err)
	}
}

func TestProblemOfMatchesTheGroupAndItsChildren(t *testing.T) {
	set := &Set{
		Namespaces: map[string]*chorefile.Project{},
		Registered: map[string]State{"gone": {Problem: "missing", Path: "/x"}},
	}

	for _, input := range []string{"global.gone", "global.gone.status", "global.gone."} {
		name, st, ok := set.ProblemOf(input)
		if !ok || name != "gone" || st.Problem != "missing" {
			t.Errorf("ProblemOf(%q) = %q %+v %v", input, name, st, ok)
		}
	}
	if _, _, ok := set.ProblemOf("global.other"); ok {
		t.Error("ProblemOf matched an unrelated name")
	}
}

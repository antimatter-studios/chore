package global

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/loader"
	"gopkg.in/yaml.v3"
)

// ConfigPath is the file that says which groups are registered, and where they
// come from. It sits beside global.d under the same XDG directory, so one rule
// finds both:
//
//	$XDG_CONFIG_HOME/chore/config.yaml
//	$XDG_CONFIG_HOME/chore/global.d/          (or ~/.config/chore/…)
func ConfigPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dir), "config.yaml"), nil
}

// config is the part of the file this package reads. `config:` is the user's
// own and chore leaves it alone, so the struct names it to accept it without
// decoding it.
type config struct {
	Version string                  `yaml:"version"`
	Config  map[string]any          `yaml:"config"`
	Global  map[string]registration `yaml:"global"`
	// Alias is a second name for the global root itself, so `g.a` can mean
	// `global.agents`: the root is a group, and this is where it is named.
	Alias string `yaml:"alias"`
}

// registration is one group's source. `dir:` is not accepted yet: a group name
// with a dot in it would be ambiguous with a nested address, and nesting is what
// `parent:` is for.
type registration struct {
	File string `yaml:"file"`
	// Frozen is the content hash this group is accepted at, recorded by
	// `--freeze`. An entry without one is live: whatever the files say now is
	// what runs. With one, a mismatch is a state the listing shows and only
	// the invocation that needs the group fails on.
	Frozen string `yaml:"frozen"`
	// Disabled records that the project at File was OFFERED and declined, so
	// it is not offered again. Keyed on the resolved path, so moving the
	// project asks once more, and `--register` re-opens it — a refusal must
	// not be permanent, or the answer could never be changed.
	Disabled bool `yaml:"disabled"`
}

// State is how one registered group loaded. A group under global.d has no
// State: it is strict, and a file there that fails to load is an error for the
// whole run. A registered file belongs to another project, so failing to load
// is a state to show rather than a reason to take the machine's tasks away.
type State struct {
	Path    string // absolute path the entry resolves to
	Problem string // a word for a listing: "missing", "unreadable", "broken"
	Detail  string // why, when Problem is not empty
}

// AttachRegistry reads config.yaml and adds every registered group to set.
//
// A group that cannot be loaded is recorded in set.Registered with its problem
// and left out of set.Namespaces, so unrelated tasks still run. The failure
// then lands on the invocation that needs it — see ProblemOf — instead of on
// every `chore` on the machine.
//
// Registration itself is never written here: a project cannot add itself, and
// only the user's own config says what is installed.
func AttachRegistry(set *Set) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	if set.Registered == nil {
		set.Registered = map[string]State{}
	}
	cfg, err := readConfig()
	if err != nil || cfg == nil {
		return err
	}
	set.Alias = cfg.Alias

	base := filepath.Dir(path)
	for _, name := range slices.Sorted(maps.Keys(cfg.Global)) {
		if err := set.attach(path, base, name, cfg.Global[name]); err != nil {
			return err
		}
	}
	return nil
}

// RootAlias is the config's `alias:` — a second name for the global root, so
// `g.a` can mean `global.agents`. Read on its own, without loading any group,
// because the command line needs it before it knows what is installed.
func RootAlias() (string, error) {
	cfg, err := readConfig()
	if err != nil || cfg == nil {
		return "", err
	}
	return cfg.Alias, nil
}

// readConfig is config.yaml as a struct, or nil when there is none.
func readConfig() (*config, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var cfg config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (s *Set) attach(configPath, base, name string, reg registration) error {
	if err := checkName(name); err != nil {
		return fmt.Errorf("%s: global %q %w", configPath, name, err)
	}
	if reg.File == "" {
		return fmt.Errorf("%s: global %q needs `file:`", configPath, name)
	}
	path := expandPath(reg.File, base)
	if reg.Disabled {
		// A refusal, remembered. The group is not loaded at all: it is not
		// installed, and the entry only says the offer was made and declined.
		s.Registered[name] = State{Path: path, Problem: "declined", Detail: fmt.Sprintf(
			"you declined to register this project; `chore --register %s --as %s` re-opens it", path, name)}
		return nil
	}
	if other, dup := s.Namespaces[name]; dup {
		// Two sources claiming one address is the kind of thing that depends on
		// read order and is impossible to debug later. Name both.
		return fmt.Errorf("%s: global %q is already %s — a registered group and a file\n"+
			"under global.d cannot share a name; remove one", configPath, name, other.Root.Path)
	}
	if _, err := os.Stat(path); err != nil {
		s.Registered[name] = State{Path: path, Problem: problem(err), Detail: err.Error()}
		return nil
	}
	p, err := loader.LoadGlobal(path, name)
	if err != nil {
		s.Registered[name] = State{Path: path, Problem: "broken", Detail: err.Error()}
		return nil
	}
	// A frozen group is accepted only at the content it was recorded at. The
	// mismatch is a STATE, not an error: globals are attached to every run, so a
	// failure here would take every task on the machine away because somebody
	// edited an unrelated repository. The failure lands on the invocation that
	// needs it — see ProblemOf.
	if reg.Frozen != "" {
		got, err := Hash(p)
		switch {
		case err != nil:
			s.Registered[name] = State{Path: path, Problem: "unreadable", Detail: err.Error()}
			return nil
		case got != reg.Frozen:
			s.Registered[name] = State{Path: path, Problem: "frozen-mismatch", Detail: fmt.Sprintf(
				"recorded %s, the files are now %s — `chore --freeze %s` accepts the change", reg.Frozen, got, name)}
			return nil
		}
	}
	s.Namespaces[name] = p
	s.Registered[name] = State{Path: path}
	return nil
}

// Hash is the content of one group's LOAD CLOSURE: every file the loader read
// for it, root and includes, by relative path.
//
// The root file alone is not enough. `loader.LoadGlobal` follows `includes:`, so
// a frozen root still changes behaviour when an included file changes — the hash
// would be a promise about one file and a claim about a group. What it does NOT
// cover is anything a `cmd:` runs: a `./script.sh` beside the file is outside
// the closure, and a `git:` entry with a resolved sha is the way to cover a
// whole tree.
func Hash(p *chorefile.Project) (string, error) {
	rootDir := filepath.Dir(p.Root.Path)
	sum := sha256.New()
	for _, ns := range slices.Sorted(maps.Keys(p.Files)) {
		f := p.Files[ns]
		data, err := os.ReadFile(f.Path)
		if err != nil {
			return "", fmt.Errorf("hashing %s: %w", f.Path, err)
		}
		rel, err := filepath.Rel(rootDir, f.Path)
		if err != nil {
			rel = f.Path
		}
		// The path and the length are hashed too, so a file moved or renamed
		// within the closure changes the hash rather than sliding past it.
		fmt.Fprintf(sum, "%s\x00%d\x00", rel, len(data))
		sum.Write(data)
	}
	return "sha256:" + hex.EncodeToString(sum.Sum(nil)), nil
}

// Disable remembers that the project at file was offered as name and declined.
//
// Keyed on the resolved path, so moving the project asks once more, and
// `--register` re-opens it: a refusal must not be permanent, or the answer
// could never be changed.
func Disable(name, file string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return editConfig(func(root *yaml.Node) error {
		global := ensureMapping(root, "global")
		if node, ok := mapValue(global, name); ok && node != nil {
			if _, declined := mapValue(node, "disabled"); declined {
				setMapValue(node, "file", &yaml.Node{Kind: yaml.ScalarNode, Value: file})
				return nil
			}
			return fmt.Errorf("%q is already registered, so there is nothing to decline", name)
		}
		setMapValue(global, name, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "file"},
			{Kind: yaml.ScalarNode, Value: file},
			{Kind: yaml.ScalarNode, Value: "disabled"},
			{Kind: yaml.ScalarNode, Value: "true"},
		}})
		return nil
	})
}

// Freeze records the group's current content in config.yaml, so it is accepted
// at exactly these bytes. Running it again is how a wanted change is accepted:
// re-freezing is the review point, and it is deliberate rather than automatic.
func Freeze(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	cfg, err := readConfig()
	if err != nil {
		return err
	}
	if cfg == nil {
		return fmt.Errorf("%q is not registered", name)
	}
	reg, ok := cfg.Global[name]
	if !ok {
		return fmt.Errorf("%q is not registered", name)
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	// Refused when the file does not load: recording a hash for a group that is
	// broken would freeze a state nobody can reach, and the next fix would look
	// like a mismatch rather than the fix it is.
	p, err := loader.LoadGlobal(expandPath(reg.File, filepath.Dir(path)), name)
	if err != nil {
		return fmt.Errorf("%q cannot be frozen: %w", name, err)
	}
	hash, err := Hash(p)
	if err != nil {
		return err
	}
	return editConfig(func(root *yaml.Node) error {
		global, ok := mapValue(root, "global")
		if !ok || global == nil || global.Kind != yaml.MappingNode {
			return fmt.Errorf("%q is not registered", name)
		}
		entry, ok := mapValue(global, name)
		if !ok || entry == nil || entry.Kind != yaml.MappingNode {
			return fmt.Errorf("%q is not registered", name)
		}
		setMapValue(entry, "frozen", &yaml.Node{Kind: yaml.ScalarNode, Value: hash})
		return nil
	})
}

// checkName keeps a registered group's name to one segment. See
// chorefile.CheckGroupName: a task name is untouched.
func checkName(name string) error { return chorefile.CheckGroupName(name) }

// problem turns a read failure into a word, so a listing stays one line.
func problem(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	}
	return "unreadable"
}

// expandPath resolves `~`, $VARS, and a relative path against the config's own
// directory, so the file means the same thing however chore was started.
func expandPath(path, base string) string {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	path = os.ExpandEnv(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	return filepath.Clean(path)
}

// ProblemOf finds a degraded registered group behind an address, so the error
// names the group and says why instead of "no task". It matches the group and
// anything below it: `global.gone` and `global.gone.status` both report gone.
func (s *Set) ProblemOf(input string) (string, State, bool) {
	input = strings.TrimSuffix(input, ".")
	for _, name := range slices.Sorted(maps.Keys(s.Registered)) {
		st := s.Registered[name]
		if st.Problem == "" {
			continue
		}
		address := strings.ReplaceAll(chorefile.GlobalPrefix+name, ":", ".")
		if input == address || strings.HasPrefix(input, address+".") {
			return name, st, true
		}
	}
	return "", State{}, false
}

// Register records one group in config.yaml.
//
// The file must load before it is written, so a broken taskfile cannot become a
// group that answers "broken" for ever, and a name global.d already claims is
// refused here rather than at load: two sources for one address would otherwise
// be decided by read order.
//
// The config is edited as a YAML tree, not re-encoded from a struct, so the
// comments and the sections chore does not read survive the edit.
func Register(name, file, globalDir string) error {
	if err := checkName(name); err != nil {
		return err
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return fmt.Errorf("%s is a directory — `--register` names a taskfile", abs)
	}
	if _, err := loader.LoadGlobal(abs, name); err != nil {
		return fmt.Errorf("%s cannot be registered as %q: %w", abs, name, err)
	}
	dir := globalDir
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !isNamespaceFile(e.Name()) {
				continue
			}
			if strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())) == name {
				return fmt.Errorf("%q is already %s — a registered group and a file under global.d cannot share a name; remove one",
					name, filepath.Join(dir, e.Name()))
			}
		}
	}
	return editConfig(func(root *yaml.Node) error {
		global := ensureMapping(root, "global")
		if node, ok := mapValue(global, name); ok && node != nil {
			// A DECLINED entry is re-opened rather than refused: that is how
			// the question is asked again — `--register` is the same answer
			// as pressing y, without waiting for the project to move.
			if _, declined := mapValue(node, "disabled"); declined {
				deleteMapValue(node, "disabled")
				setMapValue(node, "file", &yaml.Node{Kind: yaml.ScalarNode, Value: abs})
				return nil
			}
			return fmt.Errorf("%q is already registered; `--unregister %s` first", name, name)
		}
		setMapValue(global, name, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "file"},
			{Kind: yaml.ScalarNode, Value: abs},
		}})
		return nil
	})
}

// Unregister removes one group from config.yaml.
func Unregister(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return editConfig(func(root *yaml.Node) error {
		global, ok := mapValue(root, "global")
		if !ok || global == nil || global.Kind != yaml.MappingNode {
			return fmt.Errorf("%q is not registered", name)
		}
		if !deleteMapValue(global, name) {
			return fmt.Errorf("%q is not registered", name)
		}
		return nil
	})
}

// editConfig reads config.yaml as a YAML tree, applies edit, and writes it back
// through a temporary file in the same directory, so a failure cannot truncate
// the user's config.
func editConfig(edit func(*yaml.Node) error) error {
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	doc := &yaml.Node{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(bytes.TrimSpace(data)) > 0 {
			if err := yaml.Unmarshal(data, doc); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if len(doc.Content) == 0 {
		doc = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: the top level is not a mapping", path)
	}
	if err := edit(root); err != nil {
		return err
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// mapValue finds a key in a mapping node. ok is false when the key is absent; a
// present key with a null value returns a nil node and ok true.
func mapValue(parent *yaml.Node, key string) (*yaml.Node, bool) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			return parent.Content[i+1], true
		}
	}
	return nil, false
}

// ensureMapping returns the mapping under key, replacing a null or a scalar with
// an empty mapping, and creating the key when it is absent.
func ensureMapping(parent *yaml.Node, key string) *yaml.Node {
	if node, ok := mapValue(parent, key); ok {
		if node == nil || node.Kind != yaml.MappingNode {
			parent.Content = removeKey(parent, key)
			parent.Content = append(parent.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: key},
				&yaml.Node{Kind: yaml.MappingNode})
			return parent.Content[len(parent.Content)-1]
		}
		return node
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key},
		&yaml.Node{Kind: yaml.MappingNode})
	return parent.Content[len(parent.Content)-1]
}

func setMapValue(parent *yaml.Node, key string, value *yaml.Node) {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content[i+1] = value
			return
		}
	}
	parent.Content = append(parent.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key}, value)
}

func deleteMapValue(parent *yaml.Node, key string) bool {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
			return true
		}
	}
	return false
}

func removeKey(parent *yaml.Node, key string) []*yaml.Node {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			return append(parent.Content[:i], parent.Content[i+2:]...)
		}
	}
	return parent.Content
}

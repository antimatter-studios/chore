package tmpl

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/antimatter-studios/chore/internal/chorefile"
	"github.com/antimatter-studios/chore/internal/graph"
)

// funcs is the whole function set: Go's builtins plus `default` and `quote`.
//
// rest-mail's Taskfiles call `default` 216 times and no other function, so there
// is no sprig here, no seam for it to creep in later, and no third-party
// function semantics to stay compatible with. `quote` is chore's own.
var funcs = template.FuncMap{"default": defaultFn, "quote": quoteFn}

// quoteFn implements `quote v`: v as ONE shell word, single-quoted, so the
// shell running the script hands it to the program exactly as it is — spaces,
// quotes, brackets and `$` included.
//
// A list is the exception, and it never reaches here as one: templates see every
// variable as its string form, so `{{quote .HOSTS}}` is rewritten before it
// runs (see quoteLists) to quote each item on its own. What arrives here is
// always a single value.
func quoteFn(v any) string {
	return shellQuote(fmt.Sprint(v))
}

// shellQuote single-quotes s for a POSIX shell. Inside single quotes nothing is
// special except the quote itself, which is closed, escaped and reopened.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteWords quotes each word on its own and joins them with spaces: what a
// shell splits back into exactly those words. No words is the empty string —
// no arguments — rather than a pair of quotes, which would be one empty argument.
func quoteWords(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = shellQuote(w)
	}
	return strings.Join(quoted, " ")
}

// defaultFn implements `default d v` — v unless v is empty, in which case d.
//
// The default comes first because the pipeline form is what Taskfiles use:
// `{{.CONFIG | default "restmail.test"}}` appends the value as the last
// argument. `{{default "restmail.test" .CONFIG}}` works too, for free.
func defaultFn(def, v any) any {
	if isEmpty(v) {
		return def
	}
	return v
}

// isEmpty reports whether a value should fall back to the default.
//
// Deliberately narrower than sprig's `default`: numbers and booleans are never
// empty here. Scope values are strings, so a variable set to "0" or "false" is
// something the author wrote on purpose, and swapping it for the default would
// be exactly the sort of quiet wrong answer this program exists to remove.
func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.String, reflect.Slice, reflect.Map, reflect.Array:
		return rv.Len() == 0
	case reflect.Pointer, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

// Render renders text as a Go template against the flattened scope.
//
// Reading an undefined variable yields the empty string instead of an error
// (missingkey=zero), which is what Taskfiles assume: `{{.X | default "y"}}` is
// written precisely because X often does not exist. `requires:` is where a
// missing value is supposed to become an error.
//
// Render reads the scope and nothing else — no clock, no environment lookup, no
// mutation — so the same scope and text always give the same output.
func (s *Scope) Render(text string) (string, error) {
	if !strings.Contains(text, "{{") {
		// Most commands, paths and globs contain no actions at all. A
		// 3,000-line Taskfile renders thousands of such strings per run, and
		// parsing every one of them is pure waste.
		return text, nil
	}
	t, err := parseTemplate(text)
	if err != nil {
		return "", err
	}
	s.quoteLists(t.Tree.Root)
	data, trees := s.data(rootNames(t))
	if trees {
		// A file variable is in scope, so the data is a map[string]any. Every
		// root name the template reads is present (data fills the unset ones
		// with ""), so the only key that can still be missing is one inside a
		// file — and a key the file does not have is an error naming it, not an
		// empty string: a typo in `{{.HOMELAB.lan.hots}}` must not ssh to "".
		// `index` still probes an optional key without failing.
		t = t.Option("missingkey=error")
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("rendering template %q: %w", text, err)
	}
	return b.String(), nil
}

// rootNames is every top-level variable a parsed template reads: {{.X}},
// {{.X.y}} and {{$.X}}. A name read inside `range` or `with` is included too,
// which only ever adds an unused empty entry.
func rootNames(t *template.Template) []string {
	var names []string
	walk(t.Tree.Root, func(n parse.Node) {
		switch n := n.(type) {
		case *parse.FieldNode:
			if len(n.Ident) > 0 {
				names = append(names, n.Ident[0])
			}
		case *parse.VariableNode:
			if len(n.Ident) > 1 && n.Ident[0] == "$" {
				names = append(names, n.Ident[1])
			}
		}
	})
	return names
}

// parseTemplate parses with the one function set and the one missing-key policy,
// so parsing for dependency analysis cannot disagree with parsing for output.
func parseTemplate(text string) (*template.Template, error) {
	t, err := template.New("chore").Funcs(funcs).Option("missingkey=zero").Parse(text)
	if err != nil {
		return nil, fmt.Errorf("parsing template %q: %w", text, err)
	}
	return t, nil
}

// Capturer runs a shell script and returns its stdout.
//
// internal/shell.Shell satisfies it. Taking an interface keeps this package
// independent of the shell implementation — and lets its tests run without a
// shell at all.
type Capturer interface {
	Capture(ctx context.Context, script string) (string, error)
}

// Resolve turns a Taskfile `vars:` block into concrete values.
//
// Per variable: if Sh is set, the script is rendered, run, and its trimmed
// stdout becomes the value; otherwise Value is rendered. Sh wins if both are
// set, because a var that names a command clearly meant to run it.
//
// Variables may reference each other, and YAML mappings decode into Go maps,
// which have no order. Rather than invent one, Resolve makes repeated passes:
// each pass resolves every variable that does not reference a still-unresolved
// variable of the same block, and whatever a pass resolves is visible to the
// next one. A pass that resolves nothing means everything left is waiting on
// something left — a cycle — reported with the names involved. Each pass
// resolves at least one variable, so there are at most len(vars) passes; within
// a pass, names are visited in sorted order so output and error messages are
// deterministic.
//
// A variable may reference its own name (PATH: "{{.PATH}}:/opt/bin"); that reads
// the inherited value from the scope and is not a cycle.
//
// The receiver is not modified: values land in a child scope and are returned as
// a map for the caller to Push as its own layer.
//
// A list or map var comes back as its string form. ResolveValues keeps it whole.
func (s *Scope) Resolve(ctx context.Context, vars map[string]chorefile.Var, cap Capturer) (map[string]string, error) {
	values, err := s.ResolveValues(ctx, vars, cap)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = v.String()
	}
	return out, nil
}

// ResolveValues is Resolve for a block whose lists and maps must survive into the
// scope — a file's or a task's own `vars:`, which is where a `for:` finds them.
// Each list item and map value is rendered on its own, against the same scope a
// string var would be.
func (s *Scope) ResolveValues(ctx context.Context, vars map[string]chorefile.Var, cap Capturer) (map[string]Value, error) {
	return s.resolveValues(ctx, vars, cap, false)
}

// ResolveEnv is Resolve for an `env:` block, whose values chore hands to the
// child process itself: `$VAR` in a value is expanded here, in the task's scope,
// because no shell will see it before the child does. A `sh:` env value is a
// script, and its `$` stays the shell's.
//
// A `vars:` block is NOT expanded: a var is an indirection that may feed a shell
// or a path, so no one environment is right for it where it is written.
func (s *Scope) ResolveEnv(ctx context.Context, vars map[string]chorefile.Var, cap Capturer) (map[string]string, error) {
	values, err := s.resolveValues(ctx, vars, cap, true)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = v.String()
	}
	return out, nil
}

func (s *Scope) resolveValues(ctx context.Context, vars map[string]chorefile.Var, cap Capturer, expand bool) (map[string]Value, error) {
	out := make(map[string]Value, len(vars))
	if len(vars) == 0 {
		return out, nil
	}

	// The dependency graph is checked BEFORE anything is resolved, which is a
	// change in behaviour and the point of it: the loop below discovers a cycle
	// only when a pass makes no progress, and an unrelated but resolvable `sh:`
	// var has already been run for its side effects by then. A cycle is a
	// mistake in the file, so nothing should happen because of it.
	g := graph.New()
	for _, name := range graph.Sorted(vars) {
		g.Describe("var:"+name, name)
		refs, err := varReferences(vars[name], expand)
		if err != nil {
			return nil, fmt.Errorf("var %s: %w", name, err)
		}
		for _, r := range refs {
			// A var may reference its own name to read the inherited value from
			// the scope below, which is not a cycle.
			if r == name {
				continue
			}
			if _, ours := vars[r]; ours {
				g.Edge("var:"+name, "var:"+r)
			}
		}
	}
	if err := g.Check(); err != nil {
		return nil, fmt.Errorf("variable dependency %w", err)
	}

	// cur carries the values resolved so far, without touching s.
	cur := s.Push(nil)
	pending := make(map[string]bool, len(vars))
	for name := range vars {
		pending[name] = true
	}

	for len(pending) > 0 {
		progressed := false
		for _, name := range slices.Sorted(maps.Keys(pending)) {
			refs, err := varReferences(vars[name], expand)
			if err != nil {
				return nil, fmt.Errorf("var %s: %w", name, err)
			}
			if waitingOn(refs, name, pending) {
				continue
			}

			val, err := cur.resolveOne(ctx, vars[name], cap, expand)
			if err != nil {
				return nil, fmt.Errorf("var %s: %w", name, err)
			}

			cur.SetValue(name, val)
			out[name] = val
			delete(pending, name)
			progressed = true
		}
		if !progressed {
			// Unreachable: the graph above has already refused every cycle. A
			// guard rather than a panic, because being wrong about that should
			// not take the program down.
			return nil, fmt.Errorf("variable dependency cycle among %s", strings.Join(slices.Sorted(maps.Keys(pending)), ", "))
		}
	}
	return out, nil
}

// resolveOne renders one var against s: each element of a collection, or the
// var's text — running it, for `sh:`.
func (s *Scope) resolveOne(ctx context.Context, v chorefile.Var, cap Capturer, expand bool) (Value, error) {
	if v.File != "" {
		path, err := s.Render(v.File)
		if err != nil {
			return Value{}, err
		}
		dir, _ := s.Get("TASKFILE_DIR")
		return FileValue(path, v.FileFormat, dir)
	}
	switch v.Kind {
	case chorefile.VarList:
		items, err := s.renderEach(v.List)
		if err != nil {
			return Value{}, err
		}
		return ListValue(items), nil
	case chorefile.VarMap:
		keys := make([]string, len(v.Map))
		texts := make([]string, len(v.Map))
		for i, e := range v.Map {
			keys[i], texts[i] = e.Key, e.Value
		}
		values, err := s.renderEach(texts)
		if err != nil {
			return Value{}, err
		}
		return MapValue(keys, values), nil
	}

	text, isSh := source(v)
	if expand && !isSh {
		var err error
		if text, err = ExpandOutsideTemplates("value", text, s.Get); err != nil {
			return Value{}, err
		}
	}
	val, err := s.Render(text)
	if err != nil {
		return Value{}, err
	}
	if isSh {
		if cap == nil {
			return Value{}, fmt.Errorf("sh: %q needs a shell but none was provided", val)
		}
		stdout, err := cap.Capture(ctx, val)
		if err != nil {
			return Value{}, fmt.Errorf("sh: %q: %w", val, err)
		}
		// Trim again even though Capturer is documented to trim: a
		// variable holding a stray newline poisons every command it is
		// interpolated into, and that is not worth trusting to an
		// implementation detail.
		val = strings.TrimSpace(stdout)
	}
	return StringValue(val), nil
}

// renderEach renders every text against s, in order.
func (s *Scope) renderEach(texts []string) ([]string, error) {
	out := make([]string, len(texts))
	for i, text := range texts {
		r, err := s.Render(text)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

// varReferences returns the variable names a var reads, across every element of
// a collection.
func varReferences(v chorefile.Var, expand bool) ([]string, error) {
	var texts, out []string
	switch v.Kind {
	case chorefile.VarList:
		texts = v.List
	case chorefile.VarMap:
		for _, e := range v.Map {
			texts = append(texts, e.Value)
		}
	default:
		text, isSh := source(v)
		texts = []string{text}
		if expand && !isSh {
			// `$NAME` reads a sibling as surely as `{{.NAME}}` does, so it orders
			// the block the same way.
			out = append(out, dollarNames(text)...)
		}
	}
	for _, text := range texts {
		refs, err := references(text)
		if err != nil {
			return nil, err
		}
		out = append(out, refs...)
	}
	return out, nil
}

// source returns the template to render for a var, and whether it is a script.
func source(v chorefile.Var) (text string, isSh bool) {
	if v.File != "" {
		return v.File, false
	}
	if v.Sh != "" {
		return v.Sh, true
	}
	return v.Value, false
}

// waitingOn reports whether text reads a variable of the same block that has not
// been resolved yet. A reference to the variable's own name does not count: it
// reads the inherited value, which is already available.
func waitingOn(refs []string, self string, pending map[string]bool) bool {
	for _, r := range refs {
		if r != self && pending[r] {
			return true
		}
	}
	return false
}

// references returns the variable names text reads: the first identifier of each
// field node, so {{.CONFIG}} yields CONFIG.
//
// It parses rather than pattern-matches, so text merely passed through to
// another program is not mistaken for a reference. Taskfiles wrap another
// program's templates in a raw string — {{`{{.Names}}`}} for `docker --format` —
// and a scan for `.Ident` would read that as a dependency and could invent a
// cycle out of two variables that never reference each other. Indirect reads
// ({{index . "CONFIG"}}) are not detected; nothing does that, and the cost of
// missing one is a value resolving in the wrong order, not a crash.
func references(text string) ([]string, error) {
	if !strings.Contains(text, "{{") {
		return nil, nil
	}
	t, err := parseTemplate(text)
	if err != nil {
		return nil, err
	}
	var names []string
	seen := map[string]bool{}
	walk(t.Tree.Root, func(n parse.Node) {
		f, ok := n.(*parse.FieldNode)
		if !ok || len(f.Ident) == 0 || seen[f.Ident[0]] {
			return
		}
		seen[f.Ident[0]] = true
		names = append(names, f.Ident[0])
	})
	return names, nil
}

// walk calls fn for every node in a parsed template. Each case checks for a nil
// pointer of its own type: an absent else branch is a typed nil, which is not
// equal to a nil interface.
func walk(n parse.Node, fn func(parse.Node)) {
	if n == nil {
		return
	}
	fn(n)
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			walk(c, fn)
		}
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, c := range n.Cmds {
			walk(c, fn)
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			walk(a, fn)
		}
	case *parse.ActionNode:
		walk(n.Pipe, fn)
	case *parse.IfNode:
		walkBranch(&n.BranchNode, fn)
	case *parse.RangeNode:
		walkBranch(&n.BranchNode, fn)
	case *parse.WithNode:
		walkBranch(&n.BranchNode, fn)
	case *parse.TemplateNode:
		walk(n.Pipe, fn)
	case *parse.ChainNode:
		walk(n.Node, fn)
	}
}

func walkBranch(b *parse.BranchNode, fn func(parse.Node)) {
	walk(b.Pipe, fn)
	walk(b.List, fn)
	walk(b.ElseList, fn)
}

// quoteLists makes `quote` see a list as its items rather than its string form.
//
// Templates get every variable as a string (see Value), so by the time `quote`
// runs, `{{quote .CLI_ARGS}}` would be handed "a b c" and could not know whether
// that was one word or three — and a word with a space in it, the case quoting
// exists for, is exactly the one the joined form loses. So before the template
// runs, every `quote` applied directly to a list variable — `{{quote .X}}` or
// `{{.X | quote}}` — is replaced by the already-quoted items, as a string
// literal. Anything else, a string variable or an expression, is left to quoteFn
// and becomes one word.
//
// Only fields of the top-level dot are rewritten. Inside `range` and `with` the
// dot is something else, and `.X` there does not name a variable of the scope.
func (s *Scope) quoteLists(n parse.Node) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			s.quoteLists(c)
		}
	case *parse.ActionNode:
		s.quotePipe(n.Pipe)
	case *parse.IfNode:
		s.quotePipe(n.Pipe)
		s.quoteLists(n.List)
		s.quoteLists(n.ElseList)
	}
}

// quotePipe rewrites one pipeline, and any parenthesised pipelines inside it.
func (s *Scope) quotePipe(p *parse.PipeNode) {
	if p == nil {
		return
	}
	for i, c := range p.Cmds {
		for _, a := range c.Args {
			if inner, ok := a.(*parse.PipeNode); ok {
				s.quotePipe(inner)
			}
		}
		// {{quote .X}}
		if len(c.Args) == 2 && isQuote(c.Args[0]) {
			if words, ok := s.listField(c.Args[1]); ok {
				c.Args = []parse.Node{literal(c.Args[1].Position(), quoteWords(words))}
			}
			continue
		}
		// {{.X | quote}}: the quote command takes the previous command's value.
		if i > 0 && len(c.Args) == 1 && isQuote(c.Args[0]) {
			prev := p.Cmds[i-1]
			if len(prev.Args) != 1 {
				continue
			}
			if words, ok := s.listField(prev.Args[0]); ok {
				prev.Args[0] = literal(prev.Args[0].Position(), quoteWords(words))
				p.Cmds = append(p.Cmds[:i:i], p.Cmds[i+1:]...)
				return
			}
		}
	}
}

func isQuote(n parse.Node) bool {
	id, ok := n.(*parse.IdentifierNode)
	return ok && id.Ident == "quote"
}

// listField returns the items of the list variable n names, if n is `.X` and X
// is a list in this scope.
func (s *Scope) listField(n parse.Node) ([]string, bool) {
	f, ok := n.(*parse.FieldNode)
	if !ok || len(f.Ident) != 1 {
		return nil, false
	}
	v, ok := s.Lookup(f.Ident[0])
	if !ok || v.Kind != List {
		return nil, false
	}
	return v.Items, true
}

// literal is a string constant node, as the parser would make for "text".
func literal(pos parse.Pos, text string) *parse.StringNode {
	return &parse.StringNode{NodeType: parse.NodeString, Pos: pos, Quoted: strconv.Quote(text), Text: text}
}

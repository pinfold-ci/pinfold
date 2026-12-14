// Package lock reads and writes pinfold.lock (design §7): the commit every
// action reference resolves to, the files pinfold owns, and the oldest
// compiler that may check them.
//
// Decode is strict. The lock is generated, so anything a generator wouldn't
// write (an unknown key, a short or upper-case SHA, a tag outside the
// floating series it claims to follow) is an error rather than something to
// interpret.
package lock

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/pinfold-ci/pinfold/internal/codes"
	"github.com/pinfold-ci/pinfold/internal/diag"
	"github.com/pinfold-ci/pinfold/internal/emit"
	"github.com/pinfold-ci/pinfold/internal/load"
)

// FileName is the lock's name, next to the spec.
const FileName = "pinfold.lock"

// Version is the only lock_version this compiler reads and writes.
const Version = 1

// PinnedBy says who chooses an entry's commit.
type PinnedBy string

const (
	// ByLock entries are resolved from the remote by "pinfold lock".
	ByLock PinnedBy = "lock"
	// ByCompiler entries are actions the compiler generates itself; their
	// commit comes from the registry and only a compiler upgrade moves it
	// (D-051). "lock --verify" still checks them against the remote.
	ByCompiler PinnedBy = "compiler"
)

// Lock is the content of pinfold.lock.
type Lock struct {
	CompilerMin    string
	RegistryDigest string
	OwnedFiles     []string
	Actions        map[string]Action // by Key
}

// Action is one resolved action reference.
type Action struct {
	Floating    string // the key's ref when it is a moving major or minor tag (v4, v4.2); empty for an exact tag
	ResolvedTag string // the exact tag the commit was taken from
	Commit      string // 40-hex commit, peeled
	TagObject   string // 40-hex annotated tag object; empty for a lightweight tag
	RepoID      int64  // GitHub repository id, 0 when not recorded (no token)
	PinnedBy    PinnedBy
}

var (
	keyRE         = regexp.MustCompile(`^github\.com/([a-z0-9][a-z0-9-]{0,38})/([a-z0-9._-]{1,100})@([A-Za-z0-9][A-Za-z0-9._/+-]{0,127})$`)
	refRE         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+-]{0,127}$`)
	floatingRE    = regexp.MustCompile(`^v(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?$`)
	exactVersRE   = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	commitRE      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestRE      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	compilerRE    = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]{1,64})?$`)
	ownedFileRE   = regexp.MustCompile(`^\.github/workflows/pinfold-[a-z][a-z0-9-]{0,62}\.yml$`)
	topKeys       = []string{"lock_version", "compiler_min", "registry_digest", "owned_files", "actions"}
	actionKeys    = []string{"floating", "resolved_tag", "commit", "tag_object", "repo_id", "pinned_by"}
	actionNeedKey = []string{"resolved_tag", "commit"}
)

// Key is the lock key for a spec "uses:" reference (owner/repo[/path]@ref):
// the repository, lower-cased because GitHub names are case-insensitive, and
// the ref as written, because git refs are not. Sub-path actions of one
// repository share an entry. uses must already be valid (spec PF123).
func Key(uses string) string {
	name, ref, _ := strings.Cut(uses, "@")
	parts := strings.SplitN(name, "/", 3)
	return "github.com/" + strings.ToLower(parts[0]+"/"+parts[1]) + "@" + ref
}

// ParseKey splits a lock key into owner, repository and ref.
func ParseKey(key string) (owner, repo, ref string, ok bool) {
	m := keyRE.FindStringSubmatch(key)
	if m == nil || m[2] == "." || m[2] == ".." || !validRef(m[3]) {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// validRef rejects the ref names git itself rejects that the pattern lets
// through, so a ref can be passed to git without being read as anything else.
func validRef(ref string) bool {
	return refRE.MatchString(ref) && !strings.Contains(ref, "..") && !strings.Contains(ref, "//") &&
		!strings.HasSuffix(ref, "/") && !strings.HasSuffix(ref, ".") && !strings.HasSuffix(ref, ".lock")
}

// Decode parses a lock. It returns nil and at least one error when the lock
// is unusable, and a lock with no diagnostics otherwise.
func Decode(file string, src []byte) (*Lock, diag.List) {
	root, diags := load.Load(file, src)
	if root == nil {
		return nil, diags
	}
	d := &decoder{file: file}
	l := d.lock(root)
	if d.diags.HasErrors() {
		d.diags.Sort()
		return nil, d.diags
	}
	return l, nil
}

type decoder struct {
	file  string
	diags diag.List
}

func (d *decoder) errorf(code string, n *yaml.Node, hint, format string, args ...any) {
	d.diags.Add(codes.New(code, diag.Span{File: d.file, Line: n.Line, Col: n.Column}, fmt.Sprintf(format, args...), hint))
}

const regenerate = `don't edit pinfold.lock by hand; run "pinfold lock" to regenerate it`

// mapping returns n's pairs by key after checking the key set.
func (d *decoder) mapping(n *yaml.Node, what string, allowed, required []string) map[string][2]*yaml.Node {
	if n.Kind != yaml.MappingNode {
		d.errorf("PF500", n, regenerate, "%s must be a mapping", what)
		return nil
	}
	out := map[string][2]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if allowed != nil && !slices.Contains(allowed, k.Value) {
			d.errorf("PF500", k, regenerate, "unknown key %q in %s", k.Value, what)
			continue
		}
		out[k.Value] = [2]*yaml.Node{k, v}
	}
	for _, r := range required {
		if _, ok := out[r]; !ok {
			d.errorf("PF500", n, regenerate, "%s is missing required key %q", what, r)
		}
	}
	return out
}

// str returns a plain string scalar matching re.
func (d *decoder) str(n *yaml.Node, what string, re *regexp.Regexp) (string, bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" || (re != nil && !re.MatchString(n.Value)) {
		d.errorf("PF500", n, regenerate, "%s has an invalid value %q", what, n.Value)
		return "", false
	}
	return n.Value, true
}

func (d *decoder) lock(root *yaml.Node) *Lock {
	// Check the version before anything else: a newer lock may have other keys.
	if root.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(root.Content); i += 2 {
			if k, v := root.Content[i], root.Content[i+1]; k.Value == "lock_version" {
				if v.Kind != yaml.ScalarNode || v.Tag != "!!int" {
					d.errorf("PF500", v, regenerate, "lock_version must be an integer")
					return nil
				}
				if v.Value != strconv.Itoa(Version) {
					d.errorf("PF501", v, "upgrade pinfold to a version that reads this lock", "lock_version %s isn't supported (this compiler reads version %d)", v.Value, Version)
					return nil
				}
			}
		}
	}
	m := d.mapping(root, "the lock", topKeys, topKeys)
	if m == nil {
		return nil
	}
	l := &Lock{OwnedFiles: []string{}, Actions: map[string]Action{}}
	if p, ok := m["compiler_min"]; ok {
		l.CompilerMin, _ = d.str(p[1], "compiler_min", compilerRE)
	}
	if p, ok := m["registry_digest"]; ok {
		l.RegistryDigest, _ = d.str(p[1], "registry_digest", digestRE)
	}
	if p, ok := m["owned_files"]; ok {
		l.OwnedFiles = d.ownedFiles(p[1])
	}
	if p, ok := m["actions"]; ok {
		if am := d.mapping(p[1], "actions", nil, nil); am != nil {
			for _, k := range sortedKeys(am) {
				if a, ok := d.action(am[k][0], am[k][1]); ok {
					l.Actions[k] = a
				}
			}
		}
	}
	return l
}

func (d *decoder) ownedFiles(n *yaml.Node) []string {
	out := []string{}
	if n.Kind != yaml.SequenceNode {
		d.errorf("PF500", n, regenerate, "owned_files must be a list")
		return out
	}
	for _, item := range n.Content {
		f, ok := d.str(item, "owned_files", ownedFileRE)
		if !ok {
			continue
		}
		if slices.Contains(out, f) {
			d.errorf("PF500", item, regenerate, "owned_files lists %s twice", f)
			continue
		}
		out = append(out, f)
	}
	return out
}

func (d *decoder) action(k, v *yaml.Node) (Action, bool) {
	_, _, ref, ok := ParseKey(k.Value)
	if !ok {
		d.errorf("PF500", k, regenerate, "invalid action key %q (want github.com/<owner>/<repo>@<tag>, lower-case owner and repo)", k.Value)
		return Action{}, false
	}
	what := "action " + k.Value
	m := d.mapping(v, what, actionKeys, actionNeedKey)
	if m == nil {
		return Action{}, false
	}
	errs := len(d.diags)
	a := Action{PinnedBy: ByLock}
	if p, ok := m["commit"]; ok {
		a.Commit, _ = d.str(p[1], what+": commit", commitRE)
	}
	if p, ok := m["tag_object"]; ok {
		a.TagObject, _ = d.str(p[1], what+": tag_object", commitRE)
	}
	if p, ok := m["pinned_by"]; ok {
		if s, ok := d.str(p[1], what+": pinned_by", nil); ok {
			if s != string(ByLock) && s != string(ByCompiler) {
				d.errorf("PF500", p[1], regenerate, "%s: pinned_by must be %q or %q", what, ByLock, ByCompiler)
			}
			a.PinnedBy = PinnedBy(s)
		}
	}
	if p, ok := m["repo_id"]; ok {
		id, err := strconv.ParseInt(p[1].Value, 10, 64)
		if p[1].Kind != yaml.ScalarNode || p[1].Tag != "!!int" || err != nil || id < 1 {
			d.errorf("PF500", p[1], regenerate, "%s: repo_id must be a positive integer", what)
		}
		a.RepoID = id
	}
	if p, ok := m["floating"]; ok {
		if s, ok := d.str(p[1], what+": floating", nil); ok {
			if s != ref || !floatingRE.MatchString(s) {
				d.errorf("PF500", p[1], regenerate, "%s: floating must equal the key's ref and be a major or minor tag such as v4 or v4.2", what)
			}
			a.Floating = s
		}
	}
	if p, ok := m["resolved_tag"]; ok {
		if s, ok := d.str(p[1], what+": resolved_tag", nil); ok {
			a.ResolvedTag = s
			switch {
			case a.Floating == "" && s != ref:
				d.errorf("PF500", p[1], regenerate, "%s: resolved_tag must equal the key's ref %q for an exact tag", what, ref)
			case a.Floating != "" && (!exactVersRE.MatchString(s) || !strings.HasPrefix(s, a.Floating+".")):
				d.errorf("PF500", p[1], regenerate, "%s: resolved_tag must be an exact version in the %s series", what, a.Floating)
			}
		}
	}
	return a, len(d.diags) == errs
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Encode renders the lock deterministically: fixed key order, owned files
// and actions sorted, optional fields left out when empty.
func (l *Lock) Encode() []byte {
	files := slices.Clone(l.OwnedFiles)
	slices.Sort(files)
	owned := emit.Seq{}
	for _, f := range files {
		owned = append(owned, emit.Str(f))
	}
	actions := emit.Map{}
	for _, k := range sortedKeys(l.Actions) {
		a := l.Actions[k]
		var e emit.Map
		if a.Floating != "" {
			e = append(e, emit.Pair{Key: "floating", Value: emit.Str(a.Floating)})
		}
		e = append(e,
			emit.Pair{Key: "resolved_tag", Value: emit.Str(a.ResolvedTag)},
			emit.Pair{Key: "commit", Value: emit.Str(a.Commit)},
		)
		if a.TagObject != "" {
			e = append(e, emit.Pair{Key: "tag_object", Value: emit.Str(a.TagObject)})
		}
		if a.RepoID != 0 {
			e = append(e, emit.Pair{Key: "repo_id", Value: emit.Int(a.RepoID)})
		}
		if a.PinnedBy != "" && a.PinnedBy != ByLock {
			e = append(e, emit.Pair{Key: "pinned_by", Value: emit.Str(a.PinnedBy)})
		}
		actions = append(actions, emit.Pair{Key: k, Value: e})
	}
	header := []string{`pinfold.lock: generated by "pinfold lock". Commit it; don't edit it by hand.`}
	return []byte(emit.Document(header, emit.Map{
		{Key: "lock_version", Value: emit.Int(Version)},
		{Key: "compiler_min", Value: emit.Str(l.CompilerMin)},
		{Key: "registry_digest", Value: emit.Str(l.RegistryDigest)},
		{Key: "owned_files", Value: owned},
		{Key: "actions", Value: actions},
	}))
}

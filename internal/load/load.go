// Package load reads a spec file into a YAML node tree, accepting only a
// restricted subset of YAML: one document, no anchors, aliases, merge keys or
// explicit tags, no duplicate keys, UTF-8, at most MaxSize bytes.
package load

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/pinfold-ci/pinfold/internal/codes"
	"github.com/pinfold-ci/pinfold/internal/diag"
)

// MaxSize is the largest spec file accepted, in bytes.
const MaxSize = 1 << 20

// ReadFile reads and loads the spec at path.
func ReadFile(path string) (*yaml.Node, diag.List) {
	src, diags := Read(path)
	if diags.HasErrors() {
		return nil, diags
	}
	return Load(path, src)
}

// Read returns the raw bytes of the spec at path, reading at most MaxSize+1
// bytes so an oversized file is rejected by Load without reading all of it.
func Read(path string) ([]byte, diag.List) {
	f, err := os.Open(path) // #nosec G304 -- the user names the spec file to read
	if err != nil {
		return nil, diag.List{codes.New("PF100", diag.Span{File: path}, fmt.Sprintf("can't read spec: %v", err), "check the path, or run \"pinfold init\" to create a spec")}
	}
	defer func() { _ = f.Close() }() // read-only; a close error changes nothing
	src, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return nil, diag.List{codes.New("PF100", diag.Span{File: path}, fmt.Sprintf("can't read spec: %v", err), "")}
	}
	return src, nil
}

// Load parses src (named file in diagnostics). On success it returns the
// top-level mapping node and no errors.
func Load(file string, src []byte) (*yaml.Node, diag.List) {
	at := func(line, col int) diag.Span { return diag.Span{File: file, Line: line, Col: col} }
	if len(src) > MaxSize {
		return nil, diag.List{codes.New("PF105", at(0, 0), fmt.Sprintf("spec is larger than %d bytes", MaxSize), "")}
	}
	if !utf8.Valid(src) {
		return nil, diag.List{codes.New("PF105", at(0, 0), "spec is not valid UTF-8", "save the file as UTF-8")}
	}
	src = Normalize(src)
	if line, col, ok := unicodeBreak(src); ok {
		return nil, diag.List{codes.New("PF105", at(line, col), "spec contains a Unicode line or paragraph separator (U+0085, U+2028 or U+2029)",
			"remove it: YAML reads it as a line break, but editors and diffs may show one line, which can hide a key from a reviewer")}
	}

	dec := yaml.NewDecoder(bytes.NewReader(src))
	var docs []*yaml.Node
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, diag.List{syntaxError(file, err)}
		}
		clampToEnd(&doc, src)
		docs = append(docs, &doc)
	}
	if len(docs) == 0 || len(docs[0].Content) == 0 || isEmptyNull(docs[0].Content[0]) {
		return nil, diag.List{codes.New("PF104", at(0, 0), "spec is empty", "run \"pinfold init\" to create a starter spec")}
	}
	if len(docs) > 1 {
		return nil, diag.List{codes.New("PF104", at(docs[1].Line, docs[1].Column), "spec contains more than one YAML document", "remove the \"---\" separator and keep a single document")}
	}

	root := docs[0].Content[0]
	var diags diag.List
	checkSubset(file, root, &diags)
	if diags.HasErrors() {
		diags.Sort()
		return nil, diags
	}
	if root.Kind != yaml.MappingNode {
		return nil, diag.List{codes.New("PF112", at(root.Line, root.Column), "the spec must be a mapping (key: value pairs) at the top level", "start with \"version: 0\" and \"workflows:\"")}
	}
	return root, nil
}

// isEmptyNull reports an implicit null, such as the content of a bare "---".
func isEmptyNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null" && n.Value == ""
}

// Normalize strips a leading BOM and turns CRLF and lone CR into LF, so the
// same spec gives the same tree, positions and hash on every platform.
func Normalize(src []byte) []byte {
	src = bytes.TrimPrefix(src, []byte("\ufeff"))
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(src, []byte("\r"), []byte("\n")) // YAML treats a lone CR as a line break too
}

// clampToEnd moves positions past the end of src back to its end. When the
// input doesn't end in a newline, yaml.v3 puts the end of the stream on the
// next line, and an empty node at the end of the input (such as the value
// of a bare "?" key) gets that position: CI fuzzing found a diagnostic on
// line 3 of a two-line file. src must already be normalized.
func clampToEnd(n *yaml.Node, src []byte) {
	lastLine := bytes.Count(src, []byte("\n")) + 1
	tail := src[bytes.LastIndexByte(src, '\n')+1:]
	endCol := utf8.RuneCount(tail) + 1
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Line > lastLine || (n.Line == lastLine && n.Column > endCol) {
			n.Line, n.Column = lastLine, endCol
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(n)
}

var lineRE = regexp.MustCompile(`^yaml: line (\d+): (.*)$`)

// syntaxError turns a yaml.v3 parse error into PF101, keeping the line number when there is one.
func syntaxError(file string, err error) diag.Diagnostic {
	msg := err.Error()
	span := diag.Span{File: file}
	if m := lineRE.FindStringSubmatch(msg); m != nil {
		span.Line, _ = strconv.Atoi(m[1])
		msg = m[2]
	} else {
		msg = strings.TrimPrefix(msg, "yaml: ")
	}
	if strings.HasPrefix(msg, "unknown anchor ") {
		// An alias to a missing anchor: aliases aren't allowed at all.
		return codes.New("PF102", span, "aliases are not allowed ("+msg+")", "write the value out in full")
	}
	return codes.New("PF101", span, "invalid YAML: "+msg, "check indentation (spaces only, no tabs) and quoting")
}

// checkSubset rejects YAML features outside the accepted subset.
func checkSubset(file string, n *yaml.Node, diags *diag.List) {
	at := diag.Span{File: file, Line: n.Line, Col: n.Column}
	switch {
	case n.Kind == yaml.AliasNode:
		diags.Add(codes.New("PF102", at, fmt.Sprintf("alias *%s is not allowed", n.Value), "write the value out in full"))
		return
	case n.Anchor != "":
		diags.Add(codes.New("PF102", at, fmt.Sprintf("anchor &%s is not allowed", n.Anchor), "remove the anchor and write values out in full"))
	case n.Style&yaml.TaggedStyle != 0:
		diags.Add(codes.New("PF102", at, fmt.Sprintf("explicit tag %s is not allowed", n.Tag), "remove the tag; quote the value if it must be a string"))
	}
	// U+FFFE and U+FFFF can only arrive through a "\uFFFE" escape: YAML
	// doesn't allow them as characters, so a workflow carrying one wouldn't
	// parse (security audit).
	if n.Kind == yaml.ScalarNode && strings.ContainsAny(n.Value, "\uFFFE\uFFFF") {
		diags.Add(codes.New("PF105", at, "value contains the noncharacter U+FFFE or U+FFFF", "remove it: YAML doesn't allow it, so the generated workflow wouldn't parse"))
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			kat := diag.Span{File: file, Line: k.Line, Col: k.Column}
			if k.Kind == yaml.ScalarNode && k.Tag == "!!merge" {
				diags.Add(codes.New("PF102", kat, "merge key << is not allowed", "write the keys out in full"))
				continue
			}
			if k.Kind != yaml.ScalarNode {
				diags.Add(codes.New("PF112", kat, "mapping keys must be plain strings", ""))
				continue
			}
			if seen[k.Value] {
				diags.Add(codes.New("PF103", kat, fmt.Sprintf("duplicate key %q", k.Value), "remove or rename one of them"))
			}
			seen[k.Value] = true
		}
	}
	for _, c := range n.Content {
		checkSubset(file, c, diags)
	}
}

// unicodeBreak finds the first NEL, LS or PS. YAML treats them as line
// breaks; many editors and diff views don't, so they could hide content on
// what looks like a single line, and positions would disagree with the
// editor's. The spec format is a strict subset, so they're rejected.
func unicodeBreak(src []byte) (line, col int, ok bool) {
	line, col = 1, 0
	for _, r := range string(src) {
		col++
		switch r {
		case '\n':
			line, col = line+1, 0
		case '\u0085', '\u2028', '\u2029':
			return line, col, true
		}
	}
	return 0, 0, false
}

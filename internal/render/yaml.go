package render

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

const (
	stringTag = "!!str"
	mapTag    = "!!map"
)

// parseYAML reads one YAML document and returns its root.
func parseYAML(data []byte) (root *yaml.Node, err error) {
	// The input comes from a repo: a fault in the parser must not stop the server.
	defer func() {
		if r := recover(); r != nil {
			root, err = nil, fmt.Errorf("the YAML parser failed: %v", r)
		}
	}()
	if !utf8.Valid(data) {
		return nil, errUTF8
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, errors.New("the file is empty")
	} else if err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); err == nil {
		return nil, errors.New("more than one YAML document")
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	root = doc.Content[0]
	return root, checkYAML(root, 0)
}

// checkYAML refuses a deep nesting and a key that is there twice.
func checkYAML(node *yaml.Node, depth int) error {
	if node.Kind != yaml.MappingNode && node.Kind != yaml.SequenceNode {
		return nil
	}
	if depth == maxDepth {
		return errDepth
	}
	if node.Kind == yaml.MappingNode {
		if err := checkKeys(node); err != nil {
			return err
		}
	}
	for _, child := range node.Content {
		if err := checkYAML(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func checkKeys(node *yaml.Node) error {
	seen := map[[2]string]bool{}
	for key := range pairs(node) {
		if key.Kind != yaml.ScalarNode {
			continue
		}
		id := [2]string{key.ShortTag(), key.Value}
		if seen[id] {
			return fmt.Errorf("line %d: the key %q is there twice in one object", key.Line, key.Value)
		}
		seen[id] = true
	}
	return nil
}

// pairs goes over the keys and values of a mapping.
func pairs(node *yaml.Node) func(yield func(key, value *yaml.Node) bool) {
	return func(yield func(key, value *yaml.Node) bool) {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if !yield(node.Content[i], node.Content[i+1]) {
				return
			}
		}
	}
}

// checkPlain makes sure that each reader sees the same keys as this server: no anchors, aliases and
// merge keys, and only text as a key.
func checkPlain(node *yaml.Node) error {
	if node.Kind == yaml.AliasNode || node.Anchor != "" {
		return fmt.Errorf("line %d: anchors and aliases are not allowed here", node.Line)
	}
	if node.Kind == yaml.MappingNode {
		for key := range pairs(node) {
			if key.Value == "<<" {
				return fmt.Errorf("line %d: the merge key << is not allowed here", key.Line)
			}
			// An alias as a key is found below, with its own text.
			if key.Kind != yaml.AliasNode && (key.Kind != yaml.ScalarNode || key.ShortTag() != stringTag) {
				return fmt.Errorf("line %d: a key must be a text here: put %q in quotes", key.Line, key.Value)
			}
		}
	}
	for _, child := range node.Content {
		if err := checkPlain(child); err != nil {
			return err
		}
	}
	return nil
}

// checkLineBreaks refuses characters that end a line in YAML 1.1 only: another reader could see other keys.
func checkLineBreaks(data []byte) error {
	if strings.ContainsAny(string(data), "\u0085\u2028\u2029") {
		return errors.New("the characters U+0085, U+2028 and U+2029 are not allowed here")
	}
	return nil
}

// mergeYAML lays over on base as a new tree. Comments are left out: the encoder can put them in a
// wrong place.
func mergeYAML(base, over *yaml.Node) *yaml.Node {
	if base.Kind != yaml.MappingNode || over.Kind != yaml.MappingNode {
		return bare(over)
	}
	merged := bare(base)
	if len(base.Content) == 0 {
		merged.Style = over.Style // else a base of `{}` puts all on one line
	}
	if over.ShortTag() != mapTag {
		merged.Tag = over.Tag
	}
	position := map[string]int{}
	for i := 0; i < len(merged.Content); i += 2 {
		position[merged.Content[i].Value] = i + 1
	}
	for key, value := range pairs(over) {
		if i, ok := position[key.Value]; ok {
			merged.Content[i] = mergeYAML(merged.Content[i], value)
		} else {
			merged.Content = append(merged.Content, bare(key), bare(value))
		}
	}
	return merged
}

func bare(node *yaml.Node) *yaml.Node {
	clean := &yaml.Node{Kind: node.Kind, Style: node.Style, Tag: node.Tag, Value: node.Value}
	for _, child := range node.Content {
		clean.Content = append(clean.Content, bare(child))
	}
	return clean
}

// writeYAML writes a merged tree, and reads it again to be sure that nothing changed on the way.
func writeYAML(root *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := errors.Join(enc.Encode(root), enc.Close()); err != nil {
		return nil, err
	}
	again, err := parseYAML(buf.Bytes())
	if err != nil || !sameYAML(root, again) {
		return nil, errors.New("the merged YAML cannot be written without a change of a value")
	}
	return buf.Bytes(), nil
}

func sameYAML(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || a.ShortTag() != b.ShortTag() || a.Value != b.Value || len(a.Content) != len(b.Content) {
		return false
	}
	for i := range a.Content {
		if !sameYAML(a.Content[i], b.Content[i]) {
			return false
		}
	}
	return true
}

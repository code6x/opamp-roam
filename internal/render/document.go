package render

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/code6x/opamp-roam/internal/config"
)

// document is a file that the server can read. Exactly one of json and yaml is used.
type document struct {
	format config.Format
	raw    []byte
	json   any
	yaml   *yaml.Node
}

func parse(format config.Format, raw []byte) (*document, error) {
	doc := &document{format: format, raw: raw}
	var err error
	switch format {
	case config.JSON:
		doc.json, err = parseJSON(raw)
	case config.YAML:
		doc.yaml, err = parseYAML(raw)
	}
	return doc, err
}

// write gives the text for the agent. YAML that was not merged goes out byte for byte.
func (d *document) write() ([]byte, error) {
	switch {
	case d.format == config.JSON:
		return writeJSON(d.json)
	case d.raw == nil:
		return writeYAML(d.yaml)
	}
	return d.raw, nil
}

// merge lays the documents over each other. The last one wins.
func merge(docs []*document) *document {
	merged := *docs[0]
	merged.raw = nil
	for _, doc := range docs[1:] {
		if merged.format == config.JSON {
			merged.json = mergeJSON(merged.json, doc.json)
		} else {
			merged.yaml = mergeYAML(merged.yaml, doc.yaml)
		}
	}
	return &merged
}

// Value is one value of a file, and the keys that lead to it.
type Value struct {
	Path []string
	Text string
}

// Values gives each value of a rendered file, in the order of the file. It is false for a type that
// the server cannot read.
func Values(f File) ([]Value, bool) {
	doc, err := parse(config.File{Type: f.Type}.Format(), f.Body)
	if err != nil || doc.format == config.Opaque {
		return nil, false
	}
	var values []Value
	doc.walk(func(path []string, value any) {
		values = append(values, Value{Path: slices.Clone(path), Text: valueText(value)})
	})
	return values, true
}

// walk visits each value: all that is not an object with keys in it.
func (d *document) walk(visit func(path []string, value any)) {
	if d.format == config.JSON {
		walkJSON(nil, d.json, visit)
	} else {
		walkYAML(nil, d.yaml, visit)
	}
}

func walkJSON(path []string, value any, visit func([]string, any)) {
	object, ok := value.(map[string]any)
	if !ok || len(object) == 0 {
		visit(path, value)
		return
	}
	for _, key := range slices.Sorted(maps.Keys(object)) {
		walkJSON(append(path, key), object[key], visit)
	}
}

func walkYAML(path []string, node *yaml.Node, visit func([]string, any)) {
	if node.Kind != yaml.MappingNode || len(node.Content) == 0 {
		visit(path, node)
		return
	}
	for key, value := range pairs(node) {
		walkYAML(append(path, key.Value), value, visit)
	}
}

func valueText(value any) string {
	node, ok := value.(*yaml.Node)
	if !ok {
		text, _ := writeJSON(value)
		return string(text)
	}
	return yamlText(node)
}

// yamlText writes a value on one line. An alias is not followed: that could grow without an end.
func yamlText(node *yaml.Node) string {
	parts := make([]string, 0, len(node.Content))
	switch node.Kind {
	case yaml.AliasNode:
		return "*" + node.Value
	case yaml.SequenceNode:
		for _, child := range node.Content {
			parts = append(parts, yamlText(child))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case yaml.MappingNode:
		for key, child := range pairs(node) {
			parts = append(parts, yamlText(key)+": "+yamlText(child))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	switch node.ShortTag() {
	case "!!null":
		return "null"
	case "!!bool", "!!int", "!!float", "!!timestamp":
		return node.Value
	}
	return fmt.Sprintf("%q", node.Value)
}

// checkAllowed compares each value with the allow list.
func (d *document) checkAllowed(allow config.Allow) error {
	if allow.All {
		return nil
	}
	if d.format == config.YAML {
		if err := errors.Join(checkPlain(d.yaml), checkLineBreaks(d.raw)); err != nil {
			return err
		}
	}
	var errs []error
	d.walk(func(path []string, value any) {
		if len(path) == 0 && isEmptyObject(value) {
			return // `{}` sets nothing. It is the way to take all settings away.
		}
		if !allow.Match(path) {
			errs = append(errs, notAllowed(path))
		}
	})
	return errors.Join(firsts(errs)...)
}

func notAllowed(path []string) error {
	if len(path) == 0 {
		return errors.New("the file must hold an object")
	}
	return fmt.Errorf("%s is not allowed by the server config", PathText(path))
}

func isEmptyObject(value any) bool {
	if node, ok := value.(*yaml.Node); ok {
		return node.Kind == yaml.MappingNode
	}
	_, ok := value.(map[string]any)
	return ok
}

// PathText writes a path with dots. A key that has a dot is put in quotes.
func PathText(path []string) string {
	parts := make([]string, len(path))
	for i, key := range path {
		parts[i] = key
		if quoted := fmt.Sprintf("%q", key); key == "" || strings.Contains(key, ".") || quoted != `"`+key+`"` {
			parts[i] = quoted
		}
	}
	return strings.Join(parts, ".")
}

// firsts keeps an error text short enough to read.
func firsts(errs []error) []error {
	const most = 20
	if len(errs) <= most {
		return errs
	}
	return append(errs[:most:most], fmt.Errorf("and %d more", len(errs)-most))
}

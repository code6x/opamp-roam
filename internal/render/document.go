package render

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

// write gives the text for the agent.
func (d *document) write() ([]byte, error) {
	if d.format == config.JSON {
		return writeJSON(d.json)
	}
	return writeYAML(d.yaml)
}

// merge lays another document over this one. After it the other one may not be used.
func (d *document) merge(over *document) {
	if d.format == config.JSON {
		d.json = mergeJSON(d.json, over.json)
	} else {
		d.yaml = mergeYAML(d.yaml, over.yaml)
	}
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
	// An object with a tag of its own can be anything for the agent, so it is one value.
	if node.Kind != yaml.MappingNode || len(node.Content) == 0 || node.ShortTag() != mapTag {
		visit(path, node)
		return
	}
	for key, value := range pairs(node) {
		walkYAML(append(path, keyText(key)), value, visit)
	}
}

func valueText(value any) string {
	if node, ok := value.(*yaml.Node); ok {
		return yamlText(node)
	}
	return jsonText(value)
}

// check looks at a file as far as the server config asks for it.
func (d *document) check(file config.File) error {
	if d.yaml != nil && (file.Merge || !file.Allow.All) {
		if err := checkStrict(d.raw, d.yaml); err != nil {
			return err
		}
	}
	if file.Allow.All {
		return nil
	}
	if err := d.checkCollector(); err != nil {
		return err
	}
	return d.checkAllowed(file.Allow)
}

// checkAllowed compares each value with the allow list.
func (d *document) checkAllowed(allow config.Allow) error {
	var errs problems
	d.walk(func(path []string, value any) {
		if len(path) == 0 && isEmptyObject(value) {
			return // `{}` sets nothing. It is the way to take all settings away.
		}
		if !allow.Match(path) {
			errs.add(func() error { return notAllowed(path) })
		}
	})
	return errs.err()
}

func notAllowed(path []string) error {
	if len(path) == 0 {
		return errors.New("the file must hold an object")
	}
	return fmt.Errorf("%.*s is not allowed by the server config", maxShownText, PathText(path))
}

func isEmptyObject(value any) bool {
	if node, ok := value.(*yaml.Node); ok {
		return node.Kind == yaml.MappingNode && len(node.Content) == 0
	}
	object, ok := value.(map[string]any)
	return ok && len(object) == 0
}

// checkCollector looks at all keys and texts, also in lists. An OpenTelemetry Collector would see other ones
// than the allow list.
func (d *document) checkCollector() error {
	if d.format == config.JSON {
		return checkJSONTexts(d.json)
	}
	return checkYAMLTexts(d.yaml, false)
}

func checkKey(key string) error {
	if strings.Contains(key, "::") {
		return fmt.Errorf("the key %.*q: `::` is not allowed here, some agents read it as two keys", maxShownText, key)
	}
	return nil
}

func checkText(value string) error {
	if strings.Contains(value, "${") {
		return fmt.Errorf("the value %.*q: `${` is not allowed here, some agents put a file or a variable in its place", maxShownText, value)
	}
	return nil
}

// PathText writes a path with dots. A key that has a dot or is not easy to read is put in quotes.
func PathText(path []string) string {
	parts := make([]string, len(path))
	for i, key := range path {
		if parts[i] = printable(key); key == "" || strings.Contains(key, ".") {
			parts[i] = strconv.Quote(key)
		}
	}
	return strings.Join(parts, ".")
}

package render

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/code6x/opamp-roam/internal/text"
)

const (
	stringTag = "!!str"
	mapTag    = "!!map"
	binaryTag = "!!binary"
)

// directive finds a % at the start of a line. For the parser also the characters that end a line in
// YAML 1.1 only do that.
var directive = regexp.MustCompile("(?:^\ufeff?|[\n\r\u0085\u2028\u2029])%")

// notText finds plain keys that YAML 1.1 or 1.2 can read as null, a truth value, a number, a date or a
// special key. For numbers and dates it looks only at the characters.
var notText = regexp.MustCompile(`^(?:|~|=|<<|[-+]?\.(?i:inf|nan)|(?i:y|n|yes|no|on|off|true|false|null)|[-+.]*(?:\.|[0-9][-+.:0-9a-fA-FxXoOtTzZ_ \t]*))$`)

// parseYAML reads one YAML document and returns its root.
func parseYAML(data []byte) (root *yaml.Node, err error) {
	// The input comes from a repo: a fault in the parser must not stop the server.
	defer func() {
		if r := recover(); r != nil {
			root, err = nil, fmt.Errorf("the YAML parser failed: %.*s", maxShownText, fmt.Sprint(r))
		}
	}()
	if !utf8.Valid(data) {
		return nil, errUTF8
	}
	if directive.Match(data) {
		return nil, errors.New("a line that starts with % is not allowed")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, errors.New("the file is empty")
	} else if err != nil {
		return nil, shortError(err)
	}
	if err := dec.Decode(new(yaml.Node)); err == nil {
		return nil, errors.New("more than one YAML document")
	} else if !errors.Is(err, io.EOF) {
		return nil, shortError(err)
	}
	root = doc.Content[0]
	return root, checkYAML(root, 0, 0)
}

// shortError cuts an error of the parser: it can hold a whole name from the file.
func shortError(err error) error { return errors.New(text.Clean(err.Error(), maxShownText)) }

// checkYAML refuses a deep nesting, long keys and a key that is there twice. path is the number of
// characters of the keys that lead to the node.
func checkYAML(node *yaml.Node, depth, path int) error {
	if node.Kind != yaml.MappingNode && node.Kind != yaml.SequenceNode {
		return nil
	}
	if depth == maxDepth {
		return errDepth
	}
	if node.Kind == yaml.MappingNode {
		if err := checkKeys(node, path); err != nil {
			return err
		}
	}
	for i, child := range node.Content {
		below := path
		if node.Kind == yaml.MappingNode {
			below += utf8.RuneCountInString(node.Content[i&^1].Value)
		}
		if err := checkYAML(child, depth+1, below); err != nil {
			return err
		}
	}
	return nil
}

func checkKeys(node *yaml.Node, path int) error {
	seen := map[keyID]bool{}
	for key := range pairs(node) {
		if path+utf8.RuneCountInString(key.Value) > maxPath {
			return fmt.Errorf("line %d: %w", key.Line, errPath)
		}
		id := idOf(key)
		if seen[id] {
			return fmt.Errorf("line %d: the key %.*q is there twice in one object", key.Line, maxShownText, key.Value)
		}
		seen[id] = true
	}
	return nil
}

// keyID is the same for two keys that are the same for a reader, like 1, 0x1 and 1.0.
type keyID struct{ kind, value string }

func idOf(key *yaml.Node) keyID {
	if key.Kind == yaml.AliasNode {
		key = key.Alias
	}
	if key.Kind != yaml.ScalarNode {
		return keyID{"node", yamlText(key)}
	}
	tag := key.ShortTag()
	if tag == stringTag {
		return keyID{tag, key.Value}
	}
	var value any
	if err := key.Decode(&value); err != nil {
		return keyID{tag, key.Value}
	}
	switch v := value.(type) {
	case nil:
		return keyID{"!!null", ""}
	case bool:
		return keyID{"!!bool", strconv.FormatBool(v)}
	case int, int64, uint64:
		return keyID{"number", fmt.Sprint(v)}
	case float64:
		if v == 0 {
			v = 0 // -0.0 is the same number
		}
		return keyID{"number", strconv.FormatFloat(v, 'f', -1, 64)}
	case time.Time:
		return keyID{"!!timestamp", v.UTC().String()}
	case string:
		if tag == binaryTag {
			return keyID{stringTag, v}
		}
	}
	return keyID{tag, key.Value}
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
				return keyNotText(key)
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

func keyNotText(key *yaml.Node) error {
	return fmt.Errorf("line %d: a key must be a text here: put %.*q in quotes", key.Line, maxShownText, key.Value)
}

// checkYAMLReaders looks at all keys and texts, also in lists.
func checkYAMLReaders(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if err := checkText(decoded(node)); err != nil {
			return fmt.Errorf("line %d: %w", node.Line, err)
		}
		return nil
	}
	if node.Kind == yaml.MappingNode {
		for key := range pairs(node) {
			if err := checkKey(key.Value); err != nil {
				return fmt.Errorf("line %d: %w", key.Line, err)
			}
			if key.Style&quoted == 0 && notText.MatchString(key.Value) {
				return keyNotText(key)
			}
		}
	}
	for i, child := range node.Content {
		if node.Kind == yaml.MappingNode && i%2 == 0 {
			continue
		}
		if err := checkYAMLReaders(child); err != nil {
			return err
		}
	}
	return nil
}

const quoted = yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle | yaml.LiteralStyle | yaml.FoldedStyle

// decoded gives the text that a reader gets: base64 can hide something.
func decoded(node *yaml.Node) string {
	var value string
	if node.ShortTag() == binaryTag && node.Decode(&value) == nil {
		return value
	}
	return node.Value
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

// textSize is the least number of bytes that a tree needs as a text: each node has a value and a
// character that ends it.
func textSize(node *yaml.Node) int {
	size := len(node.Value) + 1
	for _, child := range node.Content {
		size += textSize(child)
	}
	return size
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

// yamlText writes a value on one line for a person. An alias is not followed: that could grow without
// an end.
func yamlText(node *yaml.Node) string {
	var b strings.Builder
	writeText(&b, node)
	return b.String()
}

func writeText(b *strings.Builder, node *yaml.Node) {
	tag := node.ShortTag()
	explicit := node.Style&yaml.TaggedStyle != 0
	if explicit && tag != stringTag && tag != mapTag && tag != "!!seq" {
		b.WriteString(printable(tag) + " ") // it can change the value
	}
	switch node.Kind {
	case yaml.AliasNode:
		b.WriteString("*" + printable(node.Value))
	case yaml.SequenceNode:
		b.WriteByte('[')
		for i, child := range node.Content {
			if i > 0 {
				b.WriteString(", ")
			}
			writeText(b, child)
		}
		b.WriteByte(']')
	case yaml.MappingNode:
		b.WriteByte('{')
		for i, child := range node.Content {
			switch {
			case i%2 == 1:
				b.WriteString(": ")
			case i > 0:
				b.WriteString(", ")
			}
			writeText(b, child)
		}
		b.WriteByte('}')
	default:
		switch {
		case explicit || tag == stringTag:
			b.WriteString(strconv.Quote(node.Value))
		case tag == "!!null":
			b.WriteString("null")
		default: // a number, a truth value or a date
			b.WriteString(printable(node.Value))
		}
	}
}

// printable puts a text in quotes when a character of it cannot be seen or needs an escape.
func printable(s string) string {
	if quoted := strconv.Quote(s); quoted != `"`+s+`"` {
		return quoted
	}
	return s
}

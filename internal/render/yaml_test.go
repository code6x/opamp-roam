package render

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/code6x/opamp-roam/internal/config"
)

func mergeText(t *testing.T, layers ...string) (string, error) {
	t.Helper()
	var raw [][]byte
	for _, layer := range layers {
		raw = append(raw, []byte(layer))
	}
	out, err := renderFile(yamlFile(config.Allow{All: true}), raw)
	return string(out), err
}

func TestMergeYAML(t *testing.T) {
	for _, tt := range []struct{ name, base, over, want string }{
		{"every depth", "a:\n  b: 1\n  c: {d: 1}\ne: 1\n", "a:\n  c:\n    d: 2\n", "a:\n  b: 1\n  c: {d: 2}\ne: 1\n"},
		{"a new key goes last", "b: 1\n", "a: 2\n", "b: 1\na: 2\n"},
		{"a list is replaced", "a: [1, 2]\n", "a: [3]\n", "a: [3]\n"},
		{"null is a value", "a: {b: 1}\n", "a: null\n", "a: null\n"},
		{"an empty value is null", "a:\nb: {c: , d: {}, e}\nf:\n  - \n  - !!null ''\n", "g:\n", "a: null\nb: {c: null, d: {}, e: null}\nf:\n  - null\n  - null\ng: null\n"},
		{"tilde stays", "a: {b: 1}\n", "a: ~\n", "a: ~\n"},
		{"empty object changes nothing", "a:\n  b: 1\n", "a: {}\n", "a:\n  b: 1\n"},
		{"over an empty object", "{}\n", "a:\n  b: 1\n", "a:\n  b: 1\n"},
		{"style stays", "a: 'yes'\nb: \"0x1F\"\nc: 1.0\nd: 0o17\n", "z: no\n", "a: 'yes'\nb: \"0x1F\"\nc: 1.0\nd: 0o17\nz: no\n"},
		{"tag stays", "a: !!str 5\nb: !custom x\n", "c: 1\n", "a: !!str 5\nb: !custom x\nc: 1\n"},
		{"text of many lines", "a: |\n  one\n  two\n", "b: >-\n  three\n  four\n", "a: |\n  one\n  two\nb: >-\n  three four\n"},
		{"comments may go", "# top\na: 1 # one\n", "b: 2\n", "a: 1\nb: 2\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mergeText(t, tt.base, tt.over)
			if err != nil || got != tt.want {
				t.Errorf("got %q, error %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestYAMLRefuses(t *testing.T) {
	for _, tt := range []struct{ name, in, want string }{
		{"empty", "", "empty"},
		{"same key", "a: 1\nb: 1\na: 2\n", `"a" is there twice`},
		{"same key deep", "x:\n  - y: {a: 1, 'a': 2}\n", `"a" is there twice`},
		{"same key, alias", "&x a: 1\n*x : 2\n", `"a" is there twice`},
		{"same key, list", "a:\n  ? [a]\n  : 1\n  ? ['a']\n  : 2\n", "twice"},
		{"same key, object", "- {{a: 1}: 1, {a: 1}: 2}\n", "twice"},
		{"same key, alias of a list", "a: &x [a]\nb: {*x : 1, *x : 2}\n", "twice"},
		{"long list as a key", "? [" + strings.Repeat("a, ", maxPath/3) + "]\n: 1\n", "more than 1000 characters"},
		{"long keys below a list", "? [" + strings.Repeat("a", maxPath/2) + "]\n: {" + strings.Repeat("a", maxPath/2) + ": 1}\n", "more than 1000 characters"},
		{"alias of a long text as a key", "a: &x " + strings.Repeat("a", maxPath+1) + "\n*x : 1\n", "more than 1000 characters"},
		{"same key, number", "1: a\n0x1: b\n", `"0x1" is there twice`},
		{"same key, number with _", "1000: a\n1_000: b\n", "twice"},
		{"same key, float", "1: a\n1.0: b\n", "twice"},
		{"same key, exponent", "1e3: a\n1000: b\n", "twice"},
		{"same key, zero", "0: a\n-0.0: b\n", "twice"},
		{"same key, null", "~: a\nnull: b\n", "twice"},
		{"same key, true", "true: a\nTRUE: b\n", "twice"},
		{"same key, date", "2001-01-01: a\n2001-01-01T00:00:00Z: b\n", "twice"},
		{"same key, base64", "a: 1\n!!binary YQ==: 2\n", "twice"},
		{"same key, tag", "5: 1\n!!int '5': 2\n", "twice"},
		{"directive", "%YAML 1.1\n---\na: 1\n", "starts with %"},
		{"directive after a byte order mark", "\ufeff%YAML 1.1\n---\na: 1\n", "starts with %"},
		{"directive on the second line", "# x\r%TAG !e! tag:example.com,2000:\n---\na: 1\n", "starts with %"},
		{"directive after a line break of 1.1", "# x\u2028%TAG !e! tag:example.com,2000:\n---\na: 1\n", "starts with %"},
		{"two documents", "a: 1\n---\nb: 1\n", "more than one"},
		{"empty second document", "a: 1\n---\n", "more than one"},
		{"broken second document", "a: 1\n---\n{", "yaml"},
		{"syntax", "a: [1\n", "yaml"},
		{"tab", "a:\n\tb: 1\n", "yaml"},
		{"wrong bytes", "a: \xff\n", "UTF-8"},
		{"deep", strings.Repeat("[", 65) + strings.Repeat("]", 65), "nesting over 64"},
		{"very deep", strings.Repeat("[", 200000), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseYAML([]byte(tt.in))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want one with %q", err, tt.want)
			}
		})
	}
	if _, err := parseYAML([]byte(strings.Repeat("[", 64) + strings.Repeat("]", 64))); err != nil {
		t.Errorf("64 levels are allowed: %v", err)
	}
	for _, in := range []string{"1: a\n'1': b\n", "1: a\n1.5: b\n", "true: a\n'true': b\n", "!x a: 1\na: 2\n", "a: &x b\n*x : 1\na/b: 1\n", "[a]: 1\n[b]: 1\n{a: 1}: 1\n'[a]': 1\n", "a: 100%\nb: ' %'\n"} {
		if _, err := parseYAML([]byte(in)); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestCheckPlain(t *testing.T) {
	for in, ok := range map[string]bool{
		"a: {b: [1, {c: 2}]}\n":            true,
		"'1': a\n":                         true,
		"!!str 1: a\n":                     false,
		"a: &x 1\n":                        false,
		"a: &x {b: 1}\nc: *x\n":            false,
		"a: &x {b: 1}\nc:\n  <<: *x\n":     false,
		"a: {<<: {b: 1}}\n":                false,
		"a: {'<<': {b: 1}}\n":              false,
		"1: a\n":                           false,
		"true: a\n":                        false,
		"~: a\n":                           false,
		"2001-01-01: a\n":                  false,
		"a: [{1: x}]\n":                    false,
		"!custom a: 1\n":                   false,
		"!!binary YQ==: under another key": false,
	} {
		root, err := parseYAML([]byte(in))
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if err := checkPlain(root, false); (err == nil) != ok {
			t.Errorf("%q: error %v", in, err)
		}
	}
}

// The words and numbers are the ones of the types of YAML 1.1 (yaml.org/type) and of the core schema of 1.2.
func TestKeysThatAReaderCanChange(t *testing.T) {
	for _, key := range strings.Fields(`y Y yes Yes YES n N no No NO true True TRUE false FALSE on On ON off Off OFF
		~ null Null NULL = 0 -1 +1 . 017 0o17 0x1F 0b1010 1_000 0x_1 190:20:30 1:20.5 1. .5 -.5 1.5e+3 6.8523015e+5 1e3
		.inf -.inf +.INF .nan .NaN 2001-12-14 2001-12-14t21:59:43.10-05:00 2001-1-1T1:2:3Z`) {
		root := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: stringTag, Value: key}, {Kind: yaml.ScalarNode, Value: "x"}}}
		if err := checkPlain(root, false); err == nil || !strings.Contains(err.Error(), "in quotes") {
			t.Errorf("%q: error %v", key, err)
		}
		root.Content[0].Style = yaml.SingleQuotedStyle
		if err := checkPlain(root, false); err != nil {
			t.Errorf("%q in quotes: %v", key, err)
		}
	}
	for _, key := range strings.Fields("a yesterday nob ony battery_save 4317/tcp 1st -x .hidden _1 inf nan <<< == нет service.name host-1") {
		if err := checkPlain(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: stringTag, Value: key}, {Kind: yaml.ScalarNode, Value: "x"}}}, false); err != nil {
			t.Errorf("%q: %v", key, err)
		}
	}
}

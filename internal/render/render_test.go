package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/opamp-roam/internal/config"
)

func allow(entries ...string) config.Allow {
	paths := [][]string{}
	for _, entry := range entries {
		paths = append(paths, strings.Split(entry, "."))
	}
	return config.Allow{Paths: paths}
}

// server is a config with one profile, and the agents a (groups g1, g2), b (group g1) and c.
func server(files ...config.File) *config.Config {
	return &config.Config{
		Profiles: map[string]config.Profile{"p": {Files: files}, "q": {Files: files}},
		Agents: map[string]config.Agent{
			"a": {Profile: "p", Groups: []string{"g1", "g2"}},
			"b": {Profile: "p", Groups: []string{"g1"}},
			"c": {Profile: "p"},
			"d": {Profile: "q"},
		},
	}
}

func jsonFile(a config.Allow) config.File {
	return config.File{File: "c.json", Type: "application/json", Merge: true, Allow: a}
}

func yamlFile(a config.Allow) config.File {
	return config.File{File: "c.yaml", Type: "text/yaml", Merge: true, Allow: a}
}

func bytesOf(files map[string]string) map[string][]byte {
	out := map[string][]byte{}
	for name, body := range files {
		out[name] = []byte(body)
	}
	return out
}

func mustRender(t *testing.T, cfg *config.Config, files map[string]string) map[string]*Config {
	t.Helper()
	configs, err := Render(cfg, bytesOf(files))
	if err != nil {
		t.Fatal(err)
	}
	return configs
}

func TestLayersInTheirOrder(t *testing.T) {
	configs := mustRender(t, server(jsonFile(config.Allow{All: true})), map[string]string{
		"p/base/c.json":      `{"v": "base", "base": 1}`,
		"p/groups/g1/c.json": `{"v": "g1", "g1": 1}`,
		"p/groups/g2/c.json": `{"v": "g2", "g2": 1}`,
		"p/agents/b/c.json":  `{"v": "b"}`,
		"README.md":          "x", "p/README.md": "x", "p/groups/README.md": "x", "p/agents/b/README.md": "x",
	})
	for agent, want := range map[string]string{
		"a": `{"base":1,"g1":1,"g2":1,"v":"g2"}`,
		"b": `{"base":1,"g1":1,"v":"b"}`,
		"c": `{"base":1,"v":"base"}`,
	} {
		if got := string(configs[agent].Files[0].Body); got != want {
			t.Errorf("%s: %s, want %s", agent, got, want)
		}
	}
	if d := configs["d"]; len(d.Files) != 0 || d.Hash != "" {
		t.Errorf("an agent without a file must have no config: %+v", d)
	}
}

func TestWholeFileWins(t *testing.T) {
	file := config.File{File: "c.txt", Key: "c", Type: "text/plain", Allow: config.Allow{All: true}}
	yaml := yamlFile(config.Allow{All: true})
	yaml.Merge = false
	last := "x: &a 1 # comment\ny: *a\n"
	configs := mustRender(t, server(file, yaml), map[string]string{
		"p/base/c.txt": "one", "p/agents/a/c.txt": "two\x00\xff",
		"p/base/c.yaml": "a: 1\n", "p/agents/a/c.yaml": last,
	})
	if got := configs["a"].Files; string(got[0].Body) != last || string(got[1].Body) != "two\x00\xff" {
		t.Errorf("files: %q", got)
	}
}

func TestYAMLOfOneLayerIsNotChanged(t *testing.T) {
	text := "# comment\nb:   &x {c:  1}\r\na: *x\n\n\nd:\n  <<: *x\n"
	configs := mustRender(t, server(yamlFile(config.Allow{All: true})), map[string]string{"p/base/c.yaml": text})
	if got := string(configs["c"].Files[0].Body); got != text {
		t.Errorf("got %q", got)
	}
}

func TestLayout(t *testing.T) {
	for path, want := range map[string]string{
		"c.json":                      "only README.md",
		"p/c.json":                    "only README.md",
		"p/base/other.json":           `no file "other.json"`,
		"p/base/deep/c.json":          "not known",
		"p/base/deep/README.md":       "not known",
		"p/groups/c.json":             "only README.md",
		"p/groups/g3/c.json":          `is in the group "g3"`,
		"q/groups/g1/c.json":          `is in the group "g1"`,
		"p/agents/x/c.json":           `no agent "x"`,
		"q/agents/a/c.json":           `no agent "a" with the profile "q"`,
		"r/base/c.json":               "not known",
		"p/Base/c.json":               "not known",
		"p/agents/a/readme.md":        "no file",
		"p/agents/a/c.json/README.md": "not known",
	} {
		_, err := Render(server(jsonFile(config.Allow{All: true})), bytesOf(map[string]string{path: "{}"}))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want one with %q", path, err, want)
		}
	}
}

func TestAllowList(t *testing.T) {
	json, yaml := jsonFile(allow("s.*.on", "b")), yamlFile(allow("s.*.on", "b"))
	for _, tt := range []struct{ name, file, body, want string }{
		{"allowed", "c.json", `{"s": {"x": {"on": true}}, "b": {"deep": [1]}}`, ""},
		{"empty root sets nothing", "c.json", `{}`, ""},
		{"wrong key", "c.json", `{"s": {"x": {"of": true}}}`, "s.x.of is not allowed"},
		{"value above an entry", "c.json", `{"s": {"x": 1}}`, "s.x is not allowed"},
		{"empty object is a value", "c.json", `{"s": {"x": {}}}`, "s.x is not allowed"},
		{"null is a value", "c.json", `{"s": null}`, "s is not allowed"},
		{"a list is one value", "c.json", `{"s": [{"on": 1}]}`, "s is not allowed"},
		{"letter case", "c.json", `{"B": 1}`, "B is not allowed"},
		{"key with a dot", "c.json", `{"s.x.on": 1}`, `"s.x.on" is not allowed`},
		{"root list", "c.json", `[1]`, "must hold an object"},
		{"root null", "c.json", `null`, "must hold an object"},
		{"yaml allowed", "c.yaml", "s:\n  x: {on: true}\n", ""},
		{"yaml empty root", "c.yaml", "{}\n", ""},
		{"yaml comment only", "c.yaml", "# nothing\n", "empty"},
		{"yaml root null", "c.yaml", "~\n", "must hold an object"},
		{"yaml wrong key", "c.yaml", "s: {x: {of: 1}}\n", "s.x.of is not allowed"},
		{"yaml empty object", "c.yaml", "s: {x: {}}\n", "s.x is not allowed"},
		{"yaml alias", "c.yaml", "b: &x {evil: 1}\ns: *x\n", "anchors and aliases"},
		{"yaml merge key", "c.yaml", "b: {<<: {evil: 1}}\n", "merge key"},
		{"yaml number as key", "c.yaml", "b: {1: x}\n", "must be a text"},
		{"yaml line break of 1.1", "c.yaml", "b: 1 # x\u2028evil: 1\n", "U+2028"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Render(server(json, yaml), bytesOf(map[string]string{"p/base/" + tt.file: tt.body}))
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("error %v, want one with %q", err, tt.want)
			}
		})
	}
}

func TestAllowListWithKeysThatHaveDots(t *testing.T) {
	list := config.Allow{Paths: [][]string{{"resource", "service.name"}}}
	cfg := server(jsonFile(list))
	mustRender(t, cfg, map[string]string{"p/base/c.json": `{"resource": {"service.name": "x"}}`})
	_, err := Render(cfg, bytesOf(map[string]string{"p/base/c.json": `{"resource": {"service": {"name": "x"}}}`}))
	if err == nil {
		t.Error("a key with a dot is not the same as two keys")
	}
}

func TestLayerIsCheckedAlone(t *testing.T) {
	cfg := server(jsonFile(allow("a.b")))
	for name, files := range map[string]map[string]string{
		"hidden by a later layer": {"p/base/c.json": `{"a": 1}`, "p/groups/g1/c.json": `{"a": {"b": 1}}`},
		"profile without use":     {"q/base/c.json": `{"x": 1}`, "q/agents/d/c.json": `{}`},
	} {
		if _, err := Render(cfg, bytesOf(files)); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: error %v", name, err)
		}
	}
	// Without merge the last file hides the whole other one.
	file := jsonFile(allow("a.b"))
	file.Merge = false
	files := map[string]string{"p/base/c.json": `{"x": 1}`, "p/agents/c/c.json": `{"a": {"b": 1}}`}
	if _, err := Render(server(file), bytesOf(files)); err == nil {
		t.Error("a hidden file must be checked too")
	}
}

func TestMoreYAMLLayers(t *testing.T) {
	cfg := server(yamlFile(config.Allow{All: true}))
	for name, over := range map[string]string{
		"anchor": "a: &x 1\n", "alias": "a: &x 1\nb: *x\n", "merge key": "a: {<<: {b: 1}}\n", "number as key": "a: {1: 2}\n",
	} {
		files := map[string]string{"p/base/c.yaml": "z: 1\n", "p/agents/c/c.yaml": over}
		if _, err := Render(cfg, bytesOf(files)); err == nil || !strings.Contains(err.Error(), "more than one layer") {
			t.Errorf("%s: error %v", name, err)
		}
		delete(files, "p/base/c.yaml")
		if _, err := Render(cfg, bytesOf(files)); err != nil {
			t.Errorf("%s alone: %v", name, err)
		}
	}
}

func TestAllErrorsAreShown(t *testing.T) {
	_, err := Render(server(jsonFile(allow("a"))), bytesOf(map[string]string{
		"p/base/c.json": `{"x": 1, "y": 2}`, "p/agents/a/c.json": `{`, "typo/README.md": "",
	}))
	for _, want := range []string{"x is not", "y is not", `"p/agents/a/c.json"`, `"typo/README.md"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want one with %q", err, want)
		}
	}
	many := map[string]string{}
	for i := range 50 {
		many[fmt.Sprintf("typo%d/x", i)] = ""
	}
	_, err = Render(server(jsonFile(allow("a"))), bytesOf(many))
	if lines := strings.Count(err.Error(), "\n") + 1; lines != 21 || !strings.Contains(err.Error(), "and 30 more") {
		t.Errorf("%d lines: %v", lines, err)
	}
}

func TestTooBigForOneMessage(t *testing.T) {
	big := config.File{File: "big", Key: "big", Type: "text/plain", Allow: config.Allow{All: true}}
	files := map[string][]byte{"p/base/big": make([]byte, maxConfig-1000)}
	if _, err := Render(server(big), files); err != nil {
		t.Error(err)
	}
	files["p/base/big"] = make([]byte, maxConfig)
	if _, err := Render(server(big), files); err == nil {
		t.Error("a config over the limit of a message must be refused")
	}
}

func TestFingerprint(t *testing.T) {
	file := func(key, contentType, body string) File { return File{Key: key, Type: contentType, Body: []byte(body)} }
	seen := map[string]int{}
	for i, files := range [][]File{
		{file("a", "b", "c")}, {file("ab", "", "c")}, {file("a", "bc", "")}, {file("", "", "abc")},
		{file("a", "b", "c"), file("d", "e", "f")}, {file("a", "b", "cdef")},
	} {
		hash := fingerprint(files)
		if before, ok := seen[hash]; ok || len(hash) != 2*sha256.Size {
			t.Errorf("case %d: hash %s, the same as case %d", i, hash, before)
		}
		seen[hash] = i
	}
	// The value is fixed: after an update of the server an agent must not get the same config again.
	data := "\x00\x00\x00\x00\x00\x00\x00\x01a\x00\x00\x00\x00\x00\x00\x00\x01b\x00\x00\x00\x00\x00\x00\x00\x01c"
	want := sha256.Sum256([]byte(data))
	if got := fingerprint([]File{file("a", "b", "c")}); got != hex.EncodeToString(want[:]) {
		t.Errorf("got %s", got)
	}
}

func TestSameConfigHasTheSameHash(t *testing.T) {
	one := jsonFile(config.Allow{All: true})
	two := config.File{File: "z", Key: "z", Type: "text/plain", Allow: config.Allow{All: true}}
	a := mustRender(t, server(one, two), map[string]string{"p/base/c.json": `{"a": 1, "b": 2}`, "p/base/z": "z"})
	b := mustRender(t, server(two, one), map[string]string{"p/base/c.json": "{\"b\":2,\n\"a\":1}\n", "p/base/z": "z", "README.md": "new"})
	if a["a"].Hash != b["a"].Hash {
		t.Error("white space, the order of keys and the order in the server config must not change the hash")
	}
	keys := slices.Sorted(maps.Keys(a))
	if len(keys) != 4 {
		t.Errorf("agents: %v", keys)
	}
}

func TestValues(t *testing.T) {
	show := func(f File) (lines []string) {
		values, ok := Values(f)
		if !ok {
			return []string{"not readable"}
		}
		for _, v := range values {
			lines = append(lines, PathText(v.Path)+" = "+v.Text)
		}
		return lines
	}
	for _, tt := range []struct {
		contentType, body string
		want              []string
	}{
		{"application/json", `{"b": {"c.d": "x", "e": [1, {"f": null}]}, "a": {}}`, []string{`a = {}`, `b."c.d" = "x"`, `b.e = [1,{"f":null}]`}},
		{"text/yaml", "b: &x\n  c: 1\na: *x\nl: [1, a, {k: v}, ~]\nm: !x |\n  1\n  2\n", []string{"b.c = 1", "a = *x", `l = [1, "a", {"k": "v"}, null]`, `m = "1\n2\n"`}},
		{"application/json", `{}`, []string{" = {}"}},
		{"text/plain", "x", []string{"not readable"}},
	} {
		if got := show(File{Type: tt.contentType, Body: []byte(tt.body)}); !slices.Equal(got, tt.want) {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
}

func FuzzYAML(f *testing.F) {
	f.Add("a: 1\nb: [x, {c: d}]\n", "a: {b: 1}\n")
	f.Add("a: |\n  x\n   y\n", "a: \"\\u2028\"\n")
	cfg := server(yamlFile(config.Allow{All: true}))
	f.Fuzz(func(t *testing.T, base, over string) {
		files := bytesOf(map[string]string{"p/base/c.yaml": base, "p/agents/a/c.yaml": over})
		first, err := Render(cfg, files)
		if err != nil {
			return
		}
		second, err := Render(cfg, files)
		if err != nil || first["a"].Hash != second["a"].Hash {
			t.Errorf("not the same twice: %v", err)
		}
	})
}

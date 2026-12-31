package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	text := "# comment\nb:   {c:  1}\r\na: 0x1\n\n\nd::e: ${env:X}\n"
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
		{"yaml allowed", "c.yaml", "s:\n  x: {\"on\": true}\n", ""},
		{"yaml empty root", "c.yaml", "{}\n", ""},
		{"yaml comment only", "c.yaml", "# nothing\n", "empty"},
		{"yaml root null", "c.yaml", "~\n", "must hold an object"},
		{"yaml wrong key", "c.yaml", "s: {x: {of: 1}}\n", "s.x.of is not allowed"},
		{"yaml empty object", "c.yaml", "s: {x: {}}\n", "s.x is not allowed"},
		{"yaml alias", "c.yaml", "b: &x {evil: 1}\ns: *x\n", "anchors and aliases"},
		{"yaml merge key", "c.yaml", "b: {<<: {evil: 1}}\n", "merge key"},
		{"yaml number as key", "c.yaml", "b: {1: x}\n", "must be a text"},
		{"yaml key that 1.1 reads as true", "c.yaml", "s: {x: {on: 1}}\n", `put "on" in quotes`},
		{"collector: two keys in one", "c.json", `{"b": [{"x::y": 1}]}`, "`::` is not allowed"},
		{"collector: file in a value", "c.json", `{"b": [{"x": "a ${file:/etc/hostname}"}]}`, "`${` is not allowed"},
		{"yaml: two keys in one", "c.yaml", "b: [{'x::y': 1}]\n", "`::` is not allowed"},
		{"yaml: file in a value", "c.yaml", "b: [{x: 'a ${file:/etc/hostname}'}]\n", "`${` is not allowed"},
		{"yaml: file in a value with base64", "c.yaml", "b: !!binary JHtmaWxlOi9ldGMvaG9zdG5hbWV9\n", "`${` is not allowed"},
		{"yaml: object with a tag", "c.yaml", "s: {x: !y {'on': 1}}\n", "s.x is not allowed"},
		{"yaml: root with a tag", "c.yaml", "!y {b: 1}\n", "must hold an object"},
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

// The word all has no such limits: a person can check the whole file.
func TestAllowAllCanUseWhatACollectorReads(t *testing.T) {
	yaml := yamlFile(config.Allow{All: true})
	yaml.Merge = false
	mustRender(t, server(jsonFile(config.Allow{All: true}), yaml), map[string]string{
		"p/base/c.json": `{"a::b": "${env:X}"}`, "p/base/c.yaml": "on: ${env:X}\na::b: 1\n1: 1\n",
	})
}

// The strict rules are for each file that is merged or has a list, with one layer or more.
func TestStrictYAML(t *testing.T) {
	all, list := config.Allow{All: true}, allow("a", "b", "on", "1")
	for name, body := range map[string]string{
		"anchor": "a: &x 1\n", "alias": "a: &x 1\nb: *x\n", "merge key": "a: {<<: {b: 1}}\n", "number": "1: 2\n",
		"1.1 reads it as true": "on: 1\n", "alias as a key": "a: &x b\n*x : 1\n", "list as a key": "a: {? [x] : 1}\n",
		"object as a key": "a: {? {x: 1} : 1}\n", "line break of 1.1": "a: 1 # x\u2028b: 1\n",
		"too many": "a: [" + strings.Repeat("x,", maxNodes-2) + "]\n",
	} {
		for _, file := range []config.File{
			{File: "c.yaml", Type: "text/yaml", Allow: all},
			{File: "c.yaml", Type: "text/yaml", Allow: list},
			{File: "c.yaml", Type: "text/yaml", Allow: all, Merge: true},
			{File: "c.yaml", Type: "text/yaml", Allow: list, Merge: true},
		} {
			configs, err := Render(server(file), bytesOf(map[string]string{"p/base/c.yaml": body}))
			if strict := file.Merge || !file.Allow.All; strict && err == nil {
				t.Errorf("%s: no error, merge %v, all %v", name, file.Merge, file.Allow.All)
			} else if !strict && (err != nil || string(configs["c"].Files[0].Body) != body) {
				t.Errorf("%s, sent as it is: error %.300v", name, err)
			}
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

// A small file can have very many wrong values below a long key.
func TestErrorsNeedLittleMemory(t *testing.T) {
	json, yaml := longKeys(190_000) // and less than 50000 keys and values
	for name, body := range map[string][]byte{"p/base/c.json": json, "p/base/c.yaml": yaml} {
		render := func(allowed config.Allow) (used int64, err error) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err = Render(server(jsonFile(allowed), yamlFile(allowed)), map[string][]byte{name: body})
			runtime.ReadMemStats(&after)
			return int64(after.TotalAlloc-before.TotalAlloc) >> 20, err
		}
		plain, err := render(config.Allow{All: true})
		if err != nil {
			t.Fatal(err)
		}
		used, err := render(allow("a"))
		if used > plain+400 {
			t.Errorf("%s: %d MiB for a file of %d bytes, and %d MiB without an error", name, used, len(body), plain)
		}
		if err == nil || len(err.Error()) > 10_000 || !strings.Contains(err.Error(), "more") {
			t.Errorf("%s: error %.500v", name, err)
		}
	}
}

// longKeys makes an object with a long key that has very many small values.
func longKeys(size int) (json, yaml []byte) {
	key := strings.Repeat("\u202e", maxPath-6) // each is 6 characters in an error
	json, yaml = fmt.Appendf(nil, `{"%s":{"x":0`, key), fmt.Appendf(nil, `%s: {x: 0`, key)
	for i := 0; len(json) < size; i++ {
		json = fmt.Appendf(json, `,"%x":0`, i)
		yaml = fmt.Appendf(yaml, `,g%x: 0`, i)
	}
	return append(json, "}}"...), append(yaml, "}\n"...)
}

func TestLongTextsInErrorsAreCut(t *testing.T) {
	long := strings.Repeat("я", 900)
	cfg := server(jsonFile(allow("a")), yamlFile(allow("a")))
	for _, files := range []map[string]string{
		{"p/base/c.json": `{"` + long + `": 1}`},
		{"p/base/c.json": `{"` + long + `": 1, "` + long + `": 1}`},
		{"p/base/c.json": `{"a": "${` + strings.Repeat("x", 100_000) + `"}`},
		{"p/base/c.yaml": "a: *" + strings.Repeat("x", 100_000) + "\n"},
		{"p/base/c.yaml": long + ": 1\n" + long + ": 1\n"},
		{"p/base/" + strings.Repeat("x", 100_000): ""},
		{"p/groups/" + strings.Repeat("x", 100_000) + "/y": ""},
		{"p/agents/" + strings.Repeat("x", 100_000) + "/y": ""},
	} {
		if _, err := Render(cfg, bytesOf(files)); err == nil || utf8.RuneCountInString(err.Error()) > 1000 {
			t.Errorf("error of %d characters: %.200v", utf8.RuneCountInString(err.Error()), err)
		}
	}
}

func TestLongPath(t *testing.T) {
	cfg := server(jsonFile(config.Allow{All: true}), yamlFile(config.Allow{All: true}))
	half := strings.Repeat("я", maxPath/2)
	for name, files := range map[string]map[string]string{
		"json":           {"p/base/c.json": `{"` + half + `": [{"` + half + `%s": 1}]}`},
		"yaml":           {"p/base/c.yaml": half + ": [{" + half + "%s: 1}]\n"},
		"yaml, deep map": {"p/base/c.yaml": half + ":\n  " + half + "%s:\n    '': 1\n"},
	} {
		for more, ok := range map[string]bool{"": true, "x": false} {
			changed := map[string]string{}
			for path, body := range files {
				changed[path] = strings.Replace(body, "%s", more, 1)
			}
			_, err := Render(cfg, bytesOf(changed))
			if ok && err != nil || !ok && (err == nil || !strings.Contains(err.Error(), "more than 1000 characters")) {
				t.Errorf("%s, %q: error %.300v", name, more, err)
			}
		}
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

// A tree needs much memory, so a merge stops when the result is too big.
// The memory for a merge follows from the size of all its layers together.
func TestLimitForAllLayers(t *testing.T) {
	render := func(file config.File, base, agent int) error {
		text := func(key string, size int) []byte {
			return []byte(`{"` + key + `": "` + strings.Repeat("x", size-9) + `"}`)
		}
		_, err := Render(server(file), map[string][]byte{"p/base/" + file.File: text("a", base), "p/agents/a/" + file.File: text("b", agent)})
		return err
	}
	all := config.Allow{All: true}
	single := yamlFile(all)
	single.Merge = false
	for name, file := range map[string]config.File{"json": jsonFile(all), "yaml": yamlFile(all)} {
		if err := render(file, 200<<10, 56<<10); err != nil {
			t.Errorf("%s, at the limit: %.300v", name, err)
		}
		if err := render(file, 200<<10, 56<<10+1); err == nil || !strings.Contains(err.Error(), "all layers together are over the limit") {
			t.Errorf("%s: error %.300v", name, err)
		}
	}
	if err := render(single, 256<<10, 256<<10); err != nil {
		t.Errorf("without a merge: %.300v", err)
	}
}

// Very many small values need much more memory than one long text.
func TestLimitForAllValues(t *testing.T) {
	merged := func(count int) error {
		list := "a: [" + strings.Repeat("x,", count-6) + "]\n" // the object, two keys, the list and b are nodes too
		_, err := Render(server(yamlFile(config.Allow{All: true})), map[string][]byte{"p/base/c.yaml": []byte(list), "p/agents/a/c.yaml": []byte("b: 1\n")})
		return err
	}
	at := []byte("a: [" + strings.Repeat("x,", maxNodes-3) + "]\n")
	if _, err := Render(server(yamlFile(config.Allow{All: true})), map[string][]byte{"p/base/c.yaml": at}); err != nil {
		t.Errorf("one layer at the limit: %v", err)
	}
	if err := merged(maxNodes); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if err := merged(maxNodes + 2); err == nil || !strings.Contains(err.Error(), "more than 50000 keys and values") {
		t.Errorf("error %v", err)
	}
}

// An alias as a key is only a few characters, and can stand for a long text each time.
func TestKeysThatNeedALongTime(t *testing.T) {
	var b strings.Builder
	fmt.Fprintf(&b, "a: &x [%s]\nb:\n", strings.Repeat("a,", 60_000))
	for b.Len() < 250_000 {
		b.WriteString("- {? [*x, a] : 1, ? [*x, b] : 2, *x : 1}\n")
	}
	file := yamlFile(config.Allow{All: true})
	file.Merge = false
	start := time.Now()
	_, err := Render(server(file), map[string][]byte{"p/base/c.yaml": []byte(b.String())})
	if err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("after %v: error %.300v", time.Since(start), err)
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
		{"text/yaml", "b: &x\n  c: 1\na: *x\nl: [1, a, {k: v}, ~]\nm: !x |\n  1\n  2\n", []string{"b.c = 1", "a = *x", `l = [1, "a", {"k": "v"}, null]`, `m = !x "1\n2\n"`}},
		{"text/yaml", "a: !!binary ZXZpbA==\nb: !!int \"2\\n- other: 1\"\nc: !!str 5\nd: !!null x\n", []string{`a = !!binary "ZXZpbA=="`, `b = !!int "2\n- other: 1"`, `c = "5"`, `d = !!null "x"`}},
		{"text/yaml", "a: !x {b: 1}\nc: [!y [1], !!set {d}, 2001-01-01]\n\"\\u202e\": yes\n", []string{`a = !x {"b": 1}`, `c = [!y [1], !!set {"d": null}, 2001-01-01]`, `"\u202e" = "yes"`}},
		{"text/yaml", "[a]: 1\nb: &x c\n*x : {d: 2}\n", []string{`"[\"a\"]" = 1`, `b = "c"`, `*x.d = 2`}},
		{"application/json", "{\"a\": \"\u202eevil\u0085\", \"b\": [\"\U000e0001\\n\", \"да\"]}", []string{`a = "\u202eevil\u0085"`, `b = ["\udb40\udc01\n","да"]`}},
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

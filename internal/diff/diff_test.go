package diff

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/code6x/opamp-roam/internal/render"
)

func json(body string) *render.Config { return file("application/json", body) }

func file(contentType, body string) *render.Config {
	return &render.Config{Hash: contentType + body, Files: []render.File{{Type: contentType, Body: []byte(body)}}}
}

func TestCompare(t *testing.T) {
	none := &render.Config{}
	two := &render.Config{Hash: "two", Files: []render.File{
		{Key: "a", Type: "text/yaml", Body: []byte("x: 1\n")}, {Key: "b", Type: "text/plain", Body: []byte("xyz")}}}
	for _, tt := range []struct {
		name          string
		before, after *render.Config
		want          []string
	}{
		{"nothing", json(`{"a":1}`), json(`{"a":1}`), nil},
		{"values", json(`{"a":1,"b":{"c":2},"d":3}`), json(`{"a":1,"b":{"c":4},"e":5}`), []string{"- b.c: 2", "+ b.c: 4", "- d: 3", "+ e: 5"}},
		{"first config", none, json(`{"a":1}`), []string{"+ a: 1"}},
		{"new agent", nil, json(`{"a":1}`), []string{"+ a: 1"}},
		{"new agent, no config", nil, none, []string{"+ new agent, without a config"}},
		{"agent is gone", json(`{}`), nil, []string{"- the agent is not in the server config any more"}},
		{"no file any more", json(`{"a":1}`), none, []string{"- no file any more: the agent keeps the config that it has"}},
		{"empty object", json(`{"a":1}`), json(`{}`), []string{"- a: 1", "+ {}"}},
		{"only a comment", file("text/yaml", "a: 1\n"), file("text/yaml", "a: 1 # x\n"),
			[]string{"  only comments, order or style changed: the agent gets the file again"}},
		{"not readable", file("text/plain", "abc"), file("text/plain", "abcd"), []string{"- text/plain, 3 bytes", "+ text/plain, 4 bytes"}},
		{"two files", none, two, []string{`  file "a"`, "+ x: 1", `  file "b"`, "+ new file with 3 bytes"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before, after := map[string]*render.Config{}, map[string]*render.Config{}
			if tt.before != nil {
				before["x"] = tt.before
			}
			if tt.after != nil {
				after["x"] = tt.after
			}
			var got []string
			for _, change := range Compare(before, after) {
				got = append(got, change.Lines...)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAgentsWithTheSameChange(t *testing.T) {
	before := map[string]*render.Config{"a": json(`{"x":1,"n":"a"}`), "b": json(`{"x":1,"n":"b"}`), "c": json(`{"x":3}`), "d": json(`{}`)}
	after := map[string]*render.Config{"a": json(`{"x":2,"n":"a"}`), "b": json(`{"x":2,"n":"b"}`), "c": json(`{"x":4}`), "d": json(`{}`)}
	changes := Compare(before, after)
	if len(changes) != 2 || !slices.Equal(changes[0].Agents, []string{"a", "b"}) || !slices.Equal(changes[1].Agents, []string{"c"}) {
		t.Errorf("changes: %+v", changes)
	}
	if got, want := Text(changes), "a, b:\n  - x: 1\n  + x: 2\nc:\n  - x: 3\n  + x: 4\n"; got != want {
		t.Errorf("text:\n%s", got)
	}
	if got, want := Markdown(changes[1:]), "**`c`**\n\n```diff\n- x: 3\n+ x: 4\n```\n\n"; got != want {
		t.Errorf("markdown:\n%s", got)
	}
	if Text(nil) == "" || Markdown(nil) == "" {
		t.Error("no change must be said too")
	}
}

func one(name string, config *render.Config) map[string]*render.Config {
	return map[string]*render.Config{name: config}
}

// All agents that are put together must have the same change, also in what is not shown.
func TestHiddenDifference(t *testing.T) {
	long := strings.Repeat("x", maxText)
	many := func(last string) string {
		var b strings.Builder
		for i := range 2 * maxLines {
			fmt.Fprintf(&b, `"k%03d":0,`, i)
		}
		return "{" + b.String() + `"z":"` + last + `"}`
	}
	before := map[string]*render.Config{"a": json(`{}`), "b": json(`{}`)}
	for name, after := range map[string]map[string]*render.Config{
		"end of a long value":   {"a": json(`{"x":"` + long + `a"}`), "b": json(`{"x":"` + long + `b"}`)},
		"line after the last":   {"a": json(many("a")), "b": json(many("b"))},
		"text over two values":  {"a": json(`{"x":"1","y":"2"}`), "b": json(`{"x":"1\"\n+ y: \"2"}`)},
		"dots in a key or keys": {"a": json(`{"x":{"y":1}}`), "b": json(`{"\"x":{"y\"":1}}`)},
	} {
		if changes := Compare(before, after); len(changes) != 2 {
			t.Errorf("%s: %d changes", name, len(changes))
		}
	}
	if lines := Compare(one("a", json(`{}`)), one("a", json(`{"x":"`+long+long+`"}`)))[0].Lines; len(lines[1]) > maxText+20 {
		t.Errorf("a line with %d bytes", len(lines[1]))
	}
	lines := Compare(before, one("a", json(many("a"))))[0].Lines
	if len(lines) != maxLines+1 || lines[maxLines] != fmt.Sprintf("  … and %d more lines", maxLines+2) {
		t.Errorf("%d lines, the last one is %q", len(lines), lines[len(lines)-1])
	}
}

// A small file can have very many values below a long key.
func TestDiffNeedsLittleMemory(t *testing.T) {
	var b strings.Builder
	fmt.Fprintf(&b, `{"%s":{"x":0`, strings.Repeat("\u202e", 990))
	for i := 0; b.Len() < 230_000; i++ {
		fmt.Fprintf(&b, `,"%x":0`, i)
	}
	config := json(b.String() + "}}")
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	changes := Compare(one("a", json("{}")), one("a", config))
	runtime.ReadMemStats(&m1)
	if used := (m1.TotalAlloc - m0.TotalAlloc) >> 20; used > 600 {
		t.Errorf("%d MiB", used)
	}
	if len(changes) != 1 || len(changes[0].Lines) != maxLines+1 {
		t.Errorf("%d changes", len(changes))
	}
}

// What a person cannot see, or what looks like another line, is shown as an escape.
func TestTextsThatDeceive(t *testing.T) {
	for _, tt := range []struct {
		name          string
		before, after *render.Config
		want          string
	}{
		{"tag", file("text/yaml", "a: ZXZpbA==\n"), file("text/yaml", "a: !!binary ZXZpbA==\n"), `+ a: !!binary "ZXZpbA=="`},
		{"line in a number", file("text/yaml", "a: 1\n"), file("text/yaml", "a: !!int \"2\\n- b: 1\\e[31m\"\n"), `+ a: !!int "2\n- b: 1\x1b[31m"`},
		{"direction", json(`{"a":1}`), json("{\"a\":\"\u202eb\"}"), `+ a: "\u202eb"`},
	} {
		changes := Compare(one("a", tt.before), one("a", tt.after))
		if len(changes) != 1 || len(changes[0].Lines) != 2 || changes[0].Lines[1] != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, changes, tt.want)
		}
	}
}

func TestMarkdownCannotBeBroken(t *testing.T) {
	changes := Compare(map[string]*render.Config{"a": json(`{}`)}, map[string]*render.Config{"a": json("{\"x\":\"```\\n# title ````\"}")})
	got := Markdown(changes)
	if !strings.Contains(got, "\n`````diff\n") || !strings.HasSuffix(got, "\n`````\n\n") {
		t.Errorf("markdown:\n%s", got)
	}
}

func TestMarkdownFitsIntoAComment(t *testing.T) {
	var changes []Change
	for range 100 {
		changes = append(changes, Change{Agents: []string{"a"}, Lines: slices.Repeat([]string{strings.Repeat("ю", maxText)}, 20)})
	}
	if got := Markdown(changes); len(got) > 65000 || !strings.Contains(got, "Not shown") {
		t.Errorf("%d bytes", len(got))
	}
	big := []Change{{Agents: []string{"a"}, Lines: slices.Repeat([]string{strings.Repeat("ю", maxText)}, 1000)}}
	if got := Markdown(big); len(got) > 65000 || !strings.Contains(got, "… cut") {
		t.Errorf("%d bytes", len(got))
	}
}

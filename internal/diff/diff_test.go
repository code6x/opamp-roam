package diff

import (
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
		changes = append(changes, Change{Agents: []string{"a"}, Lines: slices.Repeat([]string{strings.Repeat("ю", maxLine)}, 20)})
	}
	if got := Markdown(changes); len(got) > 65000 || !strings.Contains(got, "Not shown") {
		t.Errorf("%d bytes", len(got))
	}
	big := []Change{{Agents: []string{"a"}, Lines: slices.Repeat([]string{strings.Repeat("ю", maxLine)}, 1000)}}
	if got := Markdown(big); len(got) > 65000 || !strings.Contains(got, "… cut") {
		t.Errorf("%d bytes", len(got))
	}
}

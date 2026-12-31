package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const good = `
version: 1
listen: 127.0.0.1:4320
path: /v1/opamp
status_listen: 127.0.0.1:4321
state_dir: /var/lib/opamp-roam
tokens_dir: /etc/opamp-roam/tokens
source:
  git:
    url: https://github.com/example/device-configs.git
    branch: main
    dir: configs
    token_file: /etc/opamp-roam/git-token
  poll: 2m
profiles:
  android:
    files:
      - file: config.json
        key: ""
        type: application/json
        merge: true
        allow:
          - collectors.*.enabled
          - battery_save
          - [resource, service.name]
agents:
  phone-a: {profile: android, groups: [phones]}
sinks:
  github: {repository: example/device-configs, token_file: /etc/opamp-roam/github-token}
`

func TestParseGood(t *testing.T) {
	cfg, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Source.Poll != 2*time.Minute || cfg.Source.Git.Dir != "configs" {
		t.Errorf("source: %+v", cfg.Source)
	}
	paths := cfg.Profiles["android"].Files[0].Allow.Paths
	if len(paths) != 3 || !slices.Equal(paths[0], []string{"collectors", "*", "enabled"}) ||
		!slices.Equal(paths[2], []string{"resource", "service.name"}) {
		t.Errorf("allow: %q", paths)
	}
}

func TestParseDefaults(t *testing.T) {
	text := strings.NewReplacer("listen: 127.0.0.1:4320\npath: /v1/opamp\nstatus_listen: 127.0.0.1:4321\n", "", "  poll: 2m\n", "").Replace(good)
	cfg, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:4320" || cfg.Path != "/v1/opamp" || cfg.StatusListen != "" || cfg.Source.Poll != time.Minute {
		t.Errorf("defaults: %+v", cfg)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, tt := range []struct{ name, old, new, want string }{
		{"unknown key", "path: /v1/opamp", "paht: /v1/opamp", "paht"},
		{"unknown key deep", "merge: true", "mrege: true", "mrege"},
		{"same key twice", "version: 1", "version: 1\nversion: 1", "already"},
		{"two documents", "version: 1", "version: 1\n---\nversion: 1", ""},
		{"version", "version: 1", "version: 2", "version"},
		{"listen", "listen: 127.0.0.1:4320", "listen: localhost", "listen"},
		{"path", "path: /v1/opamp", "path: v1", "path"},
		{"no state_dir", "state_dir: /var/lib/opamp-roam", "", "state_dir"},
		{"no tokens_dir", "tokens_dir: /etc/opamp-roam/tokens", "", "tokens_dir"},
		{"half tls", "path: /v1/opamp", "tls: {cert_file: a.pem}", "tls"},
		{"both sources", "  poll: 2m", "  poll: 2m\n  folder: /srv/configs", "exactly one"},
		{"poll without unit", "poll: 2m", "poll: 5", "Duration"},
		{"short poll", "poll: 2m", "poll: 10ms", "poll"},
		{"scheme", "https://github.com", "http://github.com", "https://"},
		{"scheme ext", "https://github.com/example/device-configs.git", "ext::sh -c true", "https://"},
		{"branch option", "branch: main", "branch: --upload-pack=x", "branch"},
		{"branch refspec", "branch: main", "branch: 'main:x'", "branch"},
		{"dir up", "dir: configs", "dir: ../configs", "dir"},
		{"dir root", "dir: configs", "dir: /configs", "dir"},
		{"ssh without key", "https://github.com", "ssh://git@github.com", "key_file"},
		{"key for https", "    dir: configs", "    dir: configs\n    key_file: /k", "are for ssh"},
		{"file with folder", "file: config.json", "file: a/config.json", "without a folder"},
		{"file README", "file: config.json", "file: README.md", "without a folder"},
		{"no type", "type: application/json", "", "type must be"},
		{"merge of text", "type: application/json", "type: text/plain", "cannot be merged"},
		{"allow list of text", "type: application/json", "type: text/plain", "can only be all"},
		{"empty key in allow", "- battery_save", "- battery..save", "empty key"},
		{"half star", "- battery_save", "- battery_*", "whole key"},
		{"empty entry", "- battery_save", "- []", "without keys"},
		{"null in an entry", "[resource, service.name]", "[resource, ~]", "not a text"},
		{"empty key in an entry", "[resource, service.name]", "[resource, null, x]", "not a text"},
		{"number in an entry", "[resource, service.name]", "[resource, 1_0]", `"1_0" is not a text`},
		{"list in an entry", "[resource, service.name]", "[resource, [x]]", "not a text"},
		{"null in allow", "- battery_save", "- ~", "Put a number in quotes"},
		{"nothing in allow", "- battery_save", "-", "text or a list"},
		{"null in groups", "[phones]", "[phones, ~]", "empty element in a list"},
		{"null in files", "    files:\n", "    files:\n      -\n", "empty element in a list"},
		{"map in allow", "- battery_save", "- {a: b}", "text or a list"},
		{"agent name", "phone-a:", "Phone_A:", "a name has"},
		{"agent name start", "phone-a:", "-phone:", "a name has"},
		{"agent name long", "phone-a:", strings.Repeat("a", 64) + ":", "a name has"},
		{"no profile", "{profile: android", "{profile: androit", "no profile"},
		{"group twice", "[phones]", "[phones, phones]", "twice"},
		{"group name", "[phones]", "[../x]", "a name has"},
		{"repository", "repository: example/device-configs", "repository: device-configs", "OWNER/NAME"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := strings.Replace(good, tt.old, tt.new, 1)
			if text == good {
				t.Fatal("the test changes nothing")
			}
			_, err := Parse([]byte(text))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want one with %q", err, tt.want)
			}
		})
	}
}

func TestAllowHasNoDefault(t *testing.T) {
	head, rest, _ := strings.Cut(good, "        allow:")
	_, tail, _ := strings.Cut(rest, "agents:")
	for _, allow := range []string{"", "        allow:\n", "        allow: some\n"} {
		if _, err := Parse([]byte(head + allow + "agents:" + tail)); err == nil || !strings.Contains(err.Error(), "allow") {
			t.Errorf("%q: error %v", allow, err)
		}
	}
	if _, err := Parse([]byte(head + "        allow: all\nagents:" + tail)); err != nil {
		t.Errorf("all: %v", err)
	}
	if _, err := Parse([]byte(head + "        allow: []\nagents:" + tail)); err != nil {
		t.Errorf("an empty list allows nothing, and is no error: %v", err)
	}
}

func TestURLWithLoginIsNotShown(t *testing.T) {
	for _, url := range []string{
		"https://user:SECRET@github.com/a/b.git", "https://SECRET@github.com/a/b.git",
		"https://github.com/a/b.git?token=SECRET", "http://user:SECRET@github.com/a", "https://user:SECRET@git hub/%zz",
		"ssh://git:SECRET@github.com/a/b.git",
	} {
		text := strings.Replace(good, "https://github.com/example/device-configs.git", "'"+url+"'", 1)
		_, err := Parse([]byte(text))
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error %v", url, err)
		}
	}
}

func TestMatch(t *testing.T) {
	allow := Allow{Paths: [][]string{{"collectors", "*", "enabled"}, {"battery_save"}}}
	for path, want := range map[string]bool{
		"collectors/cpu/enabled":   true,
		"collectors/cpu/enabled/x": true,
		"collectors/cpu/interval":  false,
		"collectors/cpu":           false,
		"collectors/a/b/enabled":   false,
		"battery_save":             true,
		"battery_save/deep/er":     true,
		"Battery_save":             false,
		"":                         false,
	} {
		var keys []string
		if path != "" {
			keys = strings.Split(path, "/")
		}
		if got := allow.Match(keys); got != want {
			t.Errorf("Match(%q) = %v", path, got)
		}
	}
	if (Allow{Paths: [][]string{}}).Match([]string{"a"}) {
		t.Error("an empty list must allow nothing")
	}
}

func TestFormat(t *testing.T) {
	for contentType, want := range map[string]Format{
		"application/json": JSON, "application/yaml": YAML, "text/yaml": YAML, "application/x-yaml": YAML,
		"text/yaml; charset=utf-8": YAML, "text/plain": Opaque, "application/vnd.example+json": Opaque,
	} {
		if got := (File{Type: contentType}).Format(); got != want {
			t.Errorf("%s: %v", contentType, got)
		}
	}
}

func TestOrigin(t *testing.T) {
	git := func(url, branch, dir string) Source { return Source{Git: &Git{URL: url, Branch: branch, Dir: dir}} }
	seen := map[Origin]bool{}
	for _, source := range []Source{
		{Folder: "/a"}, {Folder: "/b"}, git("https://example.com/a", "main", "x"), git("https://example.com/b", "main", "x"),
		git("https://example.com/a", "next", "x"), git("https://example.com/a", "main", "y"),
	} {
		seen[source.Origin()] = true
	}
	if len(seen) != 6 {
		t.Errorf("%d origins: %v", len(seen), seen)
	}
	if got := git("https://me:SECRET@example.com/a", "main", "x").Origin(); !seen[got] {
		t.Errorf("the login is not a part of it: %v", got)
	}
}

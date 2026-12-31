package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// folder writes files below a new folder.
func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func command(t *testing.T, args ...string) (code int, out, errOut string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code = run(t.Context(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestOfflineCommands(t *testing.T) {
	text := fmt.Sprintf(serverConfig, "/not/there", "https://example.com/configs.git")
	configs := folder(t, map[string]string{
		"new.yaml":  text,
		"old.yaml":  strings.Replace(text, "  phone-b: {profile: android}\n", "", 1),
		"typo.yaml": strings.Replace(text, "branch", "brunch", 1),
	})
	cfg, oldCfg, typo := configs+"/new.yaml", configs+"/old.yaml", configs+"/typo.yaml"
	before := folder(t, map[string]string{"android/base/config.json": `{"battery_save": true}`})
	after := folder(t, map[string]string{"android/base/config.json": `{"battery_save": true}`, "android/groups/phones/config.json": `{"battery_save": false}`})
	bad := folder(t, map[string]string{"android/base/config.json": `{"batery_save": true}`})
	empty := folder(t, nil)

	for _, tt := range []struct {
		name   string
		args   []string
		code   int
		out    string
		errOut string
	}{
		{"check the config", []string{"check", "--config", cfg}, 0, "The server config is good.", ""},
		{"check a typo", []string{"check", "--config", typo}, 1, "", "brunch"},
		{"check the folder", []string{"check", "--config", cfg, "--dir", after}, 0, "2 agents, 2 with a config", ""},
		{"check an empty folder", []string{"check", "--config", cfg, "--dir", empty}, 0, "2 agents, 0 with a config", ""},
		{"check a bad folder", []string{"check", "--config", cfg, "--dir", bad}, 1, "", "batery_save is not allowed"},
		{"check no folder", []string{"check", "--config", cfg, "--dir", empty + "/missing"}, 1, "", "followed folder"},
		{"diff", []string{"diff", "--config", cfg, "--old", before, "--new", after}, 0, "phone-a:\n  - battery_save: true\n  + battery_save: false\n", ""},
		{"diff without a change", []string{"diff", "--config", cfg, "--old", after, "--new", after}, 0, "No agent gets a new config.", ""},
		{"diff as markdown", []string{"diff", "--config", cfg, "--old", before, "--new", after, "--markdown"}, 0, "**`phone-a`**\n\n```diff\n- battery_save: true\n", ""},
		{"diff of a bad change", []string{"diff", "--config", cfg, "--old", before, "--new", bad, "--markdown"}, 1, "not good", "batery_save"},
		{"diff from a bad state", []string{"diff", "--config", cfg, "--old", bad, "--new", after}, 0, "phone-b:\n  + battery_save: true", "batery_save"},
		{"diff of the server config", []string{"diff", "--config", cfg, "--old-config", oldCfg, "--old", before, "--new", before}, 0, "phone-b:\n  + battery_save: true", ""},
		{"no config", []string{"check"}, 2, "", "--config is missing"},
		{"no folders", []string{"diff", "--config", cfg}, 2, "", "--old is missing"},
		{"unknown flag", []string{"check", "--what"}, 2, "", "-what"},
		{"too many words", []string{"check", "--config", cfg, "more"}, 2, "", `"more" is not expected`},
		{"unknown command", []string{"start"}, 2, "", "opamp-roam serve"},
		{"help", []string{"--help"}, 0, "opamp-roam serve", ""},
		{"nothing", nil, 0, "opamp-roam serve", ""},
		{"version", []string{"version"}, 0, "\n", ""},
		{"serve without a config", []string{"serve", "--config", configs + "/missing.yaml"}, 1, "", "missing.yaml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errOut := command(t, tt.args...)
			if code != tt.code || !strings.Contains(out, tt.out) || !strings.Contains(errOut, tt.errOut) || tt.errOut == "" && errOut != "" {
				t.Errorf("code %d, want %d\nstdout: %s\nstderr: %s", code, tt.code, out, errOut)
			}
		})
	}
}

// GitHub refuses a comment with more than 65536 characters, and then nobody would see the error.
func TestLongErrorFitsIntoAComment(t *testing.T) {
	var names, wrong strings.Builder
	files := map[string]string{}
	for i := range 20 {
		fmt.Fprintf(&wrong, `"%s%d":1,`, strings.Repeat("k", 300), i)
	}
	for i := range 20 {
		fmt.Fprintf(&names, "  car-%d: {profile: android}\n", i)
		files[fmt.Sprintf("android/agents/car-%d/config.json", i)] = "{" + strings.TrimSuffix(wrong.String(), ",") + "}"
	}
	text := fmt.Sprintf(serverConfig, "/not/there", "https://example.com/configs.git")
	text = strings.Replace(text, "  phone-b: {profile: android}\n", names.String(), 1)
	cfg := folder(t, map[string]string{"server.yaml": text}) + "/server.yaml"
	code, out, errOut := command(t, "diff", "--config", cfg, "--old", folder(t, nil), "--new", folder(t, files), "--markdown")
	if code != 1 || len(errOut) < 65536 || len(out) > 60000 || !strings.HasSuffix(out, "…\n```\n") {
		t.Errorf("code %d, %d bytes for the comment, %d in the log", code, len(out), len(errOut))
	}
}

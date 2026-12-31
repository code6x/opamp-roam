// Package gittest makes git repos for tests.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Repo is a git repo with a work tree, on the branch main.
type Repo struct {
	Dir string
	t   testing.TB
}

// New makes an empty repo.
func New(t testing.TB) *Repo {
	t.Helper()
	r := &Repo{Dir: t.TempDir(), t: t}
	r.Git("init", "--quiet", "--initial-branch=main")
	return r
}

// URL is the address for the server.
func (r *Repo) URL() string { return "file://" + r.Dir }

// Git runs a git command in the repo and returns its output.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Write puts files into the work tree. A nil body removes the file.
func (r *Repo) Write(files map[string][]byte) {
	r.t.Helper()
	for name, body := range files {
		path := filepath.Join(r.Dir, name)
		if body == nil {
			if err := os.Remove(path); err != nil {
				r.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

// Commit writes text files, commits all, and returns the commit.
func (r *Repo) Commit(files map[string]string) string {
	r.t.Helper()
	bodies := map[string][]byte{}
	for name, body := range files {
		bodies[name] = []byte(body)
	}
	r.Write(bodies)
	return r.CommitAll()
}

// CommitAll commits the work tree and returns the commit.
func (r *Repo) CommitAll() string {
	r.t.Helper()
	r.Git("add", "--all")
	r.Git("commit", "--quiet", "--allow-empty", "--message=test")
	return r.Git("rev-parse", "HEAD")
}

package source

import (
	"context"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/gittest"
)

func follow(t *testing.T, url string) *Git {
	return NewGit(config.Git{URL: url, Branch: "main", Dir: "configs"}, t.TempDir())
}

func mustFetch(t *testing.T, g *Git, seen string) *Snapshot {
	t.Helper()
	snap, err := g.Fetch(t.Context(), seen)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestGitFollowsABranch(t *testing.T) {
	repo := gittest.New(t)
	first := repo.Commit(map[string]string{"configs/p/base/c.json": "{}\r\n", "configs/README.md": "", "other/x y": "not read"})
	g := follow(t, repo.URL())

	snap := mustFetch(t, g, "")
	if snap.Revision != first || len(snap.Files) != 2 || string(snap.Files["p/base/c.json"]) != "{}\r\n" {
		t.Fatalf("first: %+v", snap)
	}
	if again := mustFetch(t, g, first); again != nil {
		t.Errorf("the same revision was read again: %+v", again)
	}
	second := repo.Commit(map[string]string{"configs/p/base/c.json": "2"})
	if snap := mustFetch(t, g, first); snap.Revision != second || string(snap.Files["p/base/c.json"]) != "2" {
		t.Errorf("second: %+v", snap)
	}
}

func TestGitWithForcePush(t *testing.T) {
	repo := gittest.New(t)
	first := repo.Commit(map[string]string{"configs/a": "1"})
	second := repo.Commit(map[string]string{"configs/a": "2"})
	g := follow(t, repo.URL())
	mustFetch(t, g, "")
	repo.Git("reset", "--quiet", "--hard", first)
	third := repo.Commit(map[string]string{"configs/a": "3"})
	if snap := mustFetch(t, g, second); snap.Revision != third || string(snap.Files["a"]) != "3" {
		t.Errorf("after a force push: %+v", snap)
	}
	repo.Git("reset", "--quiet", "--hard", first)
	if snap := mustFetch(t, g, third); snap.Revision != first {
		t.Errorf("back to an old commit: %+v", snap)
	}
}

func TestGitUsesNoFiltersAndNoAttributes(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit(map[string]string{".gitattributes": "* text eol=crlf ident\n", "configs/a": "x\n$Id$\n"})
	if snap := mustFetch(t, follow(t, repo.URL()), ""); string(snap.Files["a"]) != "x\n$Id$\n" {
		t.Errorf("content: %q", snap.Files["a"])
	}
}

func TestGitRefusesAWrongTree(t *testing.T) {
	for _, tt := range []struct {
		name string
		make func(r *gittest.Repo)
		want string
	}{
		{"symlink", func(r *gittest.Repo) {
			r.Git("config", "core.symlinks", "true")
			_ = os.Symlink("/etc/passwd", filepath.Join(r.Dir, "configs", "link"))
		}, `"link" is a symlink`},
		{"submodule", func(r *gittest.Repo) {
			r.Git("update-index", "--add", "--cacheinfo", "160000,"+r.Git("rev-parse", "HEAD")+",configs/sub")
		}, `"sub" is not a file`},
		{"big file", func(r *gittest.Repo) {
			r.Write(map[string][]byte{"configs/big": make([]byte, maxFile+1)})
		}, `"big" is over the limit`},
		{"new line in a name", func(r *gittest.Repo) { r.Write(map[string][]byte{"configs/a\nb": {}}) }, "a name may have only"},
		{"tab in a name", func(r *gittest.Repo) { r.Write(map[string][]byte{"configs/a\tb": {}}) }, "a name may have only"},
		{"not Latin", func(r *gittest.Repo) { r.Write(map[string][]byte{"configs/име": {}}) }, "a name may have only"},
		{"hidden file", func(r *gittest.Repo) { r.Write(map[string][]byte{"configs/.env": {}}) }, "a name may have only"},
		{"no folder", func(r *gittest.Repo) { r.Git("mv", "configs", "config") }, `no folder "configs"`},
		{"the folder is a file", func(r *gittest.Repo) {
			r.Git("rm", "--quiet", "-r", "configs")
			r.Write(map[string][]byte{"configs": {}})
		}, `no folder "configs"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := gittest.New(t)
			good := repo.Commit(map[string]string{"configs/a": "1"})
			tt.make(repo)
			var commit string
			if tt.name == "submodule" {
				repo.Git("commit", "--quiet", "--message=sub")
				commit = repo.Git("rev-parse", "HEAD")
			} else {
				commit = repo.CommitAll()
			}
			_, err := follow(t, repo.URL()).Fetch(t.Context(), good)
			var bad *BadRevisionError
			if !errors.As(err, &bad) || bad.Revision != commit || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want a bad revision with %q", err, tt.want)
			}
		})
	}
}

// A few objects can stand for very many files: each level has the level below 10 times.
func TestGitTreeWithVeryManyFiles(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit(map[string]string{"x": "x"})
	level := "100644 blob " + repo.Git("rev-parse", "HEAD:x")
	for range 7 {
		var tree strings.Builder
		for i := range 10 {
			fmt.Fprintf(&tree, "%s\tf%d\n", level, i)
		}
		repo.Write(map[string][]byte{".git/tree": []byte(tree.String())})
		level = "040000 tree " + repo.Git("-c", "alias.make=!git mktree < .git/tree", "make")
	}
	repo.Write(map[string][]byte{".git/tree": []byte(level + "\tconfigs\n")})
	commit := repo.Git("commit-tree", "-m", "many", repo.Git("-c", "alias.make=!git mktree < .git/tree", "make"))
	repo.Git("update-ref", "refs/heads/main", commit)
	_, err := follow(t, repo.URL()).Fetch(t.Context(), "")
	var bad *BadRevisionError
	if !errors.As(err, &bad) || bad.Revision != commit || !strings.Contains(err.Error(), "more than 10000 files") {
		t.Errorf("error %v", err)
	}
}

func TestGitRepairsItsCache(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit(map[string]string{"configs/a": "1"})
	g := follow(t, repo.URL())
	mustFetch(t, g, "")
	if err := os.WriteFile(filepath.Join(g.repo, "config"), []byte("[broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Fetch(t.Context(), ""); err == nil {
		t.Fatal("the cache should be broken")
	}
	mustFetch(t, g, "")
}

func random(size int) []byte {
	data := make([]byte, size)
	_, _ = rand.Read(data)
	return data
}

// Files that are not in the followed folder come too, and the ones of old commits stay.
func TestGitCacheStaysSmall(t *testing.T) {
	repo := gittest.New(t)
	g := follow(t, repo.URL())
	g.maxCache = 1 << 20
	seen := ""
	for i := range 6 {
		repo.Write(map[string][]byte{"other": random(600 << 10), "configs/a": {byte('0' + i)}})
		repo.CommitAll()
		snap := mustFetch(t, g, seen)
		if snap == nil || string(snap.Files["a"]) != strconv.Itoa(i) {
			t.Fatalf("commit %d: %+v", i, snap)
		}
		seen = snap.Revision
		if size := dirSize(g.repo); size > 2*g.maxCache {
			t.Errorf("commit %d: the cache has %d bytes", i, size)
		}
	}
}

func TestFileWithTwoNamesCountsOnce(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tmp_pack"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "tmp_pack"), filepath.Join(dir, "pack")); err != nil {
		t.Fatal(err)
	}
	if size := dirSize(dir); size != 1000 {
		t.Errorf("%d bytes", size)
	}
}

func TestGitFetchThatIsTooBig(t *testing.T) {
	repo := gittest.New(t)
	good := repo.Commit(map[string]string{"configs/a": "1"})
	g := follow(t, repo.URL())
	g.maxCache = 1 << 20
	mustFetch(t, g, "")
	repo.Write(map[string][]byte{"other": random(2 << 20)})
	repo.CommitAll()
	if _, err := g.Fetch(t.Context(), good); !errors.Is(err, errTooMuch) {
		t.Errorf("error %v", err)
	}
	if size := dirSize(g.repo); size != 0 {
		t.Errorf("%d bytes stay on the disk", size)
	}
	repo.Write(map[string][]byte{"other": nil, "configs/a": []byte("2")})
	repo.CommitAll()
	if snap := mustFetch(t, g, good); string(snap.Files["a"]) != "2" {
		t.Errorf("after the big file is gone: %+v", snap)
	}
}

// slowly sends an answer in small parts, and counts them.
type slowly struct {
	http.ResponseWriter
	sent *atomic.Int64
}

func (s slowly) Write(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	s.sent.Add(int64(len(p)))
	return s.ResponseWriter.Write(p)
}

func TestGitFetchIsStoppedOnItsWay(t *testing.T) {
	repo := gittest.New(t)
	repo.Write(map[string][]byte{"other": random(16 << 20), "configs/a": {}})
	repo.CommitAll()
	var sent atomic.Int64
	url := httpsRepo(t, repo, func(*http.Request) bool { return true }, func(w http.ResponseWriter) http.ResponseWriter { return slowly{w, &sent} })
	g := follow(t, url)
	g.maxCache = 1 << 20
	if _, err := g.Fetch(t.Context(), ""); !errors.Is(err, errTooMuch) {
		t.Errorf("error %v", err)
	}
	if n := sent.Load(); n > 12<<20 {
		t.Errorf("%d bytes were sent", n)
	}
}

func TestGitErrors(t *testing.T) {
	repo := gittest.New(t)
	g := follow(t, repo.URL())
	var bad *BadRevisionError
	if _, err := g.Fetch(t.Context(), ""); err == nil || errors.As(err, &bad) {
		t.Errorf("a missing branch is a fault of the source: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Fetch(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("after a stop: %v", err)
	}
	g.cfg.URL = "ext::sh -c touch% /tmp/evil"
	if _, err := g.Fetch(t.Context(), ""); err == nil {
		t.Error("another protocol must not work")
	}
}

func TestGitReadsNoConfigOfTheUser(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit(map[string]string{"configs/a": "1"})
	home := t.TempDir()
	config := []byte("[url \"file:///nowhere\"]\n\tinsteadOf = file://\n")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_PARAMETERS", "'url.file:///nowhere.insteadof'='file://'")
	mustFetch(t, follow(t, repo.URL()), "")
}

const testToken = "test-token-SECRET-0123456789"

// httpsRepo serves a repo with the real server part of git, behind a login.
func httpsRepo(t *testing.T, repo *gittest.Repo, login func(r *http.Request) bool, wrap ...func(http.ResponseWriter) http.ResponseWriter) string {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, statErr := os.Stat(backend); err != nil || statErr != nil {
		t.Skip("git-http-backend is not here")
	}
	handler := &cgi.Handler{Path: backend, Env: []string{
		"GIT_PROJECT_ROOT=" + repo.Dir, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null"}}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !login(r) {
			w.Header().Set("WWW-Authenticate", "Basic")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		for _, wrapped := range wrap {
			w = wrapped(w)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	trust(t, server)
	return server.URL + "/.git"
}

// trust lets git accept the certificate of a test server. All test servers have the same one.
func trust(t *testing.T, server *httptest.Server) {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}
	if err := os.WriteFile(ca, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
}

func withToken(t *testing.T, url, token string) *Git {
	t.Helper()
	g := follow(t, url)
	g.cfg.TokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(g.cfg.TokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return g
}

func hasToken(r *http.Request) bool {
	_, password, _ := r.BasicAuth()
	return password == testToken
}

func TestGitTokenOverHTTPS(t *testing.T) {
	repo := gittest.New(t)
	commit := repo.Commit(map[string]string{"configs/a": "1"})
	url := httpsRepo(t, repo, hasToken)
	if snap := mustFetch(t, withToken(t, url, testToken), ""); snap.Revision != commit {
		t.Errorf("snapshot: %+v", snap)
	}
	_, err := withToken(t, url, "wrong-token-SECRET").Fetch(t.Context(), "")
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("with a wrong token: %v", err)
	}
	if _, err := follow(t, url).Fetch(t.Context(), ""); err == nil {
		t.Error("without a token it must fail, and not ask")
	}
}

func TestGitTokenStaysWithItsRepo(t *testing.T) {
	var leaked, asked atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(true)
		leaked.Store(leaked.Load() || r.Header.Get("Authorization") != "")
	}))
	defer other.Close()
	redirect := httptest.NewTLSServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer redirect.Close()
	trust(t, redirect)
	_, err := withToken(t, redirect.URL+"/repo.git", testToken).Fetch(t.Context(), "")
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Errorf("a redirect must not be followed: %v", err)
	}
	if asked.Load() || leaked.Load() {
		t.Errorf("the other server was asked: %v, with the token: %v", asked.Load(), leaked.Load())
	}
	g := withToken(t, "https://git.example.com/a/b.git", testToken)
	for _, setting := range g.env(testToken) {
		if strings.Contains(strings.ToLower(setting), "extraheader") && !strings.Contains(setting, "=http.https://git.example.com/a/b.git.extraHeader") {
			t.Errorf("the token is not limited to the repo: %s", setting)
		}
	}
}

func TestGitServerThatHangs(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	defer server.Close()
	defer close(stop)
	trust(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := follow(t, server.URL).Fetch(ctx, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v", err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("it took %v: git and its helper must end at once", took)
	}
}

func TestGitTokenFile(t *testing.T) {
	for _, content := range []string{"", "two words", "line\nline"} {
		if _, err := withToken(t, "https://example.com/a.git", content).token(); err == nil || strings.Contains(err.Error(), "line") {
			t.Errorf("%q: error %v", content, err)
		}
	}
	g := withToken(t, "https://example.com/a.git", testToken)
	os.Remove(g.cfg.TokenFile)
	if _, err := g.Fetch(t.Context(), ""); err == nil {
		t.Error("a missing token file must be an error")
	}
}

func TestRedact(t *testing.T) {
	in := "fatal: https://user:PASS@example.com/x: " + testToken + " " + basicLogin(testToken) + " ssh://git@example.com"
	got := redact(in, testToken)
	if strings.Contains(got, "PASS") || strings.Contains(got, "SECRET") || strings.Contains(got, basicLogin(testToken)) ||
		!strings.Contains(got, "https://***@example.com/x") {
		t.Errorf("got %s", got)
	}
}

func TestEnvironment(t *testing.T) {
	g := NewGit(config.Git{URL: "ssh://git@example.com/a.git", Branch: "main", KeyFile: "/k", KnownHostsFile: "/h"}, "/state")
	env := strings.Join(g.env(""), "\n")
	for _, want := range []string{"-i /k", "UserKnownHostsFile=/h", "StrictHostKeyChecking=yes", "BatchMode=yes", "GIT_ALLOW_PROTOCOL=ssh",
		"HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"=fetch.unpackLimit\n", "=core.bigFileThreshold\n", "=pack.threads\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("%q is missing in %s", want, env)
		}
	}
}

func TestGitVersion(t *testing.T) {
	for out, ok := range map[string]bool{
		"git version 2.32.0\n": true, "git version 2.47.3": true, "git version 3.0.1": true,
		"git version 2.39.5 (Apple Git-154)": true, "git version 2.31.9": false, "git version 1.9": false, "nothing": false,
	} {
		if err := checkGitVersion(out); (err == nil) != ok {
			t.Errorf("%q: %v", out, err)
		}
	}
	if err := CheckGit(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestLimitedOutput(t *testing.T) {
	strict, loose := &limited{max: 5}, &limited{max: 5, drop: true}
	for _, l := range []*limited{strict, loose} {
		if _, err := l.Write([]byte("1234")); err != nil {
			t.Error(err)
		}
	}
	if _, err := strict.Write([]byte("56")); err == nil {
		t.Error("too much output must be an error")
	}
	if n, err := loose.Write([]byte("56")); n != 2 || err != nil || loose.buf.String() != "12345" {
		t.Errorf("n %d, error %v, kept %q", n, err, loose.buf.String())
	}
}

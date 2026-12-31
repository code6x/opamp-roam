package follow

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/source"
)

// fakeSource gives what the test puts in.
type fakeSource struct {
	mu       sync.Mutex
	revision string
	body     string
	err      error
	hang     bool
	asked    []time.Time
}

func (s *fakeSource) Fetch(ctx context.Context, seen string) (*source.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, time.Now())
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.revision == seen {
		return nil, nil
	}
	return &source.Snapshot{Revision: s.revision, Files: map[string][]byte{"p/base/c.json": []byte(s.body)}}, nil
}

// give sets what comes next.
func (s *fakeSource) give(revision, body string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revision, s.body, s.err = revision, body, err
}

func (s *fakeSource) times() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

// pass moves the clock of the test, and waits for all that happens then.
func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

type fixture struct {
	*Follower
	log bytes.Buffer

	usedMu sync.Mutex
	used   []string // revision=body
}

func start(dir string, allow config.Allow, src *fakeSource) *fixture {
	cfg := &config.Config{
		StateDir: dir,
		Source:   config.Source{Poll: time.Minute},
		Agents:   map[string]config.Agent{"a": {Profile: "p"}},
		Profiles: map[string]config.Profile{"p": {Files: []config.File{{File: "c.json", Type: "application/json", Allow: allow}}}},
	}
	f := &fixture{}
	f.Follower = New(cfg, src, slog.New(slog.NewTextHandler(&f.log, nil)), func(revision string, configs map[string]*render.Config) {
		f.usedMu.Lock()
		defer f.usedMu.Unlock()
		f.used = append(f.used, revision+"="+string(configs["a"].Files[0].Body))
	})
	return f
}

// during runs the follower for some time of a clock that the test owns.
func (f *fixture) during(t *testing.T, d time.Duration, step func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	pass(d)
	if step != nil {
		step()
	}
	cancel()
	<-done
}

func (f *fixture) wantUsed(t *testing.T, want ...string) {
	t.Helper()
	f.usedMu.Lock()
	defer f.usedMu.Unlock()
	if got := strings.Join(f.used, " "); got != strings.Join(want, " ") {
		t.Errorf("used %q, want %q\n%s", got, want, &f.log)
	}
}

var all = config.Allow{All: true}

func TestBadRevisionKeepsTheGoodOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{revision: "r1", body: "1"}
		f := start(t.TempDir(), all, src)
		f.during(t, time.Second, func() {
			f.wantUsed(t, "r1=1")
			src.give("r2", "{", nil)
			pass(10 * time.Minute)
			f.wantUsed(t, "r1=1")
			s := f.Status()
			if s.Revision != "r1" || s.RefusedRevision != "r2" || s.RefusedReason == "" || s.SourceError != "" {
				t.Errorf("status: %+v", s)
			}
			if n := strings.Count(f.log.String(), "is not used"); n != 1 {
				t.Errorf("logged %d times", n)
			}
			if len(src.times()) != 11 {
				t.Errorf("asked %d times: a bad commit must not slow the server down", len(src.times()))
			}
			src.give("", "", &source.BadRevisionError{Revision: "r3", Err: errors.New("a symlink")})
			pass(time.Minute)
			if s := f.Status(); s.RefusedRevision != "r3" || s.Revision != "r1" {
				t.Errorf("status: %+v", s)
			}
			src.give("r1", "1", nil)
			pass(time.Minute)
			if s := f.Status(); s.RefusedRevision != "" || s.Revision != "r1" {
				t.Errorf("after a revert, status: %+v", s)
			}
			src.give("r4", "4", nil)
			pass(time.Minute)
			f.wantUsed(t, "r1=1", "r1=1", "r4=4")
		})
	})
}

func TestRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start(dir, all, &fakeSource{revision: "r1", body: "1"}).during(t, time.Second, nil)

		down := start(dir, all, &fakeSource{err: errors.New("no network")})
		down.during(t, time.Second, nil)
		down.wantUsed(t, "r1=1")
		if s := down.Status(); s.Revision != "r1" || s.SourceError != "no network" {
			t.Errorf("status: %+v", s)
		}

		bad := start(dir, all, &fakeSource{revision: "r2", body: "{"})
		bad.during(t, time.Second, nil)
		bad.wantUsed(t, "r1=1")

		newer := start(dir, all, &fakeSource{revision: "r3", body: "3"})
		newer.during(t, time.Second, nil)
		newer.wantUsed(t, "r3=3") // the older one that is saved must not go out first

		slow := start(dir, all, &fakeSource{hang: true})
		slow.during(t, firstTry-time.Second, func() {
			slow.wantUsed(t)
			pass(2 * time.Second)
			slow.wantUsed(t, "r3=3")
		})
	})
}

func TestRestartWithAStricterAllowList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start(dir, all, &fakeSource{revision: "r1", body: `{"x":1}`}).during(t, time.Second, nil)
		strict := config.Allow{Paths: [][]string{{"y"}}}
		src := &fakeSource{err: errors.New("no network")}
		f := start(dir, strict, src)
		f.during(t, time.Second, func() {
			f.wantUsed(t)
			if !strings.Contains(f.log.String(), "does not pass the server config of now") || f.Status().Revision != "" {
				t.Errorf("log:\n%s", &f.log)
			}
			src.give("r1", `{"x":1}`, nil)
			pass(time.Minute)
			f.wantUsed(t)
			src.give("r2", `{"y":2}`, nil)
			pass(time.Minute)
			f.wantUsed(t, `r2={"y":2}`)
		})
	})
}

func TestDelayGrows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &fakeSource{err: errors.New("no network")}
		f := start(t.TempDir(), all, src)
		f.during(t, 45*time.Minute, func() {
			var minutes []int
			for i := 1; i < len(src.times()); i++ {
				minutes = append(minutes, int(src.times()[i].Sub(src.times()[i-1]).Minutes()))
			}
			want := []int{1, 2, 4, 8, 10, 10}
			for i := range want {
				if i >= len(minutes) || minutes[i] != want[i] {
					t.Fatalf("minutes between two tries: %v, want %v", minutes, want)
				}
			}
			if n := strings.Count(f.log.String(), "cannot be read"); n != 1 {
				t.Errorf("the same error is logged %d times", n)
			}
			src.give("r1", "1", nil)
			pass(20 * time.Minute)
			f.wantUsed(t, "r1=1")
			if f.delay() != time.Minute || f.Status().SourceError != "" {
				t.Errorf("delay %v, status %+v", f.delay(), f.Status())
			}
		})
	})
	f := start("", all, nil)
	f.cfg.Source.Poll, f.failures = time.Hour, 5
	if f.delay() != time.Hour {
		t.Errorf("delay %v: a failure must not make it shorter", f.delay())
	}
}

func TestRevisionThatCannotBeSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir() + "/missing"
		src := &fakeSource{revision: "r1", body: "1"}
		f := start(dir, all, src)
		f.during(t, time.Second, func() {
			f.wantUsed(t)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			pass(time.Minute)
			f.wantUsed(t, "r1=1")
		})
	})
}

// copyState is what a program that is killed now would leave.
func copyState(t *testing.T, dir string) string {
	t.Helper()
	left := t.TempDir()
	if err := os.CopyFS(left, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	return left
}

// rendering runs a follower that hangs in the render of a revision, and then does something.
func rendering(t *testing.T, f *fixture, revision string, step func(stop func())) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	hangs, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.render = func(cfg *config.Config, files map[string][]byte) (map[string]*render.Config, error) {
		if string(files["p/base/c.json"]) == revision {
			close(hangs)
			<-goOn
		}
		return render.Render(cfg, files)
	}
	go func() { f.Run(ctx); close(done) }()
	<-hangs
	step(cancel)
	close(goOn)
	cancel()
	<-done
}

func TestRevisionThatEndsTheProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start(dir, all, &fakeSource{revision: "r1", body: "1"}).during(t, time.Second, nil)
		rendering(t, start(dir, all, &fakeSource{revision: "r2", body: "2"}), "2", func(func()) { dir = copyState(t, dir) })

		for range 3 { // each start leaves the mark for the next one
			src := &fakeSource{revision: "r2", body: "2"}
			f := start(dir, all, src)
			f.during(t, 10*time.Minute, func() {
				f.wantUsed(t, "r1=1")
				if s := f.Status(); s.Revision != "r1" || s.RefusedRevision != "r2" || !strings.Contains(s.RefusedReason, "ended while it checked") {
					t.Errorf("status: %+v", s)
				}
			})
		}
		src := &fakeSource{revision: "r2", body: "2"}
		f := start(dir, all, src)
		f.during(t, time.Second, func() {
			src.give("r3", "3", nil)
			pass(time.Minute)
			src.give("r2", "2", nil)
			pass(time.Minute)
			f.wantUsed(t, "r1=1", "r3=3", "r2=2") // a new revision takes the mark away
		})
	})
}

// A kill after the render has nothing to do with the revision.
func TestNoMarkAfterTheRender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		src := &fakeSource{revision: "r1", body: "1"}
		check := func() {
			if _, err := os.Stat(filepath.Join(dir, triedFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the mark is there: %v", err)
			}
		}
		start(dir, all, src).during(t, time.Second, func() {
			check()
			src.give("r2", "{", nil)
			pass(time.Minute)
			check()
		})
		start(dir, all, &fakeSource{err: errors.New("no network")}).during(t, time.Second, check)
	})
}

func TestSavedRevisionThatEndsTheProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		down := errors.New("no network")
		start(dir, all, &fakeSource{revision: "r1", body: "1"}).during(t, time.Second, nil)
		rendering(t, start(dir, all, &fakeSource{err: down}), "1", func(func()) { dir = copyState(t, dir) })
		f := start(dir, all, &fakeSource{err: down})
		f.during(t, time.Second, func() { f.wantUsed(t) })
	})
}

func TestStopLeavesNoMark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		src := &fakeSource{revision: "r1", body: "1"}
		rendering(t, start(dir, all, src), "1", func(stop func()) {
			stop()
			synctest.Wait()
			dir = copyState(t, dir) // killed, because the render takes too long
		})
		f := start(dir, all, src)
		f.during(t, time.Second, func() { f.wantUsed(t, "r1=1") })
	})
}

// The first try has a limit of time. It is for the source, not for the render, and it is no stop.
func TestSlowRenderKeepsItsMark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		src := &fakeSource{revision: "r1", body: "1"}
		rendering(t, start(dir, all, src), "1", func(func()) {
			pass(2 * firstTry)
			dir = copyState(t, dir)
		})
		f := start(dir, all, src)
		f.during(t, time.Second, func() { f.wantUsed(t) })
	})
}

func TestSavedRevisionOfAnotherSource(t *testing.T) {
	git := func(url, branch, dir string) config.Source {
		return config.Source{Git: &config.Git{URL: url, Branch: branch, Dir: dir}, Poll: time.Minute}
	}
	first := git("ssh://SECRET@git.example.com/a.git", "main", "x")
	for name, tt := range map[string]struct {
		source config.Source
		used   []string
	}{
		"the same":       {first, []string{"r1=1"}},
		"another login":  {git("ssh://git@git.example.com/a.git", "main", "x"), []string{"r1=1"}},
		"another url":    {git("ssh://SECRET@git.example.com/b.git", "main", "x"), nil},
		"another branch": {git("ssh://SECRET@git.example.com/a.git", "next", "x"), nil},
		"another dir":    {git("ssh://SECRET@git.example.com/a.git", "main", ""), nil},
		"a folder":       {config.Source{Folder: "/srv/configs", Poll: time.Minute}, nil},
	} {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			f := start(dir, all, &fakeSource{revision: "r1", body: "1"})
			f.cfg.Source = first
			f.during(t, time.Second, nil)
			f = start(dir, all, &fakeSource{err: errors.New("no network")})
			f.cfg.Source = tt.source
			f.during(t, time.Second, nil)
			t.Log(name)
			f.wantUsed(t, tt.used...)
			if data, err := os.ReadFile(dir + "/" + savedFile); err != nil || bytes.Contains(data, []byte("SECRET")) {
				t.Errorf("saved: %s, error %v", data, err)
			}
		})
	}
}

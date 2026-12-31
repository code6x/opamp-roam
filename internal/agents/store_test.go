package agents

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/code6x/opamp-roam/internal/render"
)

func newStore(t *testing.T, dir string) (*Store, *bytes.Buffer) {
	var log bytes.Buffer
	return NewStore(dir, []string{"a", "b"}, slog.New(slog.NewTextHandler(&log, nil))), &log
}

func wanted(hashes ...string) map[string]*render.Config {
	configs := map[string]*render.Config{}
	for i, name := range []string{"a", "b"} {
		configs[name] = &render.Config{}
		if i < len(hashes) {
			configs[name].Hash = hashes[i]
		}
	}
	return configs
}

func report(s *Store, hash string, result Result, reason string) Agent {
	raw, _ := hex.DecodeString(hash)
	a := s.Update("a", func(a *Agent) { a.SetReport(Report{Hash: raw, Result: result, Reason: reason}) })
	return a
}

func TestStates(t *testing.T) {
	s, log := newStore(t, t.TempDir())
	yes, no := true, false
	health := func(healthy *bool) Agent {
		a := s.Update("a", func(a *Agent) { a.SetHealth(healthy, "text") })
		return a
	}
	step := func(name string, a Agent, want State) {
		t.Helper()
		if a.State != want {
			t.Errorf("%s: %s, want %s", name, a.State, want)
		}
	}
	step("start", s.List()[0], None)
	s.Publish("r1", wanted("aa"))
	step("wanted", s.List()[0], Waiting)
	step("applying", report(s, "aa", ResultApplying, ""), Waiting)
	step("applied, no health", report(s, "aa", ResultApplied, ""), Active)
	step("messages are missing", s.Update("a", func(a *Agent) { a.Incomplete = true }), Applied)
	step("the full state is there", s.Update("a", func(a *Agent) { a.Incomplete = false }), Active)
	step("not healthy", health(&no), Applied)
	step("healthy", health(&yes), Active)
	s.Publish("r2", wanted("bb"))
	step("new config", s.List()[0], Waiting)
	step("old hash again", report(s, "aa", ResultApplied, ""), Waiting)
	refused := report(s, "bb", ResultFailed, "bad\nkey\x1b")
	step("failed", refused, Refused)
	if refused.Reason != "bad key" || refused.Running != (Config{"aa", "r1"}) {
		t.Errorf("reason %q, running %v", refused.Reason, refused.Running)
	}
	s.Publish("r3", wanted(""))
	step("no config", s.List()[0], None)
	if lines := strings.Count(log.String(), "agent state"); lines != 9 {
		t.Errorf("%d log lines, want one for each change of a state:\n%s", lines, log)
	}
}

func TestRevisionOfAConfig(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	s.Publish("r1", wanted("aa"))
	s.Publish("r2", wanted("aa"))
	if got := s.List()[0].Wanted; got.Revision != "r1" {
		t.Errorf("a commit that changes nothing for the agent must not count: %v", got)
	}
	s.Publish("r3", wanted("bb"))
	s.Publish("r4", wanted("cc"))
	if got := report(s, "bb", ResultApplied, "").Running; got != (Config{"bb", "r3"}) {
		t.Errorf("running %v", got)
	}
	if got := report(s, "ff", ResultApplied, "").Running; got != (Config{"ff", ""}) {
		t.Errorf("an unknown config: running %v", got)
	}
	s.Publish("r5", wanted("bb"))
	if got := s.List()[0].Wanted; got.Revision != "r5" {
		t.Errorf("a config that comes back is a change: %v", got)
	}
	for i := range 3 * maxKnown {
		s.Publish(fmt.Sprint("n", i), wanted(fmt.Sprintf("%04x", i)))
	}
	if got := len(s.List()[0].Known); got != maxKnown {
		t.Errorf("%d known configs", got)
	}
}

// An agent can come back after many commits. What it got before it went away has a name still.
func TestRevisionOfTheLastOffer(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	s.Publish("r1", wanted("aa"))
	s.Update("a", func(a *Agent) { a.SetOffered(time.Now()) })
	for i := range 3 * maxKnown {
		s.Publish(fmt.Sprint("n", i), wanted(fmt.Sprintf("%04x", i)))
	}
	if got := report(s, "aa", ResultApplied, "").Running; got != (Config{"aa", "r1"}) {
		t.Errorf("running %v", got)
	}
}

func TestAgentWithoutAConfigRunsNothing(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	s.Publish("r1", wanted("aa"))
	report(s, "aa", ResultApplied, "")
	if got := report(s, "", "", ""); got.Running != (Config{}) || got.State != Waiting {
		t.Errorf("after an empty hash: %+v", got)
	}
	if got := report(s, "aa", ResultFailed, "no"); got.Running != (Config{}) || got.State != Refused {
		t.Errorf("after it refused its first config: %+v", got)
	}
}

// A refusal is about the config that is wanted now.
func TestRefusal(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	s.Publish("r1", wanted("aa"))
	report(s, "aa", ResultFailed, "no")
	if got := report(s, "aa", ResultApplying, ""); got.State != Refused || got.Reason != "no" {
		t.Errorf("it tries again: %+v", got)
	}
	if got := report(s, "aa", ResultApplied, ""); got.State != Active || got.Reason != "" {
		t.Errorf("it took it after all: %+v", got)
	}
	s.Publish("r2", wanted("bb"))
	if got := report(s, "aa", ResultFailed, "late"); got.State != Waiting {
		t.Errorf("a late report about an older config: %+v", got)
	}
	s.Publish("r3", wanted("aa"))
	if got := s.List()[0]; got.State != Refused || got.Reason != "late" {
		t.Errorf("the older config is wanted again: %+v", got)
	}
}

func TestPublishGivesTheConfig(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	if _, config := s.Get("a"); config != nil {
		t.Errorf("before a good revision: %v", config)
	}
	s.Publish("r1", wanted("aa"))
	if _, config := s.Get("a"); config == nil || config.Hash != "aa" {
		t.Errorf("after it: %v", config)
	}
	if _, config := s.Get("b"); config != nil {
		t.Errorf("an agent without a file: %v", config)
	}
}

func TestStateAfterARestart(t *testing.T) {
	dir := t.TempDir()
	s, _ := newStore(t, dir)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	now := time.Now().Truncate(time.Second)
	s.Publish("r1", wanted("aa", "bb"))
	report(s, "aa", ResultApplied, "")
	s.Update("a", func(a *Agent) { a.LastContact, a.Open = now, true; a.SetVersion("1.2"); a.SetOffered(now) })
	cancel()
	<-done

	s, log := newStore(t, dir)
	a := s.List()[0]
	if a.State != Active || a.Wanted != (Config{"aa", "r1"}) || a.Version != "1.2" || a.Offered != a.Wanted || !a.LastContact.Equal(now) || a.Open {
		t.Errorf("after a restart: %+v", a)
	}
	s.Publish("r2", wanted("aa", "bb"))
	if a := s.List()[0]; a.Wanted.Revision != "r1" || strings.Contains(log.String(), "agent state") {
		t.Errorf("the same config after a restart is no change: %+v\n%s", a, log)
	}
}

func TestChangeBeforeRunIsSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, _ := newStore(t, dir)
		s.Publish("r1", wanted("aa"))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { s.Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		synctest.Wait()
		// No clean end: this is what a crash leaves.
		if after, _ := newStore(t, dir); after.List()[0].Wanted.Hash != "aa" {
			t.Error("not saved")
		}
		s.Publish("r2", wanted("bb"))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if after, _ := newStore(t, dir); after.List()[0].Wanted.Hash != "bb" {
			t.Error("a change is not saved soon")
		}
	})
}

func TestBrokenStateFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, log := newStore(t, dir)
	if len(s.List()) != 2 || !strings.Contains(log.String(), "cannot be read") {
		t.Errorf("agents %v, log %s", s.List(), log)
	}
}

func TestConnected(t *testing.T) {
	now := time.Now()
	for name, tt := range map[string]struct {
		agent Agent
		want  bool
	}{
		"never":           {Agent{}, false},
		"WebSocket":       {Agent{Open: true, LastContact: now.Add(-time.Hour)}, true},
		"closed":          {Agent{LastContact: now}, false},
		"polled just now": {Agent{Polls: true, LastContact: now.Add(-time.Minute)}, true},
		"polled long ago": {Agent{Polls: true, LastContact: now.Add(-time.Hour)}, false},
	} {
		if got := tt.agent.Connected(now); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestWatch(t *testing.T) {
	s, _ := newStore(t, t.TempDir())
	changed := s.Watch()
	s.Update("a", func(a *Agent) { a.LastContact = time.Now() })
	select {
	case <-changed:
		t.Error("a contact alone is not a change")
	default:
	}
	s.Update("a", func(a *Agent) { a.SetVersion("2") })
	select {
	case <-changed:
	default:
		t.Error("no signal after a change")
	}
}

func TestLongHash(t *testing.T) {
	var a Agent
	a.SetReport(Report{Hash: make([]byte, 100000), Result: ResultApplied})
	if len(a.Reported) != 2*maxHash {
		t.Errorf("%d characters are kept", len(a.Reported))
	}
}

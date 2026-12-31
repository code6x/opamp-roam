package github

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/render"
)

const token = "github-token-SECRET-0123"

// fakeGitHub is the deployments API of one repo. It is a transport, so the clock of synctest works.
type fakeGitHub struct {
	mu       sync.Mutex
	fail     func(r *http.Request) *http.Response // nil: no fault
	bodies   []map[string]any                     // of the new deployments; the number is the index + 1
	statuses map[int][]newStatus
	writes   []string // "1 queued" for a status, "phone-a 1111" for a deployment
	at       []time.Time
	requests int
}

func answer(status int, body any, header ...string) *http.Response {
	data, _ := json.Marshal(body)
	h := http.Header{}
	for i := 0; i < len(header); i += 2 {
		h.Set(header[i], header[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewReader(data))}
}

func (g *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests++
	if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Host != "api.github.com" {
		return answer(401, map[string]string{"message": "Bad credentials"}), nil
	}
	if g.fail != nil {
		if response := g.fail(r); response != nil {
			return response, nil
		}
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/example/device-configs/deployments")
	if !ok {
		return answer(404, map[string]string{"message": "Not Found"}), nil
	}
	var id int
	fmt.Sscanf(path, "/%d/statuses", &id)
	switch {
	case r.Method == "GET" && path == "":
		return answer(200, g.list(r.URL.Query().Get("environment"))), nil
	case r.Method == "GET":
		list := slices.Clone(g.statuses[id])
		slices.Reverse(list)
		return answer(200, list), nil
	case path == "":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		g.bodies = append(g.bodies, body)
		g.wrote(fmt.Sprintf("%s %.4s", body["environment"], body["ref"]))
		return answer(201, map[string]any{"id": len(g.bodies)}), nil
	default:
		var body newStatus
		json.NewDecoder(r.Body).Decode(&body)
		g.statuses[id] = append(g.statuses[id], body)
		g.wrote(fmt.Sprintf("%d %s", id, body.State))
		return answer(201, map[string]any{"id": 1}), nil
	}
}

func (g *fakeGitHub) wrote(line string) {
	g.writes = append(g.writes, line)
	g.at = append(g.at, time.Now())
}

func (g *fakeGitHub) list(agent string) []map[string]any {
	list := []map[string]any{}
	for i, body := range slices.Backward(g.bodies) {
		if body["environment"] == agent {
			list = append(list, map[string]any{"id": i + 1, "ref": body["ref"], "payload": body["payload"]})
		}
	}
	return list[:min(len(list), 1)]
}

func (g *fakeGitHub) setFail(fail func(r *http.Request) *http.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = fail
}

func (g *fakeGitHub) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requests
}

type fixture struct {
	t      *testing.T
	github *fakeGitHub
	store  *agents.Store
	dir    string
	log    *bytes.Buffer
	stop   func()
}

func revision(c string) string { return strings.Repeat(c, 40) }

// inBubble runs a test with a clock of its own.
func inBubble(t *testing.T, test func(f *fixture)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{t: t, github: &fakeGitHub{statuses: map[int][]newStatus{}}, dir: t.TempDir(), log: &bytes.Buffer{}}
		if err := os.WriteFile(filepath.Join(f.dir, "token"), []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.store = agents.NewStore(f.dir, []string{"phone-a", "phone-b"}, slog.New(slog.DiscardHandler))
		f.start()
		test(f)
		f.stop()
		if strings.Contains(f.log.String(), "SECRET") {
			t.Errorf("the log has the token:\n%s", f.log)
		}
	})
}

func (f *fixture) start() {
	sink := New("example/device-configs", filepath.Join(f.dir, "token"), f.dir, f.store, slog.New(slog.NewTextHandler(f.log, nil)))
	sink.client.http.Transport = f.github
	ctx, cancel := context.WithCancel(f.t.Context())
	done := make(chan struct{})
	go func() { sink.Run(ctx); close(done) }()
	f.stop = func() { cancel(); <-done }
}

// publish gives phone-a a config. Its hash is the letter two times.
func (f *fixture) publish(c string) {
	config := &render.Config{}
	if c != "" {
		config = &render.Config{Hash: c + c, Files: []render.File{{}}}
	}
	f.store.Publish(revision(c), map[string]*render.Config{"phone-a": config, "phone-b": {}})
}

func (f *fixture) offered(c string) {
	f.store.Update("phone-a", func(a *agents.Agent) { a.Offered, a.Open = c+c, true })
}

func (f *fixture) report(c string, result agents.Result, reason string) {
	hash, _ := hex.DecodeString(c + c)
	f.store.Update("phone-a", func(a *agents.Agent) { a.SetReport(hash, result, reason) })
}

// wantWrites compares all writes until now.
func (f *fixture) wantWrites(want ...string) {
	f.t.Helper()
	time.Sleep(time.Minute)
	synctest.Wait()
	f.github.mu.Lock()
	defer f.github.mu.Unlock()
	if !slices.Equal(f.github.writes, want) {
		f.t.Errorf("writes %q\n  want %q\n%s", f.github.writes, want, f.log)
	}
}

func TestDeploymentGoesThroughItsStates(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.wantWrites()
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.offered("a")
		f.wantWrites("phone-a aaaa", "1 queued", "1 in_progress")
		f.report("a", agents.ResultApplied, "")
		no, yes := false, true
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&yes, "") })
		f.wantWrites("phone-a aaaa", "1 queued", "1 in_progress", "1 success")
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&no, "no network") })
		f.wantWrites("phone-a aaaa", "1 queued", "1 in_progress", "1 success", "1 in_progress")
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&yes, "") })
		f.wantWrites("phone-a aaaa", "1 queued", "1 in_progress", "1 success", "1 in_progress", "1 success")

		body := f.github.bodies[0]
		for key, want := range map[string]any{
			"ref": revision("a"), "auto_merge": false, "task": "opamp-roam", "environment": "phone-a",
			"transient_environment": false, "production_environment": false,
		} {
			if body[key] != want {
				t.Errorf("%s = %v, want %v", key, body[key], want)
			}
		}
		if contexts, ok := body["required_contexts"].([]any); !ok || len(contexts) != 0 {
			t.Errorf("required_contexts = %v, want an empty list", body["required_contexts"])
		}
		for i := 1; i < len(f.github.at); i++ {
			if f.github.at[i].Sub(f.github.at[i-1]) < time.Second {
				t.Error("two writes in one second")
			}
		}
	})
}

func TestReplacedDeployment(t *testing.T) {
	inBubble(t, func(f *fixture) {
		want := []string{"phone-a aaaa", "1 queued"}
		f.publish("a")
		f.wantWrites(want...)
		f.publish("b")
		want = append(want, "1 inactive", "phone-a bbbb", "2 queued")
		f.wantWrites(want...)
		f.report("b", agents.ResultApplied, "")
		want = append(want, "2 success")
		f.wantWrites(want...)
		f.publish("c") // GitHub ends the old success when the new one comes
		want = append(want, "phone-a cccc", "3 queued")
		f.wantWrites(want...)
		f.report("c", agents.ResultFailed, "bad")
		want = append(want, "3 failure")
		f.wantWrites(want...)
		f.publish("b") // back to an older config: a new deployment, and the failure stays
		want = append(want, "phone-a bbbb", "4 queued")
		f.wantWrites(want...)
	})
}

func TestNoConfigAnyMore(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.publish("")
		f.wantWrites("phone-a aaaa", "1 queued", "1 inactive")
	})
}

func TestReasonIsCleanAndShort(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.report("a", agents.ResultFailed, "bad\x1b[31m\nkey "+strings.Repeat("ю", 500))
		f.wantWrites("phone-a aaaa", "1 failure")
		about := f.github.statuses[1][0].Description
		if n := len([]rune(about)); n != 140 || !strings.HasPrefix(about, "refused: bad [31m key ю") {
			t.Errorf("%d characters: %s", n, about)
		}
	})
}

func TestRestartPostsNothingTwice(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.stop()
		f.start()
		f.wantWrites("phone-a aaaa", "1 queued")
		f.stop()
		if err := os.Remove(filepath.Join(f.dir, postedFile)); err != nil {
			t.Fatal(err)
		}
		f.start() // it finds its deployment on GitHub
		f.wantWrites("phone-a aaaa", "1 queued")
		f.offered("a")
		f.wantWrites("phone-a aaaa", "1 queued", "1 in_progress")
	})
}

func TestLostAnswerMakesNoSecondDeployment(t *testing.T) {
	inBubble(t, func(f *fixture) {
		lost := false
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.Method != "POST" || lost {
				return nil
			}
			lost = true // GitHub makes it, and then the connection breaks
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.github.bodies = append(f.github.bodies, body)
			return answer(502, "")
		})
		f.publish("a")
		f.wantWrites("1 queued")
	})
}

func TestGitHubIsDown(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.github.setFail(func(*http.Request) *http.Response { return answer(503, nil) })
		before := f.github.count()
		f.publish("b")
		f.publish("c")
		f.report("c", agents.ResultApplied, "")
		time.Sleep(5 * time.Hour)
		if n := f.github.count() - before; n > 40 {
			t.Errorf("%d requests in five hours", n)
		}
		f.github.setFail(nil)
		time.Sleep(maxPause)
		f.wantWrites("phone-a aaaa", "1 queued", "1 inactive", "phone-a cccc", "2 success")
		if log := f.log.String(); strings.Count(log, "level=ERROR") != 1 || !strings.Contains(log, "gets the state of the agents again") {
			t.Errorf("log:\n%s", log)
		}
	})
}

func TestLimitsOfGitHub(t *testing.T) {
	for name, tt := range map[string]struct {
		answer func() *http.Response
		quiet  time.Duration
	}{
		"429 with seconds": {func() *http.Response { return answer(429, nil, "Retry-After", "3600") }, time.Hour},
		"403 with seconds": {func() *http.Response { return answer(403, nil, "Retry-After", "1800") }, 30 * time.Minute},
		"403 with a reset": {func() *http.Response {
			reset := fmt.Sprint(time.Now().Add(45 * time.Minute).Unix())
			return answer(403, nil, "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", reset)
		}, 45 * time.Minute},
		"403 without a time": {func() *http.Response { return answer(403, nil) }, time.Minute},
		"429 with a date": {func() *http.Response {
			return answer(429, nil, "Retry-After", time.Now().Add(20*time.Minute).UTC().Format(http.TimeFormat))
		}, 19 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(f *fixture) {
				f.github.setFail(func(*http.Request) *http.Response { return tt.answer() })
				f.publish("a")
				synctest.Wait()
				before := f.github.count()
				f.publish("b") // a change must not break the quiet
				time.Sleep(tt.quiet - time.Second)
				synctest.Wait()
				if n := f.github.count(); before != 1 || n != 1 {
					t.Errorf("%d requests at first, %d before the time was over", before, n)
				}
				f.github.setFail(nil)
				time.Sleep(2 * time.Minute)
				f.wantWrites("phone-a bbbb", "1 queued")
			})
		})
	}
}

func TestFaultOfOneAgentStopsNoOther(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.Method != "POST" {
				return nil
			}
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if strings.Contains(string(body), `"phone-a"`) {
				return answer(422, map[string]string{"message": "No ref found for: x"})
			}
			return nil
		})
		config := &render.Config{Hash: "aa", Files: []render.File{{}}}
		f.store.Publish(revision("a"), map[string]*render.Config{"phone-a": config, "phone-b": config})
		f.wantWrites("phone-b aaaa", "1 queued")
		if !strings.Contains(f.log.String(), "agent=phone-a") {
			t.Errorf("log:\n%s", f.log)
		}
		f.github.setFail(nil)
		time.Sleep(agentPause)
		f.wantWrites("phone-b aaaa", "1 queued", "phone-a aaaa", "2 queued")
	})
}

func TestDeploymentThatWasDeleted(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.github.setFail(func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/1/") {
				return answer(404, nil)
			}
			return nil
		})
		f.github.mu.Lock()
		f.github.bodies[0]["environment"] = "deleted"
		f.github.mu.Unlock()
		f.offered("a")
		f.wantWrites("phone-a aaaa", "1 queued", "phone-a aaaa", "2 in_progress")
	})
}

func TestAgentThatPollsGoesAway(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.store.Update("phone-a", func(a *agents.Agent) { a.Offered, a.Polls, a.LastContact = "aa", true, time.Now() })
		f.wantWrites("phone-a aaaa", "1 in_progress")
		time.Sleep(10 * time.Minute)
		f.wantWrites("phone-a aaaa", "1 in_progress", "1 queued")
	})
}

func TestTokenFileProblem(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.stop()
		os.WriteFile(filepath.Join(f.dir, "token"), []byte("SECRET with spaces"), 0o600)
		f.start()
		f.publish("a")
		f.wantWrites()
		os.WriteFile(filepath.Join(f.dir, "token"), []byte(token), 0o600)
		f.wantWrites("phone-a aaaa", "1 queued") // a new token needs no restart
	})
}

func TestRedirectIsNotFollowed(t *testing.T) {
	c := newClient("example/device-configs", filepath.Join(t.TempDir(), "token"))
	os.WriteFile(c.tokenFile, []byte(token), 0o600)
	g := &fakeGitHub{fail: func(*http.Request) *http.Response {
		return answer(307, map[string]string{"message": "Moved"}, "Location", "https://example.com/")
	}}
	c.http.Transport = g
	err := c.post(t.Context(), 1, queued, "")
	var got *apiError
	if !errors.As(err, &got) || got.status != 307 || g.requests != 1 {
		t.Errorf("error %v after %d requests", err, g.requests)
	}
}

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
	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/render"
)

const token = "github-token-SECRET-0123"

// fakeGitHub is the deployments API of one repo. It is a transport, so the clock of synctest works.
type fakeGitHub struct {
	mu       sync.Mutex
	fail     func(r *http.Request) *http.Response // nil: no fault
	lose     bool                                 // do the next write, but give an error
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
	response := g.handle(r)
	if g.lose && r.Method == "POST" {
		g.lose = false
		return nil, errors.New("connection reset")
	}
	return response, nil
}

func (g *fakeGitHub) handle(r *http.Request) *http.Response {
	path, ok := strings.CutPrefix(r.URL.Path, "/repos/example/device-configs/deployments")
	if !ok {
		return answer(404, map[string]string{"message": "Not Found"})
	}
	var id int
	_, _ = fmt.Sscanf(path, "/%d/statuses", &id)
	switch {
	case r.Method == "GET" && path == "":
		return answer(200, g.list(r.URL.Query().Get("environment")))
	case r.Method == "GET":
		list := slices.Clone(g.statuses[id])
		slices.Reverse(list)
		return answer(200, list)
	case path == "":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.bodies = append(g.bodies, body)
		g.wrote(fmt.Sprintf("%s %.4s", body["environment"], body["ref"]))
		return answer(201, map[string]any{"id": len(g.bodies)})
	default:
		var body newStatus
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.statuses[id] = append(g.statuses[id], body)
		g.wrote(fmt.Sprintf("%d %s", id, body.State))
		return answer(201, map[string]any{"id": 1})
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
	sink   *Sink
	stop   func()
}

func revision(c string) string { return strings.Repeat(c, 40) }

// inBubble runs a test with a clock of its own.
func inBubble(t *testing.T, test func(f *fixture)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		f := &fixture{t: t, github: &fakeGitHub{statuses: map[int][]newStatus{}}, dir: t.TempDir(), log: &bytes.Buffer{}}
		f.write("token", token+"\n")
		f.store = agents.NewStore(f.dir, config.Origin{Folder: "/before"}, []string{"phone-a", "phone-b"}, slog.New(slog.DiscardHandler))
		f.start()
		test(f)
		f.stop()
		if strings.Contains(f.log.String(), "SECRET") {
			t.Errorf("the log has the token:\n%s", f.log)
		}
	})
}

func (f *fixture) write(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) start() {
	sink := New("example/device-configs", filepath.Join(f.dir, "token"), f.dir, f.store, slog.New(slog.NewTextHandler(f.log, nil)))
	sink.client.http.Transport = f.github
	f.sink = sink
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

func (f *fixture) offered() {
	f.store.Update("phone-a", func(a *agents.Agent) { a.Open = true; a.SetOffered(time.Now()) })
}

func (f *fixture) report(c string, result agents.Result, reason string) {
	hash, _ := hex.DecodeString(c + c)
	f.store.Update("phone-a", func(a *agents.Agent) { a.SetReport(agents.Report{Hash: hash, Result: result, Reason: reason}) })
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
		f.offered()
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

// What an agent writes about an error can hold something private.
func TestTextsOfAnAgentStayHere(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		no := false
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&no, "PRIVATE-1") })
		f.report("a", agents.ResultApplied, "PRIVATE-2")
		f.wantWrites("phone-a aaaa", "1 in_progress")
		f.report("a", agents.ResultFailed, "PRIVATE-3")
		f.wantWrites("phone-a aaaa", "1 in_progress", "1 failure")
		for _, status := range f.github.statuses[1] {
			if status.Description == "" || len(status.Description) > maxDescription {
				t.Errorf("text %q", status.Description)
			}
		}
		if all := fmt.Sprint(f.github.statuses, f.github.bodies); strings.Contains(all, "PRIVATE") {
			t.Errorf("GitHub got %s", all)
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
		f.offered()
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
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.github.bodies = append(f.github.bodies, body)
			return answer(502, "")
		})
		f.publish("a")
		f.wantWrites("1 queued")
	})
}

// loseAnswer lets GitHub take the next write, and then the connection breaks.
func (f *fixture) loseAnswer() {
	f.github.lose = true
}

func TestLostAnswerIsReadFromGitHub(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.loseAnswer()
		f.report("a", agents.ResultApplied, "")
		want := []string{"phone-a aaaa", "1 queued", "1 success"}
		f.wantWrites(want...) // not two times
		f.loseAnswer()
		f.publish("b")
		want = append(want, "phone-a bbbb", "2 queued")
		f.wantWrites(want...)

		// The config changes while it is not known what GitHub has.
		f.loseAnswer()
		f.report("b", agents.ResultApplied, "")
		time.Sleep(time.Second)
		f.publish("c")
		want = append(want, "2 success", "phone-a cccc", "3 queued") // the success of 2 stays
		f.wantWrites(want...)
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/deployments") {
				f.github.lose = true // made, but nobody knows
				f.github.fail = nil
			}
			return nil
		})
		f.publish("d")
		time.Sleep(3 * time.Second)
		f.publish("e")
		want = append(want, "3 inactive", "phone-a dddd", "4 inactive", "phone-a eeee", "5 queued")
		f.wantWrites(want...)
	})
}

// A refused question says nothing about the write before it.
func TestLostAnswerAndRefusedQuestion(t *testing.T) {
	for _, status := range []int{401, 403, 422, 429, 500} {
		inBubble(t, func(f *fixture) {
			f.publish("a")
			f.wantWrites("phone-a aaaa", "1 queued")
			f.loseAnswer()
			refused := 0
			f.github.setFail(func(r *http.Request) *http.Response {
				if r.Method == "GET" && refused < 2 {
					refused++
					return answer(status, nil)
				}
				return nil
			})
			f.report("a", agents.ResultApplied, "")
			time.Sleep(3 * agentPause)
			f.wantWrites("phone-a aaaa", "1 queued", "1 success")
			if refused != 2 {
				t.Errorf("status %d: %d questions were refused", status, refused)
			}
		})
	}
}

// An answer that never comes is about this agent only, and does not make many questions.
func TestQuestionThatIsAlwaysRefused(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		f.loseAnswer()
		questions := 0
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.Method == "GET" {
				questions++
				return answer(422, nil)
			}
			return nil
		})
		f.report("a", agents.ResultApplied, "")
		time.Sleep(agentPause)
		f.wantWrites("phone-a aaaa", "1 queued", "1 success")
		if questions == 0 || questions > 2 {
			t.Errorf("%d questions in an hour", questions)
		}
	})
}

// A program that is killed after a write does not know that it was done.
func TestKilledAfterAWrite(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.wantWrites("phone-a aaaa", "1 queued")
		var before []byte
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.Method == "POST" && before == nil {
				before, _ = os.ReadFile(filepath.Join(f.dir, postedFile))
			}
			return nil
		})
		f.report("a", agents.ResultApplied, "")
		f.wantWrites("phone-a aaaa", "1 queued", "1 success")
		f.stop()
		f.write(postedFile, string(before))
		f.start()
		f.wantWrites("phone-a aaaa", "1 queued", "1 success")
	})
}

func both(hash string) map[string]*render.Config {
	config := &render.Config{Hash: hash, Files: []render.File{{}}}
	return map[string]*render.Config{"phone-a": config, "phone-b": config}
}

func TestRestlessAgentStopsNoOther(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.store.Publish(revision("a"), both("aa"))
		f.report("a", agents.ResultApplied, "")
		ctx, cancel := context.WithCancel(f.t.Context())
		var group sync.WaitGroup
		group.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				healthy := i%2 == 1
				f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&healthy, "") })
				sleep(ctx, 700*time.Millisecond)
			}
		})
		time.Sleep(20 * time.Second)
		synctest.Wait()
		f.github.mu.Lock()
		if !slices.Contains(f.github.writes, "phone-b aaaa") || !slices.Contains(f.github.writes, "2 queued") {
			t.Errorf("writes %q", f.github.writes)
		}
		f.github.mu.Unlock()
		cancel()
		group.Wait()
	})
}

// GitHub can have a fault that comes only with one agent.
func TestErrorWithOneAgentStopsNoOther(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.github.setFail(func(r *http.Request) *http.Response {
			if r.URL.Query().Get("environment") == "phone-a" {
				return answer(500, nil)
			}
			return nil
		})
		f.store.Publish(revision("a"), both("aa"))
		f.wantWrites("phone-b aaaa", "1 queued")
	})
}

func TestReplacedDeploymentThatCannotBeEnded(t *testing.T) {
	for _, status := range []int{404, 409, 422} {
		inBubble(t, func(f *fixture) {
			f.publish("a")
			f.wantWrites("phone-a aaaa", "1 queued")
			f.github.setFail(func(r *http.Request) *http.Response {
				if r.Method == "POST" && strings.Contains(r.URL.Path, "/1/") {
					return answer(status, nil)
				}
				return nil
			})
			f.publish("b")
			f.wantWrites("phone-a aaaa", "1 queued", "phone-a bbbb", "2 queued")
		})
	}
}

func TestAgentThatIsTakenOut(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.store.Publish(revision("a"), both("aa"))
		f.report("a", agents.ResultApplied, "")
		want := []string{"phone-a aaaa", "phone-b aaaa", "1 success", "2 queued"}
		f.wantWrites(want...)
		f.stop()
		f.store = agents.NewStore(f.dir, config.Origin{Folder: "/before"}, []string{"phone-c"}, slog.New(slog.DiscardHandler))
		f.start()
		want = append(want, "1 inactive", "2 inactive")
		f.wantWrites(want...)
		f.stop()
		if data, _ := os.ReadFile(filepath.Join(f.dir, postedFile)); strings.Contains(string(data), "phone-a") {
			t.Errorf("not forgotten: %s", data)
		}
		f.start()
		f.wantWrites(want...)
	})
}

// Another source has the same files. The revision of before is not in its repo.
func TestAnotherSource(t *testing.T) {
	inBubble(t, func(f *fixture) {
		ctx, cancel := context.WithCancel(f.t.Context())
		cancel()
		f.publish("a")
		f.report("a", agents.ResultApplied, "")
		f.wantWrites("phone-a aaaa", "1 success")
		f.stop()
		f.store.Run(ctx) // saves the state
		f.store = agents.NewStore(f.dir, config.Origin{Folder: "/after"}, []string{"phone-a", "phone-b"}, slog.New(slog.DiscardHandler))
		f.start()
		f.wantWrites("phone-a aaaa", "1 success")
		f.store.Publish(revision("b"), map[string]*render.Config{"phone-a": {Hash: "aa"}, "phone-b": {}})
		f.wantWrites("phone-a aaaa", "1 success", "phone-a bbbb", "2 success")
	})
}

// The agent went away while the server did not know its health.
func TestHealthThatGetsOld(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.report("a", agents.ResultApplied, "")
		f.wantWrites("phone-a aaaa", "1 success")
		f.store.Update("phone-a", func(a *agents.Agent) { a.Missing = time.Now() })
		f.wantWrites("phone-a aaaa", "1 success", "1 in_progress")
	})
}

func TestRemovedAgentThatCannotBeEnded(t *testing.T) {
	for _, status := range []int{404, 409, 422} {
		inBubble(t, func(f *fixture) {
			f.publish("a")
			f.wantWrites("phone-a aaaa", "1 queued")
			f.stop()
			f.github.setFail(func(r *http.Request) *http.Response {
				if r.Method == "POST" {
					return answer(status, nil)
				}
				return nil
			})
			f.store = agents.NewStore(f.dir, config.Origin{Folder: "/before"}, []string{"phone-c"}, slog.New(slog.DiscardHandler))
			f.start()
			f.wantWrites("phone-a aaaa", "1 queued")
			f.stop()
			if data, _ := os.ReadFile(filepath.Join(f.dir, postedFile)); strings.Contains(string(data), "phone-a") {
				t.Errorf("status %d: not forgotten: %s", status, data)
			}
		})
	}
}

func TestOldErrorDoesNotStay(t *testing.T) {
	inBubble(t, func(f *fixture) {
		yes, no := true, false
		f.publish("a")
		f.report("a", agents.ResultApplied, "")
		f.wantWrites("phone-a aaaa", "1 success")
		f.github.setFail(func(*http.Request) *http.Response { return answer(502, nil) })
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&no, "") })
		f.wantWrites("phone-a aaaa", "1 success")
		if f.sink.Problem() == "" {
			t.Error("no error is shown")
		}
		f.store.Update("phone-a", func(a *agents.Agent) { a.SetHealth(&yes, "") })
		f.github.setFail(nil)
		time.Sleep(maxPause)
		f.wantWrites("phone-a aaaa", "1 success")
		if problem := f.sink.Problem(); problem != "" {
			t.Errorf("nothing is missing, and this is shown: %s", problem)
		}
	})
}

// The clock of this computer can be wrong, or jump.
func TestWaitHasALimit(t *testing.T) {
	now := time.Now()
	for name, header := range map[string][2]string{
		"clock is late": {"X-RateLimit-Reset", fmt.Sprint(now.Add(72 * time.Hour).Unix())},
		"seconds":       {"Retry-After", "99999999999999"},
		"date":          {"Retry-After", now.Add(72 * time.Hour).UTC().Format(http.TimeFormat)},
	} {
		h := http.Header{"X-Ratelimit-Remaining": {"0"}}
		h.Set(header[0], header[1])
		if wait := askedWait(h, now); wait != maxWait {
			t.Errorf("%s: %v", name, wait)
		}
	}
	for _, seconds := range []string{"-5", "0"} {
		if wait := askedWait(http.Header{"Retry-After": {seconds}}, now); wait != 0 {
			t.Errorf("%s seconds: %v", seconds, wait)
		}
	}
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
		f.offered()
		f.wantWrites("phone-a aaaa", "1 queued", "phone-a aaaa", "2 in_progress")
	})
}

func TestAgentThatPollsGoesAway(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.publish("a")
		f.store.Update("phone-a", func(a *agents.Agent) { a.Polls, a.LastContact = true, time.Now(); a.SetOffered(a.LastContact) })
		f.wantWrites("phone-a aaaa", "1 in_progress")
		time.Sleep(10 * time.Minute)
		f.wantWrites("phone-a aaaa", "1 in_progress", "1 queued")
	})
}

func TestTokenFileProblem(t *testing.T) {
	inBubble(t, func(f *fixture) {
		f.stop()
		f.write("token", "SECRET with spaces")
		f.start()
		f.publish("a")
		f.wantWrites()
		f.write("token", token)
		f.wantWrites("phone-a aaaa", "1 queued") // a new token needs no restart
	})
}

func TestRedirectIsNotFollowed(t *testing.T) {
	c := newClient("example/device-configs", filepath.Join(t.TempDir(), "token"))
	if err := os.WriteFile(c.tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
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

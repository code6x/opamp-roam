package opamp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/render"
)

const allCapabilities = uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig |
	protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig |
	protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth)

var (
	uid1 = bytes.Repeat([]byte{1}, uidSize)
	uid2 = bytes.Repeat([]byte{2}, uidSize)

	applied = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED
	failed  = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED

	applying = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLYING

	fullAsk = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
)

// fixture is a server with the agents a and b, a clock that the test moves, and a first config.
type fixture struct {
	*Server
	t   *testing.T
	log *syncBuffer

	clock sync.Mutex
	time  time.Time
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, log: &syncBuffer{}, time: time.Now()}
	log := slog.New(slog.NewTextHandler(f.log, nil))
	tokens, _, _ := testTokens(t)
	server, err := New("/v1/opamp", agents.NewStore(t.TempDir(), []string{"a", "b"}, log), tokens, log)
	if err != nil {
		t.Fatal(err)
	}
	server.now = func() time.Time { f.clock.Lock(); defer f.clock.Unlock(); return f.time }
	server.refuseAfter = 50 * time.Millisecond
	f.Server = server
	f.publish("01")
	return f
}

func (f *fixture) wait(d time.Duration) {
	f.clock.Lock()
	defer f.clock.Unlock()
	f.time = f.time.Add(d)
}

// publish gives the agent a a new config, and b none.
func (f *fixture) publish(hash string) {
	f.store.Publish("rev-"+hash, map[string]*render.Config{
		"a": {Hash: hash, Files: []render.File{{Type: "application/json", Body: []byte(`"` + hash + `"`)}}},
		"b": {},
	})
	f.Push()
}

func (f *fixture) agent() agents.Agent {
	a, _ := f.store.Get("a")
	return a
}

// message has the full state, unless a change takes parts away.
func message(sequence uint64, changes ...func(m *protobufs.AgentToServer)) *protobufs.AgentToServer {
	m := &protobufs.AgentToServer{InstanceUid: uid1, SequenceNum: sequence, Capabilities: allCapabilities,
		AgentDescription: &protobufs.AgentDescription{IdentifyingAttributes: []*protobufs.KeyValue{{Key: "service.version",
			Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: "1.2.3"}}}}}}
	for _, change := range changes {
		change(m)
	}
	return m
}

func short(m *protobufs.AgentToServer) { m.AgentDescription = nil }

func status(hash byte, s protobufs.RemoteConfigStatuses, reason string) func(m *protobufs.AgentToServer) {
	return func(m *protobufs.AgentToServer) {
		m.RemoteConfigStatus = &protobufs.RemoteConfigStatus{LastRemoteConfigHash: []byte{hash}, Status: s, ErrorMessage: reason}
	}
}

func health(ok bool, about string) func(m *protobufs.AgentToServer) {
	return func(m *protobufs.AgentToServer) { m.Health = &protobufs.ComponentHealth{Healthy: ok, LastError: about} }
}

// offered gives the hash of the offer in an answer, or -1.
func offered(m *protobufs.ServerToAgent) int {
	if m.GetRemoteConfig() == nil {
		return -1
	}
	return int(m.RemoteConfig.ConfigHash[0])
}

func (f *fixture) wantOffer(name string, answer *protobufs.ServerToAgent, want int) {
	f.t.Helper()
	if got := offered(answer); got != want {
		f.t.Errorf("%s: offer %d, want %d (-1: none)", name, got, want)
	}
}

// poll does what serve and the library do for an HTTP request.
func (f *fixture) poll(name string, m *protobufs.AgentToServer) *protobufs.ServerToAgent {
	place := f.enter(name)
	defer place.back()
	return f.Server.poll(place, m)
}

func TestPollingAgent(t *testing.T) {
	f := newFixture(t)
	answer := f.poll("a", message(1))
	f.wantOffer("first contact", answer, 1)
	file := answer.RemoteConfig.Config.ConfigMap[""]
	if string(file.Body) != `"01"` || file.ContentType != "application/json" || answer.Capabilities != capabilities || answer.Flags != 0 {
		t.Errorf("answer: %v", answer)
	}
	f.wantOffer("no answer to the offer yet", f.poll("a", message(2, short)), -1)
	f.wantOffer("applied", f.poll("a", message(3, short, status(1, applied, ""))), -1)
	if a := f.agent(); a.State != agents.Active || a.Version != "1.2.3" || a.Running.Revision != "rev-01" || !a.Connected(f.now()) {
		t.Errorf("agent: %+v", a)
	}
	f.publish("02")
	f.wantOffer("with the next poll", f.poll("a", message(4, short)), 2)
	f.wantOffer("an agent without a config", f.poll("b", message(1)), -1)
}

func TestOfferIsRepeated(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1))
	f.wantOffer("the same message again: our answer got lost", f.poll("a", message(2)), -1)
	f.wantOffer("the same message again: our answer got lost", f.poll("a", message(2)), 1)
	f.wantOffer("soon after", f.poll("a", message(3, short)), -1)
	f.wait(repeatAfter)
	f.wantOffer("much later", f.poll("a", message(4, short)), 1)
	f.wait(repeatAfter)
	f.wantOffer("the pause grows", f.poll("a", message(5, short)), -1)
	f.wait(repeatAfter)
	f.wantOffer("after the longer pause", f.poll("a", message(6, short)), 1)
	f.wantOffer("a restart of the agent", f.poll("a", message(0, func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 })), 1)
}

func TestAgentThatDoesNotReportItsConfig(t *testing.T) {
	f := newFixture(t)
	silent := func(m *protobufs.AgentToServer) {
		m.Capabilities = uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig)
	}
	f.wantOffer("first", f.poll("a", message(1, silent)), 1)
	f.wait(time.Hour)
	f.wantOffer("later", f.poll("a", message(2, silent, short)), -1)
	f.publish("02")
	f.wantOffer("new config", f.poll("a", message(3, silent, short)), 2)
}

// The first message has the sequence number 0, and comes again when the answer got lost.
func TestFirstAnswerIsLost(t *testing.T) {
	f := newFixture(t)
	silent := func(m *protobufs.AgentToServer) { m.Capabilities = acceptsConfig }
	for range 3 {
		f.wantOffer("the same request", f.poll("a", message(0, silent)), 1)
	}
	f.wantOffer("the next one", f.poll("a", message(1, silent, short)), -1)
	offers := 0
	for range 1000 { // this one does not count
		if offered(f.poll("a", message(0, silent, func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 }))) == 1 {
			offers++
		}
	}
	if offers > maxZeros+1 {
		t.Errorf("%d offers", offers)
	}
}

func TestAgentThatTakesNoConfig(t *testing.T) {
	f := newFixture(t)
	f.wantOffer("poll", f.poll("a", message(1, func(m *protobufs.AgentToServer) { m.Capabilities = 1 })), -1)
	if a := f.agent(); a.State != agents.Waiting || a.Offered.Hash != "" {
		t.Errorf("agent: %+v", a)
	}
}

func TestFailedConfigIsNotOfferedAgain(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1))
	f.wantOffer("failed", f.poll("a", message(2, short, status(1, failed, "bad\nkey"))), -1)
	f.wait(time.Hour)
	f.wantOffer("later", f.poll("a", message(3, short)), -1)
	f.wantOffer("after a restart", f.poll("a", message(0, status(1, failed, "bad key"), func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 })), -1)
	if a := f.agent(); a.State != agents.Refused || a.Reason != "bad key" {
		t.Errorf("agent: %+v", a)
	}
	f.publish("02")
	f.wantOffer("new config", f.poll("a", message(1, short, func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 })), 2)
}

func TestOlderHashIsAnOffer(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1, status(1, applied, "")))
	f.publish("02")
	f.wantOffer("runs the old one", f.poll("a", message(2, short, status(1, applied, ""))), 2)
	f.poll("a", message(3, short, status(2, applied, "")))
	f.wantOffer("went back to the old one", f.poll("a", message(4, short, status(1, applied, ""))), 2)
	f.poll("a", message(5, short, status(2, applied, "")))
	f.wantOffer("lost its config: the second time not at once", f.poll("a", message(6, short, noConfig)), -1)
	f.wait(time.Minute)
	f.wantOffer("a minute later", f.poll("a", message(7, short)), 2)
}

// noConfig is what an agent says that has no config of this server.
func noConfig(m *protobufs.AgentToServer) { m.RemoteConfigStatus = &protobufs.RemoteConfigStatus{} }

// An agent can apply a config, find out that it does not work, and go back.
func TestAgentThatNeverStaysWithAConfig(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1, status(1, applied, "")))
	f.publish("02")
	offers, sequence := 0, uint64(2)
	for range 24 * 60 {
		answer := f.poll("a", message(sequence, short, status(1, applied, "")))
		if offered(answer) == 2 {
			offers++
			f.poll("a", message(sequence+1, short, status(2, applied, "")))
			sequence++
		}
		sequence++
		f.wait(time.Minute)
	}
	if offers < 24 || offers > 40 {
		t.Errorf("%d offers in a day", offers)
	}
}

func TestLateReportIsNoNewOffer(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1))
	f.publish("02")
	f.wantOffer("new config", f.poll("a", message(2, short)), 2)
	f.wantOffer("report about the config before", f.poll("a", message(3, short, status(1, applied, ""))), -1)
	f.wantOffer("report about the new one", f.poll("a", message(4, short, status(2, applied, ""))), -1)
}

func TestHealthKeepsItsLastValue(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1, status(1, applied, ""), health(false, "no network")))
	f.poll("a", message(2, short))
	if a := f.agent(); a.State != agents.Applied || a.Health != "no network" {
		t.Errorf("a part that is left out did not change: %+v", a)
	}
	f.poll("a", message(3, short, health(true, "")))
	if a := f.agent(); a.State != agents.Active {
		t.Errorf("healthy again: %+v", a)
	}
	// A new instance that does not talk about health has none.
	f.poll("a", message(1, func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 }))
	if a := f.agent(); a.Healthy != nil || a.Reported != "" {
		t.Errorf("new instance: %+v", a)
	}
}

func TestFullStateIsAsked(t *testing.T) {
	f := newFixture(t)
	first := f.poll("a", message(7, short))
	if first.Flags != fullAsk {
		t.Error("an unknown instance must be asked")
	}
	f.wantOffer("before the full state", first, -1)
	if answer := f.poll("a", message(8, status(1, applied, ""))); answer.Flags != 0 || offered(answer) != -1 {
		t.Errorf("after the full state: %v", answer)
	}
	f.wait(askAgain)
	if answer := f.poll("a", message(9, short)); answer.Flags != 0 {
		t.Error("asked without a reason")
	}
	if answer := f.poll("a", message(12, short)); answer.Flags != fullAsk {
		t.Error("a gap must be asked for")
	}
	asked := 0
	for i := range uint64(24 * 60) { // an agent that does not listen
		f.wait(time.Minute)
		if f.poll("a", message(13+i, short, health(true, ""))).Flags == fullAsk {
			asked++
		}
	}
	if asked < 24 || asked > 32 {
		t.Errorf("asked %d times in a day", asked)
	}
	if a := f.agent(); a.Reported != "01" || a.State != agents.Applied {
		t.Errorf("the last value of a part must be kept, but is not sure: %+v", a)
	}
	f.poll("a", message(13+24*60, status(1, applied, ""), health(true, "")))
	if a := f.agent(); a.State != agents.Active {
		t.Errorf("after the full state: %+v", a)
	}
}

// The pause is long after many questions. A new instance does not wait for it.
func TestNewInstanceIsAskedSoon(t *testing.T) {
	f := newFixture(t)
	for i := range uint64(600) {
		f.poll("a", message(i+1, short))
		f.wait(time.Minute)
	}
	if f.poll("a", message(5, short, func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 })).Flags != fullAsk {
		t.Error("not asked")
	}
}

// The question can get lost with its connection.
func TestFullStateIsAskedAgainOnANewConnection(t *testing.T) {
	f := newFixture(t)
	for i := range uint64(3) {
		conn := newConn()
		c := f.connect("a", conn)
		f.say(c, conn, message(10*i, short))
		if conn.next().GetFlags() != fullAsk {
			t.Errorf("connection %d: not asked", i)
		}
		c.OnConnectionClose(conn)
	}
	if f.poll("a", message(50, short)).Flags != 0 || f.poll("a", message(50, short)).Flags != fullAsk {
		t.Error("the same request again means that the question got lost")
	}
}

// After a restart of the server a config comes, and the agent says nothing.
func TestOfferWaitsShortlyForTheFullState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		f.now = time.Now
		f.report("a", 1, agents.ResultApplied)
		conn := newConn()
		c := f.connect("a", conn)
		defer c.OnConnectionClose(conn)
		f.say(c, conn, message(57, short))
		if conn.next().GetFlags() != fullAsk {
			t.Error("not asked")
		}
		f.publish("02")
		if m := conn.next(); m != nil {
			t.Errorf("before the full state: %v", m)
		}
		time.Sleep(holdOffer - 500*time.Millisecond)
		f.wantOffer("soon", conn.next(), -1)
		time.Sleep(500 * time.Millisecond)
		f.wantOffer("after 10 seconds", conn.next(), 2)
	})
}

func (f *fixture) report(name string, hash byte, result agents.Result) {
	f.store.Update(name, func(a *agents.Agent) { a.SetReport(agents.Report{Hash: []byte{hash}, Result: result}) })
}

// The agent takes 02 and goes away before its report. Then 01 is wanted again.
func TestConfigThatWasSentLastCounts(t *testing.T) {
	for name, tt := range map[string]struct {
		later []func(*protobufs.AgentToServer) // the answer to the question
		want  agents.State
		offer int
	}{
		"it has 02":        {[]func(*protobufs.AgentToServer){status(2, applied, "")}, agents.Waiting, -1},
		"it never got 02":  {[]func(*protobufs.AgentToServer){status(1, applied, "")}, agents.Active, -1},
		"it says only 01":  {[]func(*protobufs.AgentToServer){short, status(1, applied, "")}, agents.Active, -1},
		"it says nothing":  {[]func(*protobufs.AgentToServer){short}, agents.Waiting, -1},
		"it has no config": {nil, agents.Waiting, 1},
	} {
		f := newFixture(t)
		f.poll("a", message(1, status(1, applied, "")))
		f.publish("02")
		f.wantOffer(name+", new config", f.poll("a", message(2, short)), 2)
		f.publish("01")
		if a := f.agent(); a.State != agents.Waiting {
			t.Errorf("%s: %s, but the last config that was sent is another one", name, a.State)
		}
		answer := f.poll("a", message(3, short))
		f.wantOffer(name+", back to the old one", answer, 1)
		if answer.Flags != fullAsk {
			t.Errorf("%s: not asked", name)
		}
		if a := f.agent(); a.State != agents.Waiting {
			t.Errorf("%s: %s, but the offer is not confirmed", name, a.State)
		}
		if name == "it has no config" {
			f.wait(repeatAfter)
		}
		f.wantOffer(name+", answer", f.poll("a", message(4, tt.later...)), tt.offer)
		if a := f.agent(); a.State != tt.want {
			t.Errorf("%s: %s, want %s", name, a.State, tt.want)
		}
	}
}

// The OpenTelemetry Supervisor reports FAILED for the new config, and then APPLIED for the older one.
func TestRefusedConfigStaysRefused(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	c := f.connect("a", conn)
	defer c.OnConnectionClose(conn)
	n := uint64(1)
	say := func(changes ...func(*protobufs.AgentToServer)) int {
		f.say(c, conn, message(n, changes...))
		n++
		return offered(conn.next())
	}
	say(status(1, applied, ""), health(true, ""))
	f.publish("02")
	f.wantOffer("new", conn.next(), 2)
	offers := 0
	for range 50 {
		for _, s := range []func(*protobufs.AgentToServer){status(2, applying, ""), status(2, failed, "crash"), status(1, applied, "")} {
			if say(short, s) != -1 {
				offers++
			}
		}
		f.wait(6 * time.Second)
	}
	if a := f.agent(); offers != 0 || a.State != agents.Refused || a.Reason != "crash" || a.Running.Hash != "01" {
		t.Errorf("%d offers of a config that the agent refused: %+v", offers, a)
	}
	f.wait(24 * time.Hour)
	if say(short) != -1 {
		t.Error("nobody asked for a new check")
	}
	f.publish("03")
	f.wantOffer("another config", conn.next(), 3)
	f.publish("02")
	f.wantOffer("back to the refused one", conn.next(), 2)
	if a := f.agent(); a.State != agents.Waiting || a.Reason != "" {
		t.Errorf("another config was wanted in between: %+v", a)
	}
}

// The agent wants a new check, but gets no answer, or does not say what came out.
func TestSecondOfferOfARefusedConfigIsLost(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1))
	f.poll("a", message(2, short, status(1, failed, "no")))
	f.wait(retryAfter)
	f.wantOffer("new check", f.poll("a", message(3, short, noConfig)), 1)
	f.wait(retryAfter - time.Second)
	f.wantOffer("in the first hour", f.poll("a", message(4, short)), -1)
	f.wait(time.Second)
	f.wantOffer("after it", f.poll("a", message(5, short)), 1)
	f.poll("a", message(6, short, status(1, failed, "no")))
	f.wait(24 * time.Hour)
	f.wantOffer("refused again", f.poll("a", message(7, short)), -1)
}

// An agent that changed may take a config that it refused before.
func TestRefusedConfigIsCheckedAgain(t *testing.T) {
	again := func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 }
	for name, tt := range map[string]struct {
		after  time.Duration
		change []func(*protobufs.AgentToServer)
		want   bool
	}{
		"goes back at once":             {time.Second, []func(*protobufs.AgentToServer){short, status(1, applied, "")}, false},
		"has no config now":             {time.Second, []func(*protobufs.AgentToServer){short, noConfig}, true},
		"another one some time later":   {10 * time.Minute, []func(*protobufs.AgentToServer){short, status(1, applied, "")}, true},
		"starts with the old one":       {time.Second, []func(*protobufs.AgentToServer){again, status(1, applied, "")}, true},
		"starts and refuses":            {time.Second, []func(*protobufs.AgentToServer){again, status(2, failed, "no")}, false},
		"only its health":               {10 * time.Minute, []func(*protobufs.AgentToServer){short, health(true, "")}, false},
		"tries again without an offer":  {10 * time.Minute, []func(*protobufs.AgentToServer){short, status(2, applying, "")}, false},
		"starts two hours later":        {2 * time.Hour, []func(*protobufs.AgentToServer){again, status(1, applied, "")}, true},
		"has no config two hours later": {2 * time.Hour, []func(*protobufs.AgentToServer){short, noConfig}, true},
	} {
		f := newFixture(t)
		f.poll("a", message(1, status(1, applied, "")))
		f.publish("02")
		f.poll("a", message(2, short))
		f.poll("a", message(3, short, status(2, failed, "no")))
		f.wait(tt.after)
		tt.change = append(tt.change, func(m *protobufs.AgentToServer) { m.SequenceNum = 4 })
		now := offered(f.poll("a", message(4, tt.change...)))
		uid := func(m *protobufs.AgentToServer) {
			*m = *message(m.SequenceNum, append(tt.change, short, func(n *protobufs.AgentToServer) { n.SequenceNum, n.RemoteConfigStatus = m.SequenceNum, nil })...)
		}
		if want := tt.want && tt.after >= retryAfter; (now == 2) != want {
			t.Errorf("%s: offered %v, want %v", name, now, want)
		}
		if now == 2 {
			f.poll("a", message(5, uid))
			f.poll("a", message(6, uid, status(2, failed, "still no")))
			f.poll("a", message(7, uid, noConfig))
		} else {
			f.wait(retryAfter - tt.after - time.Second)
			f.wantOffer(name+", in the first hour", f.poll("a", message(5, uid)), -1)
			f.wait(time.Second)
			if later := offered(f.poll("a", message(6, uid))); (later == 2) != tt.want {
				t.Errorf("%s: offered %v after an hour, want %v", name, later, tt.want)
			}
			f.poll("a", message(7, uid))
		}
		if f.agent().State != agents.Refused {
			t.Errorf("%s: %+v", name, f.agent())
		}
		f.wait(retryAfter - time.Second)
		f.wantOffer(name+", at most once an hour", f.poll("a", message(8, uid)), -1)
	}
}

func TestAgentThatCountsWrong(t *testing.T) {
	f := newFixture(t)
	asked := 0
	for i := range uint64(100) {
		f.wait(time.Second)
		if f.poll("a", message(i*10)).Flags != 0 {
			asked++
		}
	}
	if asked != 0 {
		t.Errorf("each message is full, but it was asked %d times", asked)
	}
	for i := range uint64(120) {
		f.wait(time.Second)
		if f.poll("a", message(i*10, short)).Flags != 0 {
			asked++
		}
	}
	if asked > 3 {
		t.Errorf("asked %d times in two minutes", asked)
	}
	for range 100 {
		f.wait(time.Minute)
		if f.poll("b", message(0, status(1, applied, ""))).Flags != 0 {
			t.Fatal("an agent that never counts must not be asked")
		}
	}
}

func TestInstanceUID(t *testing.T) {
	f := newFixture(t)
	for _, uid := range [][]byte{nil, {1, 2, 3}, bytes.Repeat([]byte("x"), 26)} {
		answer := f.poll("a", message(1, func(m *protobufs.AgentToServer) { m.InstanceUid = uid }))
		if answer.GetErrorResponse().GetType() != protobufs.ServerErrorResponseType_ServerErrorResponseType_BadRequest ||
			answer.RemoteConfig != nil || answer.Capabilities != 0 {
			t.Errorf("%d bytes: %v", len(uid), answer)
		}
	}
	if !f.agent().LastContact.IsZero() {
		t.Error("a message with a wrong UID must not count")
	}
	answer := f.poll("a", message(1, func(m *protobufs.AgentToServer) {
		m.Flags = uint64(protobufs.AgentToServerFlags_AgentToServerFlags_RequestInstanceUid)
	}))
	next := answer.GetAgentIdentification().GetNewInstanceUid()
	if len(next) != uidSize || next[6]>>4 != 7 || next[8]>>6 != 2 || !bytes.Equal(answer.InstanceUid, uid1) {
		t.Fatalf("answer: %v", answer)
	}
	if answer := f.poll("a", message(2, short, func(m *protobufs.AgentToServer) { m.InstanceUid = next })); answer.Flags != 0 {
		t.Error("the new UID is known")
	}
}

func TestGoodbyeOverHTTP(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1))
	answer := f.poll("a", message(2, short, func(m *protobufs.AgentToServer) { m.AgentDisconnect = &protobufs.AgentDisconnect{} }))
	if a := f.agent(); answer != nil || a.Connected(f.now()) {
		t.Errorf("answer %v, agent %+v", answer, a)
	}
}

// fakeConn is a WebSocket for tests.
type fakeConn struct {
	sent   chan *protobufs.ServerToAgent
	closed chan struct{}
	once   sync.Once
	block  chan struct{} // when set, Send waits for it or for the end

	mu      sync.Mutex
	sending bool
	overlap bool
}

func newConn() *fakeConn {
	return &fakeConn{sent: make(chan *protobufs.ServerToAgent, 100), closed: make(chan struct{})}
}

func (c *fakeConn) Connection() net.Conn { return nil }

func (c *fakeConn) Disconnect() error { c.once.Do(func() { close(c.closed) }); return nil }

func (c *fakeConn) busy(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.overlap = c.overlap || on && c.sending
	c.sending = on
}

func (c *fakeConn) Send(_ context.Context, m *protobufs.ServerToAgent) error {
	c.busy(true)
	defer c.busy(false)
	if c.block != nil {
		select {
		case <-c.block:
		case <-c.closed:
		}
	}
	select {
	case <-c.closed:
		return errors.New("closed")
	default:
		c.sent <- m
		return nil
	}
}

func (c *fakeConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	case <-time.After(20 * time.Millisecond):
		return false
	}
}

// next gives the next message for the agent, or nil when none comes.
func (c *fakeConn) next() *protobufs.ServerToAgent {
	select {
	case m := <-c.sent:
		return m
	case <-time.After(100 * time.Millisecond):
		return nil
	}
}

// connect does what the library does for a WebSocket. The callbacks are for one goroutine.
func (f *fixture) connect(name string, conn *fakeConn) types.ConnectionCallbacks {
	callbacks := f.upgrade(name)
	callbacks.OnConnected(f.t.Context(), conn)
	return callbacks
}

// upgrade is the part before the WebSocket is there. In the server the end of the connection gives the
// place back.
func (f *fixture) upgrade(name string) types.ConnectionCallbacks {
	place := f.enter(name)
	r, _ := http.NewRequestWithContext(context.WithValue(f.t.Context(), placeKey{}, place), "GET", "/", nil)
	callbacks := f.connecting(r).ConnectionCallbacks
	end := callbacks.OnConnectionClose
	callbacks.OnConnectionClose = func(conn types.Connection) { place.back(); end(conn) }
	return callbacks
}

func (f *fixture) say(c types.ConnectionCallbacks, conn *fakeConn, m *protobufs.AgentToServer) {
	f.t.Helper()
	if answer := c.OnMessage(f.t.Context(), conn, m); answer != nil {
		f.t.Error("the library must not send: only the writer of the session does")
	}
}

func TestWebSocketAgent(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	c := f.connect("a", conn)
	f.publish("02")
	if m := conn.next(); m != nil {
		t.Errorf("nothing may go out before the first message: %v", m)
	}
	f.say(c, conn, message(1))
	f.wantOffer("first contact", conn.next(), 2)
	f.say(c, conn, message(2, short, status(2, applied, "")))
	f.wantOffer("applied", conn.next(), -1)
	f.publish("03")
	pushed := conn.next()
	f.wantOffer("pushed", pushed, 3)
	if !bytes.Equal(pushed.GetInstanceUid(), uid1) || pushed.GetCapabilities() != capabilities {
		t.Errorf("pushed: %v", pushed)
	}
	f.publish("03")
	if m := conn.next(); m != nil {
		t.Errorf("the same config again: %v", m)
	}
	c.OnConnectionClose(conn)
	if a := f.agent(); a.Open || a.Connected(f.now()) {
		t.Errorf("after the end: %+v", a)
	}
}

func TestNewConnectionClosesTheOldOne(t *testing.T) {
	f := newFixture(t)
	first, second := newConn(), newConn()
	one := f.connect("a", first)
	f.say(one, first, message(1))
	f.wantOffer("first connection", first.next(), 1)

	two := f.connect("a", second)
	if !first.isClosed() {
		t.Error("the old connection must be closed")
	}
	f.Push()
	if m := second.next(); m != nil {
		t.Errorf("nothing may go out before the first message: %v", m)
	}
	f.say(one, first, message(2, short, status(1, failed, "late")))
	one.OnConnectionClose(first)
	if a := f.agent(); !a.Open || a.State != agents.Waiting {
		t.Errorf("the end of the old connection is not the end of the agent: %+v", a)
	}
	f.say(two, second, message(3))
	f.wantOffer("the first offer may be lost", second.next(), 1)
	two.OnConnectionClose(second)
	if f.agent().Open {
		t.Error("now it is away")
	}
	if p := f.peers["a"]; p.places != 0 || p.current != nil {
		t.Errorf("peer: %+v", p)
	}
}

func TestHTTPAfterWebSocket(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	c := f.connect("a", conn)
	f.wantOffer("poll", f.poll("a", message(1)), 1)
	if !conn.isClosed() {
		t.Error("the WebSocket must be closed")
	}
	c.OnConnectionClose(conn)
	if a := f.agent(); a.Open || !a.Connected(f.now()) {
		t.Errorf("agent: %+v", a)
	}
}

// Requests can wait on their way, and are heard in another order than they were let in.
func TestOnlyTheNewestConnectionCounts(t *testing.T) {
	f := newFixture(t)
	goodbye := func(m *protobufs.AgentToServer) { m.AgentDisconnect = &protobufs.AgentDisconnect{} }
	late := f.enter("a")
	defer late.back()
	lateSocket := f.upgrade("a")
	conn, lateConn := newConn(), newConn()
	c := f.connect("a", conn)
	f.say(c, conn, message(5, status(1, applied, "")))
	conn.next()

	answer := f.Server.poll(late, message(2, status(1, failed, "old")))
	if answer == nil || answer.Flags != 0 || offered(answer) != -1 {
		t.Errorf("answer to a late request: %v", answer)
	}
	f.poll("a", message(3, short, goodbye)) // of the old client, let in last
	lateSocket.OnConnected(t.Context(), lateConn)
	f.say(lateSocket, lateConn, message(4, status(1, failed, "old")))
	if !lateConn.isClosed() || conn.isClosed() {
		t.Errorf("late one closed: %v, newest one closed: %v", lateConn.isClosed(), conn.isClosed())
	}
	lateSocket.OnConnectionClose(lateConn)
	if a := f.agent(); a.State != agents.Active || !a.Open {
		t.Errorf("agent: %+v", a)
	}
	f.say(c, conn, message(6, short))
	if answer := conn.next(); answer == nil || answer.Flags != 0 {
		t.Errorf("the old client changed the count of the messages: %v", answer)
	}

	// The agent is over HTTP now, and a WebSocket of before is ready only now.
	lateSocket, lateConn = f.upgrade("a"), newConn()
	f.poll("a", message(7, short))
	lateSocket.OnConnected(t.Context(), lateConn)
	if !conn.isClosed() || !lateConn.isClosed() || f.agent().Open {
		t.Errorf("after a newer request: %+v", f.agent())
	}
	lateSocket.OnConnectionClose(lateConn)
	c.OnConnectionClose(conn)
}

func TestSlowAgentStopsNobody(t *testing.T) {
	f := newFixture(t)
	slow := newConn()
	slow.block = make(chan struct{})
	c := f.connect("a", slow)
	f.say(c, slow, message(1))
	done := make(chan struct{})
	go func() {
		for i := range 20 {
			f.publish(fmt.Sprintf("%02x", i+2))
		}
		f.poll("b", message(1))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a write that hangs stops the server")
	}
	close(slow.block)
	last := -1
	for m := slow.next(); m != nil; m = slow.next() {
		if got := offered(m); got <= last {
			t.Errorf("offer %d after %d", got, last)
		} else {
			last = got
		}
	}
	if last != 21 {
		t.Errorf("the last offer is %d, want the newest config", last)
	}
	c.OnConnectionClose(slow)
}

func TestManyMessagesAndPushes(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	conn.sent = make(chan *protobufs.ServerToAgent, 10000)
	c := f.connect("a", conn)
	var group sync.WaitGroup
	group.Go(func() {
		for i := range uint64(500) {
			f.say(c, conn, message(i+1, short, status(byte(i), applied, "")))
		}
	})
	group.Go(func() {
		for i := range 200 {
			f.publish(fmt.Sprintf("%02x", i))
		}
	})
	group.Wait()
	for conn.next() != nil {
	}
	c.OnConnectionClose(conn)
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.overlap {
		t.Error("two sends at the same time")
	}
}

func TestSendFails(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	c := f.connect("a", conn)
	_ = conn.Disconnect()
	for i := range uint64(3) { // must not hang when the writer is gone
		f.say(c, conn, message(i+1))
	}
	c.OnConnectionClose(conn)
}

func TestWriteThatHangsIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newConn()
		conn.block = make(chan struct{})
		ss := newSession(&place{name: "a"}, conn)
		go ss.write(func(*protobufs.ServerToAgent) time.Duration { return 0 })
		ss.reply(&protobufs.ServerToAgent{})
		time.Sleep(sendTimeout - time.Second)
		synctest.Wait()
		select {
		case <-conn.closed:
			t.Error("closed too early")
		default:
		}
		time.Sleep(2 * time.Second)
		<-conn.closed
		<-ss.stopped
	})
}

func TestDropAfterANewToken(t *testing.T) {
	f := newFixture(t)
	conn := newConn()
	c := f.connect("a", conn)
	f.Drop([]string{"a", "b"})
	if !conn.isClosed() {
		t.Error("the connection with the old token must be closed")
	}
	c.OnConnectionClose(conn)
}

// listen starts the server on a real port.
func (f *fixture) listen() string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.Serve(listener, nil) }()
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := errors.Join(f.Stop(ctx), <-done); err != nil {
			f.t.Errorf("stop: %v", err)
		}
	})
	return "http://" + listener.Addr().String() + "/v1/opamp"
}

func post(t *testing.T, url, authorization string, body io.Reader) (status int, header http.Header) {
	t.Helper()
	r, _ := http.NewRequestWithContext(t.Context(), "POST", url, body)
	r.Header.Set("Content-Type", "application/x-protobuf")
	r.Header.Set("Authorization", authorization)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode, response.Header
}

func TestWrongLoginStopsNobody(t *testing.T) {
	f := newFixture(t)
	f.refuseAfter = time.Second
	url := f.listen()
	start := time.Now()
	var group sync.WaitGroup
	for _, header := range []string{basic("a", "SECRET-wrong-0123456789"), "Bearer SECRET", basic("SECRET-as-a-name", "x"), ""} {
		group.Go(func() {
			status, header := post(t, url, header, nil)
			if status != http.StatusUnauthorized || header.Get("WWW-Authenticate") == "" {
				t.Errorf("status %d", status)
			}
			if time.Since(start) < time.Second {
				t.Error("a wrong login must be answered late")
			}
		})
	}
	for f.WrongLogins.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	if status, _ := post(t, url, basic("a", tokenA), nil); status != http.StatusOK || time.Since(start) > 900*time.Millisecond {
		t.Errorf("a good login: status %d after %v", status, time.Since(start))
	}
	group.Wait()
	if log := f.log.String(); strings.Contains(log, "SECRET") || strings.Count(log, "wrong login") != 1 {
		t.Errorf("log:\n%s", log)
	}
}

func TestShortestPath(t *testing.T) {
	f := newFixture(t)
	if _, err := New("/", f.store, f.tokens, f.Server.log); err != nil {
		t.Error(err)
	}
}

func TestWrongLoginDoesNotHoldItsConnection(t *testing.T) {
	f := newFixture(t)
	address := strings.TrimSuffix(strings.TrimPrefix(f.listen(), "http://"), "/v1/opamp")
	for _, request := range []string{
		"POST /v1/opamp HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\n", // and nothing more
		"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\n",
		"GET /v1/opamp HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
	} {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		fmt.Fprint(conn, request)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		answer, err := io.ReadAll(conn)
		if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 40") || !strings.Contains(string(answer), "Connection: close") {
			t.Errorf("%q: answer %q, error %v", request, answer, err)
		}
	}
}

func TestLimitOfAllConnections(t *testing.T) {
	f := newFixture(t)
	if f.maxOpen < 2*maxConnections+50 {
		t.Errorf("%d connections are too few for 2 agents and some more", f.maxOpen)
	}
	f.maxOpen = 3
	address := strings.TrimSuffix(strings.TrimPrefix(f.listen(), "http://"), "/v1/opamp")
	var conns []net.Conn
	for range 4 {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		conns = append(conns, conn)
	}
	fmt.Fprint(conns[3], "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	_ = conns[3].SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, err := conns[3].Read(make([]byte, 10)); err == nil {
		t.Errorf("%d bytes on a connection that is one too many", n)
	}
	_ = conns[0].Close()
	_ = conns[3].SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := conns[3].Read(make([]byte, 10)); err != nil {
		t.Errorf("after another one ended: %v", err)
	}
}

const upgradeRequest = "GET /v1/opamp HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
	"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n"

// A WebSocket keeps the place that its request took, also in the moment when the request ended and the
// library did not start with it yet.
func TestPlacesOfWebSockets(t *testing.T) {
	f := newFixture(t)
	url := f.listen()
	address := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/v1/opamp")
	places := func(want int) {
		t.Helper()
		count := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.peer("a").places }
		for start := time.Now(); count() != want; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("%d places, want %d", count(), want)
			}
		}
	}
	send := func(request string) net.Conn {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(conn, request)
		return conn
	}
	login := "Authorization: " + basic("a", tokenA) + "\r\n"
	answered := func(conn net.Conn) string {
		answer := make([]byte, 12)
		_, _ = io.ReadFull(conn, answer)
		return string(answer)
	}

	for range 10 { // the client does not wait for the answer, so the upgrade fails after it was taken over
		conn := send(upgradeRequest + login + "\r\ntoo early")
		_, _ = io.ReadAll(conn)
		_ = conn.Close()
	}
	places(0)
	for range 10 { // not a WebSocket at all
		conn := send("GET /v1/opamp HTTP/1.1\r\nHost: x\r\nConnection: close\r\n" + login + "\r\n")
		if got := answered(conn); got != "HTTP/1.1 400" {
			t.Errorf("answer %q", got)
		}
		_ = conn.Close()
	}
	places(0)

	first := send(upgradeRequest + login + "\r\n")
	if got := answered(first); got != "HTTP/1.1 101" {
		t.Fatalf("answer %q", got)
	}
	places(1)
	second := send(upgradeRequest + login + "\r\n")
	if got := answered(second); got != "HTTP/1.1 101" {
		t.Fatalf("answer %q", got)
	}
	places(1) // the first one is closed
	_ = second.Close()
	_ = first.Close()
	places(0)
}

// An upgraded request counts until its connection is closed, not until its handler ends.
func TestPlaceIsGivenBackOnce(t *testing.T) {
	f := newFixture(t)
	var conns []net.Conn
	f.handler = func(w http.ResponseWriter, _ *http.Request) { // as the library, but it does not go on
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
		}
		conns = append(conns, conn)
	}
	request := func() int {
		r, _ := http.NewRequestWithContext(t.Context(), "GET", "/", nil)
		r.Header.Set("Authorization", basic("a", tokenA))
		w := &hijackable{ResponseRecorder: httptest.NewRecorder()}
		conn, end := net.Pipe()
		w.conn = conn
		t.Cleanup(func() { _ = end.Close() })
		f.serve(w, r)
		return w.Code
	}
	for range 2 {
		for i := range maxConnections {
			if status := request(); status != http.StatusOK {
				t.Errorf("connection %d: status %d", i+1, status)
			}
		}
		if status := request(); status != http.StatusServiceUnavailable {
			t.Errorf("one connection too many: status %d", status)
		}
		for _, conn := range conns {
			_ = conn.Close()
			_ = conn.Close() // the library and the server both do it
		}
		conns = nil
	}
}

type hijackable struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackable) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

func TestLimits(t *testing.T) {
	f := newFixture(t)
	url := f.listen()
	if status, _ := post(t, url, basic("a", tokenA), bytes.NewReader(make([]byte, render.MaxMessage+1))); status != http.StatusRequestEntityTooLarge {
		t.Errorf("a big message: status %d", status)
	}
	if status, _ := post(t, url, basic("a", tokenA), strings.NewReader("\xff\xff")); status != http.StatusBadRequest {
		t.Errorf("not a message: status %d", status)
	}
	var writers []*io.PipeWriter
	var group sync.WaitGroup
	for range maxConnections {
		body, writer := io.Pipe()
		writers = append(writers, writer)
		group.Go(func() { post(t, url, basic("a", tokenA), body) })
	}
	busy := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.peer("a").places }
	for busy() < maxConnections {
		time.Sleep(time.Millisecond)
	}
	status, header := post(t, url, basic("a", tokenA), nil)
	if status != http.StatusServiceUnavailable || header.Get("Retry-After") == "" {
		t.Errorf("one connection too many: status %d", status)
	}
	if status, _ := post(t, url, basic("b", tokenB), nil); status != http.StatusOK {
		t.Errorf("another agent: status %d", status)
	}
	for _, writer := range writers {
		_ = writer.Close()
	}
	group.Wait()
	for busy() > 0 {
		time.Sleep(time.Millisecond)
	}
	if status, _ := post(t, strings.TrimSuffix(url, "/opamp"), "", nil); status != http.StatusNotFound {
		t.Errorf("another path: status %d", status)
	}
}

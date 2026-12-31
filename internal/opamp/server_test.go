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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/config"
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
	t    *testing.T
	log  *syncBuffer
	link link // the connection of all requests that do not need a real one

	start time.Time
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
	f := &fixture{t: t, log: &syncBuffer{}, start: time.Now()}
	f.time = f.start
	log := slog.New(slog.NewTextHandler(f.log, nil))
	tokens, _, _ := testTokens(t)
	store := agents.NewStore(t.TempDir(), config.Origin{}, []string{"a", "b"}, log)
	store.Now = func() time.Time { f.clock.Lock(); defer f.clock.Unlock(); return f.time }
	server, err := New("/v1/opamp", store, tokens, log)
	if err != nil {
		t.Fatal(err)
	}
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

func (f *fixture) agent() agents.Agent { return *f.store.Get("a") }

// message has the full state of a healthy agent without a config, unless a change takes parts away.
func message(sequence uint64, changes ...func(m *protobufs.AgentToServer)) *protobufs.AgentToServer {
	m := &protobufs.AgentToServer{InstanceUid: uid1, SequenceNum: sequence, Capabilities: allCapabilities,
		RemoteConfigStatus: &protobufs.RemoteConfigStatus{}, Health: &protobufs.ComponentHealth{Healthy: true},
		AgentDescription: &protobufs.AgentDescription{IdentifyingAttributes: []*protobufs.KeyValue{{Key: "service.version",
			Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: "1.2.3"}}}}}}
	for _, change := range changes {
		change(m)
	}
	return m
}

// short takes all parts away. It is the first change.
func short(m *protobufs.AgentToServer) {
	m.AgentDescription, m.RemoteConfigStatus, m.Health = nil, nil, nil
}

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
	return f.Server.poll(f.enter(name, &f.link), m)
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
	if a := f.agent(); a.State != agents.Active || a.Version != "1.2.3" || a.Running.Revision != "rev-01" || !a.Connected(f.store.Now()) {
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

// A new revision can come while an offer is made. The agent gets one of the two, and that one is kept.
func TestOfferIsWhatWasSent(t *testing.T) {
	f := newFixture(t)
	var end atomic.Bool
	var git sync.WaitGroup
	git.Go(func() {
		for i := 0; !end.Load(); i++ {
			hash := fmt.Sprintf("%02x", 1+i%2)
			f.store.Publish("rev-"+hash, map[string]*render.Config{"a": {Hash: hash}, "b": {}})
		}
	})
	for i := range 2000 {
		started := func(m *protobufs.AgentToServer) { m.InstanceUid = [][]byte{uid1, uid2}[i%2] }
		sent := offered(f.poll("a", message(1, started)))
		if kept := f.agent().Offered.Hash; kept != fmt.Sprintf("%02x", sent) {
			t.Errorf("start %d: sent %d, kept %s", i, sent, kept)
			break
		}
	}
	end.Store(true)
	git.Wait()
}

func TestLogHasNoTextOfAnAgent(t *testing.T) {
	f := newFixture(t)
	secret := func(m *protobufs.AgentToServer) { m.Health.Status = "PRIVATE-status" }
	f.poll("a", message(1, status(1, applied, "PRIVATE-reason"), health(false, "PRIVATE-error"), secret))
	f.publish("02")
	f.poll("a", message(2, short, status(2, failed, "PRIVATE-reason")))
	f.poll("a", message(3, short, status(2, applied, ""), health(false, ""), secret))
	if log := f.log.String(); strings.Contains(log, "PRIVATE") || strings.Count(log, "state=applied") != 2 || strings.Count(log, "state=refused") != 1 {
		t.Errorf("log:\n%s", log)
	}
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
	f.poll("a", message(1, func(m *protobufs.AgentToServer) {
		m.InstanceUid, m.Health, m.Capabilities = uid2, nil, allCapabilities&^reportsHealth
	}))
	if a := f.agent(); a.Healthy != nil || a.Reported != "" {
		t.Errorf("new instance: %+v", a)
	}
}

// The Go client sends its description and its config status first on each new connection, but not its health.
func TestStateIsFullWithAllItsPartsOnly(t *testing.T) {
	bad := []func(*protobufs.AgentToServer){status(1, applied, ""), health(false, "no network")}
	for name, tt := range map[string]struct {
		takeAway     func(m *protobufs.AgentToServer)
		capabilities uint64
		full         bool
	}{
		"no health":                    {func(m *protobufs.AgentToServer) { m.Health = nil }, allCapabilities, false},
		"no health, and none promised": {func(m *protobufs.AgentToServer) { m.Health = nil }, allCapabilities &^ reportsHealth, true},
		"no config status":             {func(m *protobufs.AgentToServer) { m.RemoteConfigStatus = nil }, allCapabilities, false},
		"no config status, and none promised": {func(m *protobufs.AgentToServer) { m.RemoteConfigStatus = nil },
			allCapabilities &^ reportsConfig, true},
		"no description": {func(m *protobufs.AgentToServer) { m.AgentDescription = nil }, allCapabilities, false},
		"all parts":      {func(*protobufs.AgentToServer) {}, allCapabilities, true},
	} {
		f := newFixture(t)
		f.poll("a", message(1, bad...))
		f.wait(time.Minute)
		answer := f.poll("a", message(5, append(bad, tt.takeAway, func(m *protobufs.AgentToServer) { m.Capabilities = tt.capabilities })...))
		a := f.agent()
		if (answer.Flags == 0) != tt.full || a.Missing.IsZero() != tt.full {
			t.Errorf("%s: answer %v, agent %+v", name, answer, a)
		}
		if !tt.full && (a.State != agents.Applied || a.Healthy == nil || a.Reported != "01") {
			t.Errorf("%s: the parts of before are lost: %+v", name, a)
		}
		f.wait(2 * askAgain)
		if again := f.poll("a", message(6, short)); (again.Flags == 0) != tt.full {
			t.Errorf("%s: the question again: %v", name, again)
		}
	}
}

// The Python client promises to report its config, but sends no status while it has none. So after its restart the
// old report must not stay.
func TestAgentThatHasLessThanItPromises(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(5, status(1, applied, "")))
	if a := f.agent(); a.State != agents.Active {
		t.Fatalf("state %s", a.State)
	}

	restarted := func(m *protobufs.AgentToServer) { m.InstanceUid, m.RemoteConfigStatus = uid2, nil }
	for sequence := uint64(0); sequence < 10; sequence++ {
		if offered(f.poll("a", message(sequence, restarted))) == 1 {
			return
		}
		f.wait(30 * time.Second)
	}
	t.Errorf("no offer in 5 minutes: %+v", f.agent())
}

// A Supervisor goes back to its old config, and that one does not start any more either.
func TestAgentThatRefusesTheOldConfigToo(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(0, status(1, applied, "")))
	f.publish("02")
	offers := 0
	for sequence := uint64(1); sequence < 2*60*24; sequence += 3 {
		if offered(f.poll("a", message(sequence, short))) == 2 {
			offers++
			f.poll("a", message(sequence+1, short, status(2, failed, "the port is taken")))
			f.poll("a", message(sequence+2, short, status(1, failed, "the port is taken")))
		} else {
			f.poll("a", message(sequence+1, short))
			f.poll("a", message(sequence+2, short))
		}
		if a := f.agent(); a.State != agents.Refused || a.RefusedHash != "02" {
			t.Fatalf("after %d offers: state %s, refused %q", offers, a.State, a.RefusedHash)
		}
		f.wait(90 * time.Second)
	}
	if offers < 2 || offers > 6 { // now, then after 1, 2, 4, 8 and 16 hours
		t.Errorf("%d offers in a day and a half", offers)
	}
	f.publish("01")
	if a := f.agent(); a.State != agents.Refused {
		t.Errorf("the old config is wanted again: state %s", a.State)
	}
}

// Nothing comes any more, so nothing but the time can change the state.
func TestAgentThatGoesAwayWithAnOpenQuestion(t *testing.T) {
	f := newFixture(t)
	f.poll("a", message(1, status(1, applied, ""), health(true, "")))
	f.poll("a", message(5, short))
	f.wait(59 * time.Second)
	if a := f.agent(); a.State != agents.Active {
		t.Errorf("before a minute: %+v", a)
	}
	f.wait(time.Second)
	if a := f.agent(); a.State != agents.Applied {
		t.Errorf("after a minute: %+v", a)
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
		f.store.Now = time.Now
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
		time.Sleep(8 * time.Second)
		f.wantOffer("soon", conn.next(), -1)
		time.Sleep(2 * time.Second)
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

// A refused config comes again after 1 h, 2 h, 4 h and so on, whatever the agent says.
func TestRefusedConfigComesAgainLater(t *testing.T) {
	again := func(m *protobufs.AgentToServer) { m.InstanceUid = uid2 }
	for name, says := range map[string][]func(*protobufs.AgentToServer){
		"nothing":                 {short},
		"still no":                {short, status(2, failed, "no")},
		"its health":              {short, health(true, "")},
		"it tries":                {short, status(2, applying, "")},
		"it went back":            {short, status(1, applied, "")},
		"it has no config":        {short, noConfig},
		"it started with the old": {again, status(1, applied, "")},
		"it started without":      {again, noConfig},
	} {
		f := newFixture(t)
		f.poll("a", message(1, status(1, applied, "")))
		f.publish("02")
		f.wantOffer("new config", f.poll("a", message(2, short)), 2)
		f.poll("a", message(3, short, status(2, failed, "no")))
		var hours []string
		for i := range uint64(6 * 24 * 6) { // every 10 minutes for 6 days
			f.wait(10 * time.Minute)
			if offered(f.poll("a", message(4+i, says...))) == 2 {
				hours = append(hours, fmt.Sprint(f.store.Now().Sub(f.start).Hours()))
			}
			if a := f.agent(); a.State != agents.Refused || a.Reason != "no" {
				t.Fatalf("%s: %+v", name, a)
			}
		}
		if got, want := strings.Join(hours, " "), "1 3 7 15 31 55 79 103 127"; got != want {
			t.Errorf("%s: offers after %s hours, want %s", name, got, want)
		}
		f.poll("a", message(9999, short, status(2, applied, "")))
		if a := f.agent(); a.State != agents.Active || a.Reason != "" {
			t.Errorf("%s: it took it after all: %+v", name, a)
		}
	}
}

// The OpenTelemetry Supervisor starts its agent new for each try, and then goes back to the older config.
func TestAgentThatGoesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		f.store.Now = time.Now
		conn := newConn()
		c := f.connect("a", conn)
		defer c.OnConnectionClose(conn)
		n, offers := uint64(1), 0
		say := func(changes ...func(*protobufs.AgentToServer)) {
			f.say(c, conn, message(n, changes...))
			n++
		}
		say(status(1, applied, ""))
		f.publish("02")
		for start := time.Now(); time.Since(start) < 24*time.Hour; time.Sleep(30 * time.Second) {
			for m := conn.next(); m != nil; m = conn.next() {
				if offered(m) == 2 {
					offers++
					say(short, status(2, applying, ""))
					say(short, status(2, failed, "crash"))
					say(short, status(1, applied, ""))
				}
			}
		}
		if a := f.agent(); offers != 5 || a.State != agents.Refused || a.Reason != "crash" || a.Running.Hash != "01" {
			t.Errorf("%d offers in a day: %+v", offers, a)
		}
	})
}

// 02 is refused, then 03 is wanted for a while, and then 02 again.
func TestRefusedConfigAfterAnotherOne(t *testing.T) {
	refused := func(f *fixture) {
		f.poll("a", message(1, status(1, applied, "")))
		f.publish("02")
		f.poll("a", message(2, short))
		f.poll("a", message(3, short, status(2, failed, "no")))
		f.wait(30 * time.Minute)
		f.publish("03")
	}
	for name, tt := range map[string]struct {
		between func(f *fixture)
		answer  bool
	}{
		"the agent is away":        {func(*fixture) {}, false},
		"no answer to the offer":   {func(f *fixture) { f.poll("a", message(4, short)) }, false},
		"the other one is applied": {func(f *fixture) { f.poll("a", message(4, short, status(3, applied, ""))) }, true},
		"the other one is refused": {func(f *fixture) { f.poll("a", message(4, short, status(3, failed, "also no"))) }, true},
	} {
		f := newFixture(t)
		refused(f)
		tt.between(f)
		f.publish("02")
		a := f.agent()
		if tt.answer {
			if a.State != agents.Waiting {
				t.Errorf("%s: %+v", name, a)
			}
			f.wantOffer(name, f.poll("a", message(5, short)), 2)
			continue
		}
		if a.State != agents.Refused || a.Reason != "no" {
			t.Errorf("%s: %+v", name, a)
		}
		f.wantOffer(name+", before the next try", f.poll("a", message(5, short)), -1)
		f.wait(30 * time.Minute)
		f.wantOffer(name+", next try", f.poll("a", message(6, short)), 2)
	}
}

// The clock was in the future when the agent refused a config.
func TestRefusedWithAWrongClock(t *testing.T) {
	f := newFixture(t)
	f.wait(10 * 365 * 24 * time.Hour)
	f.poll("a", message(1))
	f.poll("a", message(2, short, status(1, failed, "no")))
	f.wait(-10 * 365 * 24 * time.Hour)
	f.wantOffer("the time is not known", f.poll("a", message(3, short)), 1)
	f.wantOffer("now it is", f.poll("a", message(4, short)), -1)
}

// The Java client counts a poll that did not arrive.
func TestLostPollChangesNoState(t *testing.T) {
	f := newFixture(t)
	full := []func(*protobufs.AgentToServer){status(1, applied, ""), health(true, "")}
	f.poll("a", message(1, full...))
	ask := false
	for n := uint64(2); n < 3000; n++ {
		if n%20 == 0 || n%50 == 1 {
			n++ // lost
		}
		says := []func(*protobufs.AgentToServer){short}
		if ask {
			says = full
		}
		f.wait(30 * time.Second)
		ask = f.poll("a", message(n, says...)).Flags == fullAsk
	}
	if lines := strings.Count(f.log.String(), "agent state"); lines != 2 { // waiting, active
		t.Errorf("%d changes of the state:\n%.2000s", lines, f.log)
	}
	f.poll("a", message(5000, short))
	f.wait(time.Minute - time.Second)
	if f.poll("a", message(5001, short)); f.agent().State != agents.Active {
		t.Error("the question is not open for a minute")
	}
	f.wait(time.Second)
	if f.poll("a", message(5002, short)); f.agent().State != agents.Applied {
		t.Error("nobody knows the health")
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
	if a := f.agent(); a.HealthKnown(f.store.Now()) {
		t.Error("each message has a gap, but the first one of them counts")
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
	if a := f.agent(); answer != nil || a.Connected(f.store.Now()) {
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

// upgrade is the part before the WebSocket is there.
func (f *fixture) upgrade(name string) types.ConnectionCallbacks {
	place := f.enter(name, &f.link)
	r, _ := http.NewRequestWithContext(context.WithValue(f.t.Context(), placeKey{}, place), "GET", "/", nil)
	return f.connecting(r).ConnectionCallbacks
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
	if a := f.agent(); a.Open || a.Connected(f.store.Now()) {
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
	if a := f.agent(); a.Open || !a.Connected(f.store.Now()) {
		t.Errorf("agent: %+v", a)
	}
}

// Requests can wait on their way, and are heard in another order than they were let in.
func TestOnlyTheNewestConnectionCounts(t *testing.T) {
	f := newFixture(t)
	goodbye := func(m *protobufs.AgentToServer) { m.AgentDisconnect = &protobufs.AgentDisconnect{} }
	late := f.enter("a", &f.link)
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
		ss := newSession(place{name: "a"}, conn)
		go ss.write(func(*protobufs.ServerToAgent) {})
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

func TestWrongLogin(t *testing.T) {
	f := newFixture(t)
	url := f.listen()
	for _, header := range []string{basic("a", "SECRET-wrong-0123456789"), "Bearer SECRET", basic("SECRET-as-a-name", "x"), ""} {
		status, header := post(t, url, header, nil)
		if status != http.StatusUnauthorized || header.Get("WWW-Authenticate") == "" {
			t.Errorf("status %d", status)
		}
	}
	if status, _ := post(t, url, basic("a", tokenA), nil); status != http.StatusOK {
		t.Errorf("a good login: status %d", status)
	}
	if log := f.log.String(); f.WrongLogins.Load() != 4 || strings.Contains(log, "SECRET") || strings.Count(log, "wrong login") != 1 {
		t.Errorf("%d wrong logins, log:\n%s", f.WrongLogins.Load(), log)
	}
}

// What is not a right login gets its answer and is closed at once.
func TestWrongLoginDoesNotHoldItsConnection(t *testing.T) {
	f := newFixture(t)
	address := f.listenTCP()
	for _, request := range []string{
		"POST /v1/opamp HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\n", // and nothing more
		"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 200000\r\n\r\n",
		"GET /v1/opamp HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET //x HTTP/1.1\r\nHost: x\r\n\r\n",
		"GET /v1/../x HTTP/1.1\r\nHost: x\r\nAuthorization: " + basic("a", tokenA) + "\r\n\r\n",
		"OPTIONS * HTTP/1.1\r\nHost: x\r\n\r\n",
	} {
		conn := dial(t, address)
		start := time.Now()
		fmt.Fprint(conn, request)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		answer, err := io.ReadAll(conn)
		if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 40") || time.Since(start) > 2*time.Second {
			t.Errorf("%q: answer %q after %v, error %v", request, answer, time.Since(start), err)
		}
	}
}

func dial(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// listenTCP gives the address without the rest of the URL.
func (f *fixture) listenTCP() string {
	return strings.TrimSuffix(strings.TrimPrefix(f.listen(), "http://"), "/v1/opamp")
}

const pollRequest = "POST /v1/opamp HTTP/1.1\r\nHost: x\r\nContent-Type: application/x-protobuf\r\nContent-Length: 0\r\n"

// Strangers without a login cannot keep an agent away.
func TestAgentAmongStrangers(t *testing.T) {
	f := newFixture(t)
	address := f.listenTCP()
	login := "Authorization: " + basic("a", tokenA) + "\r\n\r\n"
	poll := func(name string) {
		start := time.Now()
		conn := dial(t, address)
		fmt.Fprint(conn, pollRequest+login)
		_ = conn.SetReadDeadline(start.Add(10 * time.Second))
		answer := make([]byte, 12)
		_, err := io.ReadFull(conn, answer)
		t.Logf("%s: %q after %v", name, answer, time.Since(start))
		if string(answer) != "HTTP/1.1 200" || time.Since(start) > 2*time.Second {
			t.Errorf("error %v", err)
		}
	}
	for range 1500 {
		dial(t, address)
	}
	poll("1500 silent connections")

	ctx, cancel := context.WithCancel(t.Context())
	var strangers sync.WaitGroup
	for range 1000 {
		strangers.Go(func() {
			for ctx.Err() == nil {
				if conn, err := net.Dial("tcp", address); err == nil {
					fmt.Fprint(conn, pollRequest+"\r\n")
					_, _ = io.Copy(io.Discard, conn)
					_ = conn.Close()
				}
			}
		})
	}
	for f.WrongLogins.Load() < 2000 {
		time.Sleep(time.Millisecond)
	}
	for range 3 {
		poll("1000 wrong logins at a time too")
	}
	cancel()
	strangers.Wait()
}

// An agent has 4 connections at most: a new one closes the one that was used last before all others.
func TestLinksOfOneAgent(t *testing.T) {
	f := newFixture(t)
	address := f.listenTCP()
	poll := func(conn net.Conn, authorization string) string {
		fmt.Fprint(conn, pollRequest+"Authorization: "+authorization+"\r\n\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		response, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			return "closed"
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return response.Status
	}
	other := dial(t, address)
	var conns []net.Conn
	for i := range 3 * maxLinks {
		conns = append(conns, dial(t, address))
		for _, conn := range []net.Conn{conns[i], conns[0]} { // the first one stays in use
			if got := poll(conn, basic("a", tokenA)); got != "200 OK" {
				t.Fatalf("connection %d: %s", i, got)
			}
		}
		if got := poll(other, basic("b", tokenB)); got != "200 OK" {
			t.Fatalf("another agent: %s", got)
		}
	}
	open := 0
	for _, conn := range conns {
		_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
			open++
		}
	}
	if open != maxLinks {
		t.Errorf("%d connections are open", open)
	}

	// Behind a proxy the next request on a connection can be from another agent.
	for range 2 * maxLinks {
		conn := dial(t, address)
		if one, two := poll(conn, basic("a", tokenA)), poll(conn, basic("b", tokenB)); one != "200 OK" || two != "200 OK" {
			t.Errorf("two agents on one connection: %s, %s", one, two)
		}
	}
	for name, p := range f.peers {
		f.mu.Lock()
		if len(p.links) > maxLinks {
			t.Errorf("%s has %d links", name, len(p.links))
		}
		f.mu.Unlock()
	}
}

// A connection can break just before its request is let in. Then nothing takes its link away later.
func TestLinkThatIsClosedAlready(t *testing.T) {
	f := newFixture(t)
	for range 3 * maxLinks {
		conn, _ := net.Pipe()
		f.enter("a", &link{Conn: conn, end: func() {}})
	}
	if n := len(f.peers["a"].links); n > maxLinks {
		t.Errorf("%d links", n)
	}
}

func TestLimitOfAllConnections(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := newFixture(t).limit(inner, 2)
	defer func() { _ = listener.Close() }()
	accepted := make(chan net.Conn, 5)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				close(accepted)
				return
			}
			accepted <- conn
		}
	}()
	for range 5 {
		dial(t, inner.Addr().String())
	}
	first := <-accepted
	<-accepted
	select {
	case <-accepted:
		t.Error("one connection too many")
	case <-time.After(50 * time.Millisecond):
	}
	_ = first.Close()
	_ = first.Close() // the library and the server both do it
	<-accepted
	select {
	case <-accepted:
		t.Error("the place was given back two times")
	case <-time.After(50 * time.Millisecond):
	}
}

// All places are taken by WebSockets, and the listener waits for a free one.
func TestStopWithoutRoom(t *testing.T) {
	f := newFixture(t)
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- f.http.Serve(f.limit(inner, 1)) }()
	conn := dial(t, inner.Addr().String())
	fmt.Fprint(conn, upgradeRequest+"Authorization: "+basic("a", tokenA)+"\r\n\r\n")
	answer := make([]byte, 12)
	if _, err := io.ReadFull(conn, answer); err != nil || string(answer) != "HTTP/1.1 101" {
		t.Fatalf("%q, error %v", answer, err)
	}
	stopped := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stopped <- f.Stop(ctx)
	}()
	select {
	case err := <-stopped:
		if err = errors.Join(err, <-served); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("error %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the stop hangs")
	}
}

const upgradeRequest = "GET /v1/opamp HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n" +
	"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n"

// A WebSocket is a link too, also in the moment when its request ended and the library did not start with
// it yet.
func TestLinksOfWebSockets(t *testing.T) {
	f := newFixture(t)
	url := f.listen()
	address := strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/v1/opamp")
	links := func(want int) {
		t.Helper()
		count := func() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.peer("a").links) }
		for start := time.Now(); count() != want; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("%d links, want %d", count(), want)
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
	links(0)
	for range 10 { // not a WebSocket at all
		conn := send("GET /v1/opamp HTTP/1.1\r\nHost: x\r\nConnection: close\r\n" + login + "\r\n")
		if got := answered(conn); got != "HTTP/1.1 400" {
			t.Errorf("answer %q", got)
		}
		_ = conn.Close()
	}
	links(0)

	first := send(upgradeRequest + login + "\r\n")
	if got := answered(first); got != "HTTP/1.1 101" {
		t.Fatalf("answer %q", got)
	}
	links(1)
	second := send(upgradeRequest + login + "\r\n")
	if got := answered(second); got != "HTTP/1.1 101" {
		t.Fatalf("answer %q", got)
	}
	links(1) // the first one is closed
	_ = second.Close()
	_ = first.Close()
	links(0)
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
	if status, _ := post(t, strings.TrimSuffix(url, "/opamp"), "", nil); status != http.StatusNotFound {
		t.Errorf("another path: status %d", status)
	}
}

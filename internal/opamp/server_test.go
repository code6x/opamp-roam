package opamp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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

func TestAgentThatTakesNoConfig(t *testing.T) {
	f := newFixture(t)
	f.wantOffer("poll", f.poll("a", message(1, func(m *protobufs.AgentToServer) { m.Capabilities = 1 })), -1)
	if a := f.agent(); a.State != agents.Waiting || a.Offered != "" {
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
	f.wantOffer("lost its config", f.poll("a", message(6, short, func(m *protobufs.AgentToServer) {
		m.RemoteConfigStatus = &protobufs.RemoteConfigStatus{}
	})), 2)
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

func TestFullStateIsAskedOnce(t *testing.T) {
	f := newFixture(t)
	first := f.poll("a", message(7, short))
	if first.Flags != fullAsk {
		t.Error("an unknown instance must be asked")
	}
	f.wantOffer("before the full state", first, -1)
	if answer := f.poll("a", message(8, status(1, applied, ""))); answer.Flags != 0 || offered(answer) != -1 {
		t.Errorf("after the full state: %v", answer)
	}
	f.wait(askEvery)
	if answer := f.poll("a", message(9, short)); answer.Flags != 0 {
		t.Error("asked without a reason")
	}
	if answer := f.poll("a", message(12, short)); answer.Flags != fullAsk {
		t.Error("a gap must be asked for")
	}
	for i := range uint64(50) { // an agent that does not listen
		f.wait(askEvery)
		if answer := f.poll("a", message(13+i, short)); answer.Flags != 0 {
			t.Fatal("asked again for the same gap")
		}
	}
	if f.agent().Reported != "01" {
		t.Error("the last value of a part must be kept")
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
	r, _ := http.NewRequestWithContext(context.WithValue(f.t.Context(), nameKey{}, name), "GET", "/", nil)
	callbacks := f.connecting(r).ConnectionCallbacks
	callbacks.OnConnected(f.t.Context(), conn)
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
	if p := f.peers["a"]; p.open != 0 || p.current != nil {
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
	conn.Disconnect()
	for i := range uint64(3) { // must not hang when the writer is gone
		f.say(c, conn, message(i+1))
	}
	c.OnConnectionClose(conn)
}

func TestWriteThatHangsIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newConn()
		conn.block = make(chan struct{})
		ss := newSession("a", conn)
		go ss.write(func() *protobufs.ServerToAgent { return nil })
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

func post(t *testing.T, url, authorization string, body io.Reader) *http.Response {
	t.Helper()
	r, _ := http.NewRequestWithContext(t.Context(), "POST", url, body)
	r.Header.Set("Content-Type", "application/x-protobuf")
	r.Header.Set("Authorization", authorization)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	return response
}

func TestWrongLoginStopsNobody(t *testing.T) {
	f := newFixture(t)
	f.refuseAfter = time.Second
	url := f.listen()
	start := time.Now()
	var group sync.WaitGroup
	for _, header := range []string{basic("a", "SECRET-wrong-0123456789"), "Bearer SECRET", basic("SECRET-as-a-name", "x"), ""} {
		group.Go(func() {
			response := post(t, url, header, nil)
			if response.StatusCode != http.StatusUnauthorized || response.Header.Get("WWW-Authenticate") == "" {
				t.Errorf("status %d", response.StatusCode)
			}
			if time.Since(start) < time.Second {
				t.Error("a wrong login must be answered late")
			}
		})
	}
	for f.WrongLogins.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	if status := post(t, url, basic("a", tokenA), nil).StatusCode; status != http.StatusOK || time.Since(start) > 900*time.Millisecond {
		t.Errorf("a good login: status %d after %v", status, time.Since(start))
	}
	group.Wait()
	if log := f.log.String(); strings.Contains(log, "SECRET") || strings.Count(log, "wrong login") != 1 {
		t.Errorf("log:\n%s", log)
	}
}

func TestLimits(t *testing.T) {
	f := newFixture(t)
	url := f.listen()
	if status := post(t, url, basic("a", tokenA), bytes.NewReader(make([]byte, render.MaxMessage+1))).StatusCode; status != http.StatusRequestEntityTooLarge {
		t.Errorf("a big message: status %d", status)
	}
	if status := post(t, url, basic("a", tokenA), strings.NewReader("\xff\xff")).StatusCode; status != http.StatusBadRequest {
		t.Errorf("not a message: status %d", status)
	}
	var writers []*io.PipeWriter
	var group sync.WaitGroup
	for range maxConnections {
		body, writer := io.Pipe()
		writers = append(writers, writer)
		group.Go(func() { post(t, url, basic("a", tokenA), body) })
	}
	busy := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.peer("a").busy }
	for busy() < maxConnections {
		time.Sleep(time.Millisecond)
	}
	response := post(t, url, basic("a", tokenA), nil)
	if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Retry-After") == "" {
		t.Errorf("one connection too many: status %d", response.StatusCode)
	}
	if status := post(t, url, basic("b", tokenB), nil).StatusCode; status != http.StatusOK {
		t.Errorf("another agent: status %d", status)
	}
	for _, writer := range writers {
		writer.Close()
	}
	group.Wait()
	for busy() > 0 {
		time.Sleep(time.Millisecond)
	}
	if status := post(t, strings.TrimSuffix(url, "/opamp"), "", nil).StatusCode; status != http.StatusNotFound {
		t.Errorf("another path: status %d", status)
	}
}

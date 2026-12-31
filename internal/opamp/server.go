// Package opamp talks to the agents: login, their messages, and the offers.
package opamp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server"
	"github.com/open-telemetry/opamp-go/server/types"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/render"
)

const (
	// maxConnections is for one agent: a new connection may come before the old one is closed.
	maxConnections = 4
	// moreConnections is for all that have no login yet.
	moreConnections = 100
	pingEvery       = 45 * time.Second
	pongTimeout     = 2 * time.Minute
	logEvery        = time.Minute
)

// Server is the OpAMP server. When it holds mu it does not wait for the network.
type Server struct {
	store       *agents.Store
	tokens      *Tokens
	log         *slog.Logger
	lib         server.OpAMPServer
	handler     server.HTTPHandlerFunc
	http        *http.Server
	refuseAfter time.Duration
	maxOpen     int // connections of all agents together
	now         func() time.Time

	Offers      atomic.Int64
	WrongLogins atomic.Int64

	mu       sync.Mutex
	peers    map[string]*peer
	loggedAt time.Time // the last line about a wrong login
}

type placeKey struct{}

// New makes a server that is not listening yet.
func New(path string, store *agents.Store, tokens *Tokens, log *slog.Logger) (*Server, error) {
	s := &Server{
		store: store, tokens: tokens, log: log,
		refuseAfter: time.Second, maxOpen: maxConnections*len(store.List()) + moreConnections,
		now: time.Now, peers: map[string]*peer{},
	}
	s.lib = server.New(libLogger{log})
	handler, connContext, err := s.lib.Attach(server.Settings{
		Callbacks:             types.Callbacks{OnConnecting: s.connecting},
		MaxMessageSize:        render.MaxMessage,
		WebSocketPingInterval: pingEvery,
		WebSocketPongTimeout:  pongTimeout,
		// WebSocket compression stays off: its limit counts the bytes before they are unpacked.
	})
	if err != nil {
		return nil, err
	}
	s.handler = handler
	mux := http.NewServeMux()
	mux.HandleFunc(path, s.serve)
	if path != "/" {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			hangUp(w, time.Second)
			http.NotFound(w, r)
		})
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true) // a WebSocket needs HTTP/1.1
	s.http = &http.Server{
		Handler:           mux,
		ConnContext:       connContext,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       sendTimeout,
		WriteTimeout:      sendTimeout + 30*time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	return s, nil
}

// Serve answers until Stop. A nil certificate means that a proxy does TLS.
func (s *Server) Serve(listener net.Listener, certificate *tls.Certificate) error {
	listener = newLimitListener(listener, s.maxOpen)
	var err error
	if certificate == nil {
		err = s.http.Serve(listener)
	} else {
		s.http.TLSConfig = &tls.Config{Certificates: []tls.Certificate{*certificate}, MinVersion: tls.VersionTLS12}
		err = s.http.ServeTLS(listener, "", "")
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Stop closes all connections and waits for them.
func (s *Server) Stop(ctx context.Context) error {
	return errors.Join(s.http.Shutdown(ctx), s.lib.Stop(ctx))
}

// serve checks the login before the OpAMP library sees the request.
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	name, ok := s.tokens.Login(r)
	if !ok {
		s.refuse(w, r)
		return
	}
	place := s.enter(name)
	if place == nil {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many connections of this agent", http.StatusServiceUnavailable)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), placeKey{}, place))
	if isPoll(r) {
		defer place.back()
		s.handler(w, r)
		return
	}
	up := &upgrade{ResponseWriter: w, place: place}
	defer func() {
		if !up.done {
			place.back()
		}
	}()
	s.handler(up, r)
}

// isPoll tells a plain HTTP request from a WebSocket as the library does.
func isPoll(r *http.Request) bool { return r.Header.Get("Content-Type") == "application/x-protobuf" }

// hangUp ends the connection after the answer, and does not wait longer for the rest of the request.
func hangUp(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(wait))
}

// refuse answers late, to make guessing slow. Only this request waits: behind a proxy all agents
// have one address.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request) {
	s.WrongLogins.Add(1)
	s.logWrongLogin(r)
	hangUp(w, s.refuseAfter)
	select {
	case <-time.After(s.refuseAfter):
	case <-r.Context().Done():
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="opamp-roam"`)
	http.Error(w, "wrong login", http.StatusUnauthorized)
}

func (s *Server) logWrongLogin(r *http.Request) {
	s.mu.Lock()
	now := s.now()
	quiet := now.Sub(s.loggedAt) < logEvery
	if !quiet {
		s.loggedAt = now
	}
	s.mu.Unlock()
	if quiet {
		return
	}
	// Any other name is not logged: it could be a token in the wrong place.
	agent := "not known"
	if user, _, ok := r.BasicAuth(); ok && s.tokens.Knows(user) {
		agent = user
	}
	s.log.Warn("wrong login", "agent", agent, "since_start", s.WrongLogins.Load())
}

// peer needs mu.
func (s *Server) peer(name string) *peer {
	p := s.peers[name]
	if p == nil {
		p = &peer{}
		s.peers[name] = p
	}
	return p
}

// connecting makes the callbacks of one connection or one HTTP request.
func (s *Server) connecting(r *http.Request) types.ConnectionResponse {
	place := r.Context().Value(placeKey{}).(*place)
	if isPoll(r) {
		return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
			OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				return s.poll(place, msg)
			},
		}}
	}
	var ss *session // the library calls these one after the other
	return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
		OnConnected: func(_ context.Context, conn types.Connection) {
			ss = newSession(place, conn)
			s.connected(ss)
		},
		OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if answer := s.hear(ss, msg); answer != nil {
				ss.reply(answer)
			}
			return nil // the writer of the session sends it
		},
		OnConnectionClose: func(types.Connection) { s.disconnected(ss) },
	}}
}

func (s *Server) connected(ss *session) {
	name := ss.place.name
	s.mu.Lock()
	p := s.peer(name)
	old := ss // a newer one was heard already
	if ss.place.number > p.newest {
		p.newest = ss.place.number
		old, p.current = p.current, ss
		p.lost() // what was sent on the old connection
		s.store.Update(name, func(a *agents.Agent) { a.Open, a.LastContact = true, s.now() })
	}
	s.mu.Unlock()
	if old != nil {
		_ = old.conn.Disconnect()
	}
	s.log.Debug("connected", "agent", name)
	go ss.write(func(msg *protobufs.ServerToAgent) time.Duration {
		s.mu.Lock()
		defer s.mu.Unlock()
		if p.current != ss || !ss.ready {
			return 0
		}
		return s.news(name, msg)
	})
}

func (s *Server) disconnected(ss *session) {
	close(ss.closed)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(ss.place.name)
	if p.current != ss {
		return // a newer connection took its place, so the agent is not away
	}
	p.current = nil
	s.store.Update(ss.place.name, func(a *agents.Agent) { a.Open = false })
	s.log.Debug("disconnected", "agent", ss.place.name)
}

// hear takes a message of a WebSocket and gives the answer without the news. Nil means no answer.
func (s *Server) hear(ss *session, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peer(ss.place.name).current != ss {
		return nil // a last message on a connection that was replaced
	}
	answer := s.receive(ss.place.name, msg, false)
	ss.ready = ss.ready || answer != nil && answer.ErrorResponse == nil
	return answer
}

// poll answers one HTTP request.
func (s *Server) poll(place *place, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
	s.mu.Lock()
	p := s.peer(place.name)
	goodbye := msg.AgentDisconnect != nil
	if place.number < p.newest || goodbye && p.current != nil {
		s.mu.Unlock()
		if goodbye {
			return nil
		}
		// A newer connection or request was faster, so this one tells nothing new.
		return &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid, Capabilities: capabilities}
	}
	p.newest = place.number
	before := s.letGo(place.name) // the agent came back over HTTP
	answer := s.receive(place.name, msg, true)
	if answer != nil && answer.ErrorResponse == nil {
		s.news(place.name, answer)
	}
	s.mu.Unlock()
	if before != nil {
		_ = before.conn.Disconnect()
	}
	return answer
}

// letGo takes the WebSocket of an agent out of use. The caller has mu, and closes the WebSocket without it.
func (s *Server) letGo(name string) *session {
	p := s.peer(name)
	before := p.current
	if before != nil {
		p.current = nil
		s.store.Update(name, func(a *agents.Agent) { a.Open = false })
	}
	return before
}

// receive takes a message in and makes the answer, without the news. Nil means no answer. The caller has mu.
func (s *Server) receive(name string, msg *protobufs.AgentToServer, polls bool) *protobufs.ServerToAgent {
	newID := msg.Flags&uint64(protobufs.AgentToServerFlags_AgentToServerFlags_RequestInstanceUid) != 0
	if len(msg.InstanceUid) != uidSize && !newID {
		return badUID(msg.InstanceUid)
	}
	p := s.peer(name)
	now := s.now()
	full, asked := p.hear(msg, now)
	s.store.Update(name, func(a *agents.Agent) {
		before, sure := a.Reported, !a.Unsure
		a.LastContact = now
		a.Polls = polls && msg.AgentDisconnect == nil
		a.Incomplete = p.needFull
		apply(a, msg, full, asked)
		if sure && before != "" && before == p.sent && a.Reported != before {
			p.leaves(before)
		}
	})
	if msg.AgentDisconnect != nil {
		return nil
	}
	answer := &protobufs.ServerToAgent{InstanceUid: msg.InstanceUid, Capabilities: capabilities}
	if newID {
		uid := newUID(now)
		p.instance = string(uid) // the next message comes with it, and is not from an unknown one
		answer.AgentIdentification = &protobufs.AgentIdentification{NewInstanceUid: uid}
	}
	return answer
}

// news puts in what the agent must hear now: the question for its full state, and its config. It
// returns how long to wait and look again; 0 is for a change only. The caller has mu.
func (s *Server) news(name string, msg *protobufs.ServerToAgent) (wait time.Duration) {
	p := s.peer(name)
	now := s.now()
	agent, config := s.store.Get(name)
	if config == nil {
		config = &render.Config{}
	}
	if len(msg.InstanceUid) == 0 {
		msg.InstanceUid = []byte(p.instance)
	}
	msg.Capabilities = capabilities
	if p.ask(&agent, now) {
		msg.Flags = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
	}
	if config.Hash == "" {
		return 0
	}
	offer, wait := p.due(&agent, now)
	if offer {
		p.offered(config.Hash, now)
		s.store.Update(name, func(a *agents.Agent) { a.SetOffered(now) })
		s.Offers.Add(1)
		msg.RemoteConfig = remoteConfig(config)
	}
	return wait
}

// Push looks at each connected agent again, after a new revision.
func (s *Server) Push() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.peers {
		if p.current != nil {
			p.current.push()
		}
	}
}

// Drop closes the connections of agents whose token is not valid any more.
func (s *Server) Drop(names []string) {
	for _, name := range names {
		s.mu.Lock()
		before := s.letGo(name)
		s.mu.Unlock()
		if before != nil {
			_ = before.conn.Disconnect()
		}
	}
}

// libLogger takes the log of the library. A lost connection is normal here, so all of it is debug.
type libLogger struct{ log *slog.Logger }

func (l libLogger) Debugf(ctx context.Context, format string, v ...any) {
	if l.log.Enabled(ctx, slog.LevelDebug) {
		l.log.DebugContext(ctx, "opamp: "+fmt.Sprintf(format, v...))
	}
}

func (l libLogger) Errorf(ctx context.Context, format string, v ...any) { l.Debugf(ctx, format, v...) }

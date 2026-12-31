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
	pingEvery      = 45 * time.Second
	pongTimeout    = 2 * time.Minute
	logEvery       = time.Minute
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
	now         func() time.Time

	Offers      atomic.Int64
	WrongLogins atomic.Int64

	mu       sync.Mutex
	peers    map[string]*peer
	loggedAt time.Time // the last line about a wrong login
}

type nameKey struct{}

// New makes a server that is not listening yet.
func New(path string, store *agents.Store, tokens *Tokens, log *slog.Logger) (*Server, error) {
	s := &Server{
		store: store, tokens: tokens, log: log,
		refuseAfter: time.Second, now: time.Now, peers: map[string]*peer{},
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
	if !s.enter(name) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many connections of this agent", http.StatusServiceUnavailable)
		return
	}
	defer s.leave(name)
	s.handler(w, r.WithContext(context.WithValue(r.Context(), nameKey{}, name)))
}

// refuse answers late, to make guessing slow. Only this request waits: behind a proxy all agents
// have one address.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request) {
	s.WrongLogins.Add(1)
	s.logWrongLogin(r)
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

func (s *Server) enter(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(name)
	if p.open+p.busy >= maxConnections {
		return false
	}
	p.busy++
	return true
}

func (s *Server) leave(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peer(name).busy--
}

// connecting makes the callbacks of one connection or one HTTP request.
func (s *Server) connecting(r *http.Request) types.ConnectionResponse {
	name := r.Context().Value(nameKey{}).(string)
	if r.Header.Get("Content-Type") == "application/x-protobuf" {
		return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
			OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
				return s.poll(name, msg)
			},
		}}
	}
	var ss *session // the library calls these one after the other
	return types.ConnectionResponse{Accept: true, ConnectionCallbacks: types.ConnectionCallbacks{
		OnConnected: func(_ context.Context, conn types.Connection) {
			ss = newSession(name, conn)
			s.connected(ss)
		},
		OnMessage: func(_ context.Context, _ types.Connection, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
			if answer := s.receive(name, ss, msg); answer != nil {
				ss.reply(answer)
			}
			return nil // the writer of the session sends it
		},
		OnConnectionClose: func(types.Connection) { s.disconnected(ss) },
	}}
}

func (s *Server) connected(ss *session) {
	s.mu.Lock()
	p := s.peer(ss.name)
	p.open++
	before := p.current
	p.current = ss
	p.sent = "" // what was sent on the old connection may be lost
	s.store.Update(ss.name, func(a *agents.Agent) { a.Open, a.LastContact = true, s.now() })
	s.mu.Unlock()
	if before != nil {
		_ = before.conn.Disconnect()
	}
	s.log.Debug("connected", "agent", ss.name)
	go ss.write(func() *protobufs.ServerToAgent { return s.offer(ss.name, ss) })
}

func (s *Server) disconnected(ss *session) {
	close(ss.closed)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(ss.name)
	p.open--
	if p.current != ss {
		return // a newer connection took its place, so the agent is not away
	}
	p.current = nil
	s.store.Update(ss.name, func(a *agents.Agent) { a.Open = false })
	s.log.Debug("disconnected", "agent", ss.name)
}

// poll answers one HTTP request.
func (s *Server) poll(name string, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
	s.closeWebSocket(name)
	answer := s.receive(name, nil, msg)
	if answer != nil && answer.ErrorResponse == nil {
		if offer := s.offer(name, nil); offer != nil {
			answer.RemoteConfig = offer.RemoteConfig
		}
	}
	return answer
}

// closeWebSocket is for an agent that comes back over HTTP.
func (s *Server) closeWebSocket(name string) {
	s.mu.Lock()
	p := s.peer(name)
	before := p.current
	if before != nil {
		p.current = nil
		s.store.Update(name, func(a *agents.Agent) { a.Open = false })
	}
	s.mu.Unlock()
	if before != nil {
		_ = before.conn.Disconnect()
	}
}

// receive takes a message in and makes the answer, without the offer. Nil means no answer. For HTTP
// the session is nil.
func (s *Server) receive(name string, ss *session, msg *protobufs.AgentToServer) *protobufs.ServerToAgent {
	newID := msg.Flags&uint64(protobufs.AgentToServerFlags_AgentToServerFlags_RequestInstanceUid) != 0
	if len(msg.InstanceUid) != uidSize && !newID {
		return badUID(msg.InstanceUid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(name)
	if p.current != ss {
		return nil // a last message on a connection that was replaced
	}
	if ss != nil {
		ss.ready = true
	}
	now := s.now()
	full := p.hear(msg)
	s.store.Update(name, func(a *agents.Agent) {
		before := a.Reported
		apply(a, msg, full, ss == nil, now)
		if before == p.sent && a.Reported != before {
			p.sent = "" // it had the last offer, and went away from it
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
	if p.ask(now) {
		answer.Flags = uint64(protobufs.ServerToAgentFlags_ServerToAgentFlags_ReportFullState)
	}
	return answer
}

// offer returns a message with the config for the agent, or nil when there is nothing to offer.
func (s *Server) offer(name string, ss *session) *protobufs.ServerToAgent {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(name)
	if p.current != ss || ss != nil && !ss.ready {
		return nil
	}
	now := s.now()
	agent, config := s.store.Get(name)
	if !p.due(agent, config, now) {
		return nil
	}
	p.sent, p.sentAt = config.Hash, now
	s.store.Update(name, func(a *agents.Agent) { a.Offered = config.Hash })
	s.Offers.Add(1)
	return &protobufs.ServerToAgent{
		InstanceUid: []byte(p.instance), Capabilities: capabilities, RemoteConfig: remoteConfig(config),
	}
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
		s.closeWebSocket(name)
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

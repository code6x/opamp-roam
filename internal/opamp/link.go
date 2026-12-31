package opamp

import (
	"context"
	"net"
	"slices"
	"sync"
)

const (
	// maxOpen is for all connections of the server.
	maxOpen = 2000
	// maxLinks is for one agent: a new connection may come before the old one is closed.
	maxLinks = 4
)

// link is an open connection. It belongs to the agent of its last right login.
type link struct {
	net.Conn
	peer *peer  // nil: no login yet; guarded by Server.mu
	end  func() // runs once
}

func (l *link) Close() error {
	l.end()
	return l.Conn.Close()
}

// linkListener lets in as many connections as it has room for. The others wait.
type linkListener struct {
	net.Listener
	server *Server
	room   chan struct{}
	closed <-chan struct{}
	end    func()
}

func (s *Server) limit(listener net.Listener, room int) *linkListener {
	ctx, end := context.WithCancel(context.Background())
	return &linkListener{listener, s, make(chan struct{}, room), ctx.Done(), end}
}

func (l *linkListener) Close() error {
	l.end()
	return l.Listener.Close()
}

func (l *linkListener) Accept() (net.Conn, error) {
	select {
	case l.room <- struct{}{}:
	case <-l.closed:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.room
		return nil, err
	}
	next := &link{Conn: conn}
	next.end = sync.OnceFunc(func() {
		<-l.room
		l.server.mu.Lock()
		defer l.server.mu.Unlock()
		next.give(nil)
	})
	return next, nil
}

// give takes a link from its agent and gives it to another one, or to nobody. The caller has Server.mu.
func (l *link) give(to *peer) {
	if l.peer != nil {
		l.peer.links = slices.DeleteFunc(l.peer.links, func(other *link) bool { return other == l })
	}
	if l.peer = to; to != nil {
		to.links = append(to.links, l)
	}
}

// place is a request of an agent. The numbers are in the order in which the requests came.
type place struct {
	name   string
	number uint64
}

// enter gives a link to the agent that logged in on it. When the agent has too many of them, the one that
// was used last a longer time ago than the others is closed: a roaming device leaves dead ones behind.
func (s *Server) enter(name string, l *link) place {
	s.mu.Lock()
	p := s.peer(name)
	p.number++
	next := place{name, p.number}
	l.give(p)
	var oldest *link
	if len(p.links) > maxLinks {
		oldest = p.links[0]
		oldest.give(nil)
	}
	s.mu.Unlock()
	if oldest != nil {
		_ = oldest.Close()
	}
	return next
}

package opamp

import (
	"bufio"
	"net"
	"net/http"
	"sync"
)

// place is one of the few connections that an agent may have at a time. It is taken once, after the
// login, and given back once: at the end of an HTTP request, or when a WebSocket is closed.
type place struct {
	name   string
	number uint64 // the order in which the connections of an agent were let in
	back   func()
}

// enter gives nil when the agent has too many connections.
func (s *Server) enter(name string) *place {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.peer(name)
	if p.places >= maxConnections {
		return nil
	}
	p.places++
	p.number++
	return &place{name: name, number: p.number, back: sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		p.places--
	})}
}

// upgrade sees when a request becomes a WebSocket. The handler of the request ends then, and the
// WebSocket goes on without it.
type upgrade struct {
	http.ResponseWriter
	place *place
	done  bool
}

func (u *upgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(u.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	u.done = true
	return &placedConn{conn, u.place}, buffer, nil
}

// placedConn gives the place back when the connection is closed, also when that is before the first
// message.
type placedConn struct {
	net.Conn
	place *place
}

func (c *placedConn) Close() error {
	c.place.back()
	return c.Conn.Close()
}

// limitListener lets in at most as many connections as it has room for. The others wait.
type limitListener struct {
	net.Listener
	room   chan struct{}
	closed chan struct{}
	once   sync.Once
}

func newLimitListener(listener net.Listener, most int) *limitListener {
	return &limitListener{Listener: listener, room: make(chan struct{}, most), closed: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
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
	return &limitedConn{Conn: conn, back: sync.OnceFunc(func() { <-l.room })}, nil
}

func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

type limitedConn struct {
	net.Conn
	back func()
}

func (c *limitedConn) Close() error {
	defer c.back()
	return c.Conn.Close()
}

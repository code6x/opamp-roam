package opamp

import (
	"context"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/open-telemetry/opamp-go/server/types"
)

// sendTimeout is enough for a full message over a very slow link.
const sendTimeout = 2 * time.Minute

// session is one WebSocket. Only its writer sends, so an older config can never go out after a newer one.
type session struct {
	place   *place
	conn    types.Connection
	ready   bool                          // the first message came; guarded by Server.mu
	replies chan *protobufs.ServerToAgent // answers without the news
	wake    chan struct{}                 // there may be a new config
	closed  chan struct{}                 // the connection is gone
	stopped chan struct{}                 // the writer is gone
}

func newSession(place *place, conn types.Connection) *session {
	return &session{
		place:   place,
		conn:    conn,
		replies: make(chan *protobufs.ServerToAgent),
		wake:    make(chan struct{}, 1),
		closed:  make(chan struct{}),
		stopped: make(chan struct{}),
	}
}

// push never waits: a slow agent must not stop the others.
func (ss *session) push() {
	select {
	case ss.wake <- struct{}{}:
	default:
	}
}

// reply gives an answer to the writer.
func (ss *session) reply(msg *protobufs.ServerToAgent) {
	select {
	case ss.replies <- msg:
	case <-ss.stopped:
	}
}

// write sends until the connection is gone. The news, which is the offer for example, are put in just
// before a message is sent. They can come later too: then wait is not 0.
func (ss *session) write(news func(*protobufs.ServerToAgent) (wait time.Duration)) {
	defer close(ss.stopped)
	later := time.NewTimer(0)
	later.Stop()
	for {
		msg, answer := &protobufs.ServerToAgent{}, false
		select {
		case <-ss.closed:
			return
		case msg = <-ss.replies:
			answer = true
		case <-ss.wake:
		case <-later.C:
		}
		if msg.ErrorResponse == nil {
			later.Stop()
			if wait := news(msg); wait > 0 {
				later.Reset(wait)
			}
		}
		if !answer && msg.Flags == 0 && msg.RemoteConfig == nil {
			continue
		}
		if err := ss.send(msg); err != nil {
			_ = ss.conn.Disconnect() // the agent will come back
			return
		}
	}
}

func (ss *session) send(msg *protobufs.ServerToAgent) error {
	// A dead connection takes no bytes, and gives no error for a long time.
	watchdog := time.AfterFunc(sendTimeout, func() { _ = ss.conn.Disconnect() })
	defer watchdog.Stop()
	return ss.conn.Send(context.Background(), msg)
}

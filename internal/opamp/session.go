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
	name    string
	conn    types.Connection
	ready   bool                          // the first message came; guarded by Server.mu
	replies chan *protobufs.ServerToAgent // answers without the offer
	wake    chan struct{}                 // there may be a new config
	closed  chan struct{}                 // the connection is gone
	stopped chan struct{}                 // the writer is gone
}

func newSession(name string, conn types.Connection) *session {
	return &session{
		name:    name,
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

// write sends until the connection is gone. The config of an offer is taken just before it is sent.
func (ss *session) write(offer func() *protobufs.ServerToAgent) {
	defer close(ss.stopped)
	for {
		var msg *protobufs.ServerToAgent
		select {
		case <-ss.closed:
			return
		case msg = <-ss.replies:
			if msg.ErrorResponse == nil {
				if o := offer(); o != nil {
					msg.RemoteConfig = o.RemoteConfig
				}
			}
		case <-ss.wake:
			if msg = offer(); msg == nil {
				continue
			}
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

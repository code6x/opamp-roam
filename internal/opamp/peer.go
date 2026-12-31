package opamp

import (
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/render"
)

const (
	// askEvery keeps an agent that counts wrong from sending its full state all the time.
	askEvery = time.Minute
	// repeatAfter is when an offer without an answer is sent again on the same connection.
	repeatAfter = time.Minute
)

// peer is what the server knows of an agent only while it runs.
type peer struct {
	current *session // the newest WebSocket, nil for an agent that polls
	open    int      // WebSockets, also those that are just closing
	busy    int      // HTTP requests

	instance string
	sequence uint64
	accepts  bool // it takes a remote config
	reports  bool // it reports what it did with it

	needFull bool // messages are missing
	asked    bool // the last answer asked for the full state
	askedAt  time.Time

	sent   string // the hash of the last offer, empty when it may be sent again
	sentAt time.Time
}

// hear compares a message with the one before. It returns true when the message has the full state,
// so a part that is not in it does not exist.
func (p *peer) hear(msg *protobufs.AgentToServer) (full bool) {
	known := string(msg.InstanceUid) == p.instance
	again := known && msg.SequenceNum == p.sequence
	gap := known && !again && msg.SequenceNum != p.sequence+1
	if !known || gap {
		p.needFull = true
	}
	// The same number means that our answer got lost. An agent that does not count has always 0.
	if !known || again && msg.SequenceNum != 0 {
		p.sent = ""
	}
	p.instance, p.sequence = string(msg.InstanceUid), msg.SequenceNum
	p.accepts = has(msg, protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig)
	p.reports = has(msg, protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig)

	// The description is in the full state only, or when it changed.
	if msg.AgentDescription != nil {
		full = p.needFull || p.asked
		p.needFull = false
	}
	p.asked = false
	return full
}

func has(msg *protobufs.AgentToServer, capability protobufs.AgentCapabilities) bool {
	return msg.Capabilities&uint64(capability) != 0
}

// ask tells if the answer should ask for the full state: once for each gap.
func (p *peer) ask(now time.Time) bool {
	if !p.needFull || now.Sub(p.askedAt) < askEvery {
		return false
	}
	p.needFull, p.asked, p.askedAt = false, true, now
	return true
}

// due tells if the config must be offered now.
func (p *peer) due(agent agents.Agent, config *render.Config, now time.Time) bool {
	if config == nil || !p.accepts || agent.Reported == config.Hash {
		return false
	}
	if p.asked {
		return false // the full state comes next, and may say that the agent has this config
	}
	if p.sent == config.Hash {
		return p.reports && now.Sub(p.sentAt) >= repeatAfter
	}
	return true
}

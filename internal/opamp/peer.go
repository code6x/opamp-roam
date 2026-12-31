package opamp

import (
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"

	"github.com/code6x/opamp-roam/internal/agents"
)

const (
	// The question for the full state is asked again after a pause that grows from firstPause to maxPause.
	firstPause = 10 * time.Second
	maxPause   = time.Hour
	// askAgain keeps an agent that counts wrong from sending its full state all the time.
	askAgain = time.Minute
	// holdOffer is how long an offer waits for the full state, which may say that it is not needed.
	holdOffer = 10 * time.Second
	// repeatAfter is when an offer without an answer is sent again on the same connection. It grows too.
	repeatAfter = time.Minute
	// retryAfter is the least time between two offers of a config that the agent refused.
	retryAfter = time.Hour
	// maxZeros is how many times the sequence number 0 may come again and mean a lost answer. An agent
	// that does not count has it for ever.
	maxZeros = 10

	acceptsConfig = uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig)
	reportsConfig = uint64(protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig)
)

// peer is what the server knows of an agent only while it runs.
type peer struct {
	places  int      // connections and requests that are open now
	number  uint64   // of the last one that was let in
	newest  uint64   // of the newest one that was heard: an older one does not count any more
	current *session // the WebSocket in use, nil for an agent that polls

	instance string
	sequence uint64
	zeros    int
	accepts  bool // it takes a remote config
	reports  bool // it reports what it did with it

	needFull  bool // messages are missing, until the full state comes
	asked     bool // the full state was asked for, and did not come yet
	askedAt   time.Time
	askPause  time.Duration
	holdUntil time.Time

	sent      string // the hash of the last offer, empty when it may be sent again
	sentAt    time.Time
	sentPause time.Duration
	left      string        // the last offer that the agent had and went away from
	leftPause time.Duration // how long it is not sent again after that
}

func grow(pause, first time.Duration) time.Duration { return min(max(2*pause, first), maxPause) }

// hear compares a message with the one before. full means that the message has the full state, so a part
// that is not in it does not exist. asked means that it is the answer to a question.
func (p *peer) hear(msg *protobufs.AgentToServer, now time.Time) (full, asked bool) {
	known := string(msg.InstanceUid) == p.instance
	again := known && msg.SequenceNum == p.sequence
	gap := known && !again && msg.SequenceNum != p.sequence+1
	if !known {
		p.zeros, p.asked, p.askPause = 0, false, min(p.askPause, askAgain)
	}
	if again && msg.SequenceNum == 0 {
		p.zeros++
	}
	if (!known || gap) && !p.needFull {
		p.needFull, p.holdUntil = true, now.Add(holdOffer)
	}
	// The same number means that our answer got lost.
	if !known || again && (msg.SequenceNum != 0 || p.zeros <= maxZeros) {
		p.lost()
	}
	p.instance, p.sequence = string(msg.InstanceUid), msg.SequenceNum
	p.accepts, p.reports = msg.Capabilities&acceptsConfig != 0, msg.Capabilities&reportsConfig != 0

	// The description is in the full state only, or when it changed.
	if msg.AgentDescription == nil {
		return false, false
	}
	full, asked = p.needFull || p.asked, p.asked
	p.needFull, p.asked, p.askPause = false, false, askAgain
	return full, asked
}

// lost is for an answer that the agent did not get, or may not have got.
func (p *peer) lost() {
	p.sent = ""
	if p.asked {
		p.askPause = 0
	}
}

// ask tells if the agent must be asked for its full state now.
func (p *peer) ask(agent *agents.Agent, now time.Time) bool {
	// The last report is about the wanted config, but then the agent got another one.
	unsure := p.reports && agent.Unsure && agent.Reported == agent.Wanted.Hash
	if !p.needFull && !unsure || now.Sub(p.askedAt) < p.askPause {
		return false
	}
	p.asked, p.askedAt, p.askPause = true, now, grow(p.askPause, firstPause)
	return true
}

// due tells if the wanted config must be offered now, or how long to wait and look again.
func (p *peer) due(agent *agents.Agent, now time.Time) (offer bool, wait time.Duration) {
	wanted := agent.Wanted.Hash
	from := time.Time{}
	switch {
	case !p.accepts:
		return false, 0
	case agent.State == agents.Refused:
		if !agent.Retry && !agent.Unsure { // unsure: it did not answer to the last try
			return false, 0
		}
		from = agent.OfferedAt.Add(retryAfter)
	case agent.Reported == wanted && !agent.Unsure:
		return false, 0
	case p.sent == wanted:
		return p.reports && now.Sub(p.sentAt) >= p.sentPause, 0
	case p.left == wanted:
		from = p.sentAt.Add(p.leftPause)
	}
	if p.needFull && from.Before(p.holdUntil) {
		from = p.holdUntil
	}
	if now.Before(from) {
		return false, from.Sub(now)
	}
	return true, 0
}

// offered keeps that the config was sent now.
func (p *peer) offered(hash string, now time.Time) {
	if p.sent == hash {
		p.sentPause = grow(p.sentPause, repeatAfter)
	} else {
		p.sentPause = repeatAfter
	}
	if p.left != hash {
		p.left, p.leftPause = "", 0
	}
	p.sent, p.sentAt = hash, now
}

// leaves is for an agent that had the last offer and reports another config now: it gets the offer again,
// but each time later.
func (p *peer) leaves(hash string) {
	if p.left == hash {
		p.leftPause = grow(p.leftPause, repeatAfter)
	}
	p.left, p.sent = hash, ""
}

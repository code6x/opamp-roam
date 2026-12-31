// Package agents keeps the state of each agent.
package agents

import (
	"encoding/hex"
	"slices"
	"time"

	"github.com/code6x/opamp-roam/internal/text"
)

// State says how far an agent is with the config that git wants for it.
type State string

// The states. See DESIGN.md.
const (
	None    State = "none"
	Waiting State = "waiting"
	Applied State = "applied"
	Active  State = "active"
	Refused State = "refused"
)

// States has all states, for the metrics.
var States = []State{None, Waiting, Applied, Active, Refused}

// Result is what the agent said about the last config that it got.
type Result string

// The results. An empty one means that the agent said nothing.
const (
	ResultApplied  Result = "applied"
	ResultApplying Result = "applying"
	ResultFailed   Result = "failed"
)

// An agent that polls over HTTP is seen as connected for this time after its last request.
const pollWindow = 5 * time.Minute

const (
	maxText = 500
	maxHash = 64
	// maxKnown is how many older configs keep their revision, to name what an agent runs.
	maxKnown = 20

	// An agent that refuses a config goes back to an older one at once, and says so. Another config
	// that comes later than this is news: the agent changed, and wants a new check.
	goBackTime = 2 * time.Minute
)

// Config is a config by its fingerprint, and the revision that brought it.
type Config struct {
	Hash     string `json:"hash"`
	Revision string `json:"revision"`
}

// Agent is all that is known about one agent. The JSON form is the state file.
type Agent struct {
	Name string `json:"-"`

	Wanted  Config `json:"wanted"`
	Running Config `json:"running"`
	State   State  `json:"state"`

	Offered   Config    `json:"last_offer"`
	OfferedAt time.Time `json:"last_offer_at"`
	Unsure    bool      `json:"unsure"` // it got another config after its last report

	Reported     string `json:"reported"`      // the hash in the last report of the agent, empty: it has no config
	ReportResult Result `json:"report_result"` // and what it said about it

	RefusedHash string    `json:"refused"` // the wanted config, when the agent refused it
	RefusedAt   time.Time `json:"refused_at"`
	Reason      string    `json:"reason"` // why
	Retry       bool      `json:"retry"`  // it wants to check the refused config again

	Incomplete bool `json:"incomplete"` // a message is missing, so the last values may be old

	Healthy *bool  `json:"healthy"` // nil: it does not report its health
	Health  string `json:"health"`
	Version string `json:"version"`

	LastContact time.Time `json:"last_contact"`
	Polls       bool      `json:"polls"` // the last contact was over HTTP
	Open        bool      `json:"-"`     // a WebSocket is open

	Known []Config `json:"known"` // configs that were wanted before, the newest first
}

// Connected tells if the agent can get a config now, or with its next poll.
func (a *Agent) Connected(now time.Time) bool {
	return a.Open || a.Polls && now.Sub(a.LastContact) < pollWindow
}

// Report is what an agent says about a config.
type Report struct {
	Hash   []byte // empty: it has no config of this server
	Result Result
	Reason string
	Full   bool // it is a part of the full state
	Asked  bool // the server asked for the full state
}

// SetReport keeps a report. LastContact must be the time of it.
func (a *Agent) SetReport(r Report) {
	before := a.Reported
	a.Reported = hex.EncodeToString(r.Hash[:min(len(r.Hash), maxHash)])
	a.ReportResult = r.Result
	if r.Full || a.Reported == a.Offered.Hash {
		a.Unsure = false
	}
	switch {
	case a.Reported != "" && a.Reported == a.Wanted.Hash:
		switch r.Result {
		case ResultFailed:
			a.RefusedHash, a.RefusedAt, a.Retry = a.Reported, a.LastContact, false
			a.Reason = text.Clean(r.Reason, maxText)
		case ResultApplied:
			a.accept()
		}
	case a.RefusedHash == "":
	case r.Full && !r.Asked: // the agent started again
		a.Retry = true
	case a.Reported != before && (a.Reported == "" || a.LastContact.Sub(a.RefusedAt) > goBackTime):
		a.Retry = true
	}
}

// accept forgets that the wanted config was refused.
func (a *Agent) accept() {
	a.RefusedHash, a.RefusedAt, a.Reason, a.Retry = "", time.Time{}, "", false
}

// SetOffered keeps that the wanted config was sent now.
func (a *Agent) SetOffered(now time.Time) {
	a.Offered, a.OfferedAt, a.Retry = a.Wanted, now, false
	a.Unsure = a.Unsure || a.Reported != a.Wanted.Hash
}

// SetHealth keeps the health. Nil means that the agent does not report it.
func (a *Agent) SetHealth(healthy *bool, about string) {
	a.Healthy = healthy
	a.Health = text.Clean(about, maxText)
}

// SetVersion keeps the version of the agent program.
func (a *Agent) SetVersion(version string) {
	a.Version = text.Clean(version, 100)
}

func (a *Agent) want(next Config) {
	if a.Wanted.Hash == next.Hash {
		return // the same config from a newer commit changes nothing
	}
	if a.Wanted.Hash != "" {
		same := func(c Config) bool { return c.Hash == a.Wanted.Hash }
		a.Known = slices.Insert(slices.DeleteFunc(a.Known, same), 0, a.Wanted)
		a.Known = a.Known[:min(len(a.Known), maxKnown)]
	}
	a.Wanted = next
	a.accept()
}

// settle works out what follows from the other fields.
func (a *Agent) settle() {
	switch {
	case a.Reported == "":
		a.Running = Config{}
	case a.ReportResult == ResultApplied:
		a.Running = Config{Hash: a.Reported, Revision: a.revisionOf(a.Reported)}
	}
	a.State = a.state()
}

func (a *Agent) state() State {
	switch {
	case a.Wanted.Hash == "":
		return None
	case a.RefusedHash == a.Wanted.Hash:
		return Refused
	case a.Reported != a.Wanted.Hash || a.Unsure || a.ReportResult != ResultApplied:
		return Waiting
	case a.Incomplete || a.Healthy != nil && !*a.Healthy:
		return Applied
	}
	return Active
}

func (a *Agent) revisionOf(hash string) string {
	for _, known := range append([]Config{a.Wanted, a.Running, a.Offered}, a.Known...) {
		if known.Hash == hash {
			return known.Revision
		}
	}
	return ""
}

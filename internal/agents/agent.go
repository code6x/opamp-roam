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

	Offered      string `json:"offered"`       // the hash that was sent last
	Reported     string `json:"reported"`      // the hash in the last report of the agent
	ReportResult Result `json:"report_result"` // and what it said about it
	Reason       string `json:"reason"`        // why it refused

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

// SetReport keeps what the agent said about a config.
func (a *Agent) SetReport(hash []byte, result Result, reason string) {
	a.Reported = hex.EncodeToString(hash[:min(len(hash), maxHash)])
	a.ReportResult = result
	a.Reason = ""
	if result == ResultFailed {
		a.Reason = text.Clean(reason, maxText)
	}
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
}

// settle works out what follows from the other fields.
func (a *Agent) settle() {
	if a.ReportResult == ResultApplied && a.Reported != "" {
		a.Running = Config{Hash: a.Reported, Revision: a.revisionOf(a.Reported)}
	}
	a.State = a.state()
}

func (a *Agent) state() State {
	switch {
	case a.Wanted.Hash == "":
		return None
	case a.Reported != a.Wanted.Hash:
		return Waiting
	case a.ReportResult == ResultFailed:
		return Refused
	case a.ReportResult != ResultApplied:
		return Waiting
	case a.Healthy != nil && !*a.Healthy:
		return Applied
	}
	return Active
}

func (a *Agent) revisionOf(hash string) string {
	for _, known := range append([]Config{a.Wanted, a.Running}, a.Known...) {
		if known.Hash == hash {
			return known.Revision
		}
	}
	return ""
}

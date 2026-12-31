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

	// A refused config is offered again after firstRetry, and each time the pause is twice as long.
	firstRetry = time.Hour
	maxRetry   = 24 * time.Hour

	// maxMissing is how long the last known health counts while messages are missing. A failed poll is
	// normal for a roaming device: the next one brings the full state.
	maxMissing = time.Minute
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

	Offered Config `json:"last_offer"`
	Unsure  bool   `json:"unsure"` // it got another config after its last report

	Reported     string `json:"reported"`      // the hash in the last report of the agent, empty: it has no config
	ReportResult Result `json:"report_result"` // and what it said about it

	RefusedHash string        `json:"refused"`     // the last config that the agent refused
	Reason      string        `json:"reason"`      // why
	TriedAt     time.Time     `json:"tried_at"`    // when it refused it, or when it was offered again
	RetryPause  time.Duration `json:"retry_pause"` // how long it is not offered after that

	Missing time.Time `json:"missing_since"` // since when messages are missing, zero: the state is complete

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
}

// SetReport keeps a report. LastContact must be the time of it.
func (a *Agent) SetReport(r Report) {
	a.Reported = hex.EncodeToString(r.Hash[:min(len(r.Hash), maxHash)])
	a.ReportResult = r.Result
	if r.Full || a.Reported == a.Offered.Hash {
		a.Unsure = false
	}
	// An agent that goes back after a refusal, and cannot use its old config either, still refused the wanted one.
	wentBack := a.RefusedHash != "" && a.RefusedHash == a.Wanted.Hash && a.Reported != a.RefusedHash
	if r.Result != ResultFailed || wentBack {
		return
	}
	if a.RefusedHash != a.Reported {
		a.RefusedHash, a.TriedAt, a.RetryPause = a.Reported, a.LastContact, firstRetry
	}
	a.Reason = text.Clean(r.Reason, maxText)
}

// Retry tells if a refused config may be offered again.
func (a *Agent) Retry(now time.Time) bool {
	since := now.Sub(a.TriedAt)
	return since >= a.RetryPause || since < 0 // the clock was wrong, then or now
}

// SetOffered keeps that the wanted config was sent now.
func (a *Agent) SetOffered(now time.Time) {
	a.Offered = a.Wanted
	a.Unsure = a.Unsure || a.Reported != a.Wanted.Hash
	if a.State == Refused {
		a.TriedAt, a.RetryPause = now, min(2*a.RetryPause, maxRetry)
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

// HealthKnown is false when messages are missing for some time: the health may be old.
func (a *Agent) HealthKnown(now time.Time) bool {
	return a.Missing.IsZero() || now.Sub(a.Missing) < maxMissing
}

// forgetRevisions is for a state from another source. What the agent runs and refused stays.
func (a *Agent) forgetRevisions() {
	a.Wanted, a.Known = Config{}, nil
	a.Offered.Revision, a.Running.Revision = "", ""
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

// settle works out what follows from the other fields and the time.
func (a *Agent) settle(now time.Time) {
	switch {
	case a.Reported == "":
		a.Running = Config{}
	case a.ReportResult == ResultApplied:
		a.Running = Config{Hash: a.Reported, Revision: a.revisionOf(a.Reported)}
		// It took the refused config, or another one that was wanted after it.
		if a.Reported == a.RefusedHash || a.Reported == a.Wanted.Hash {
			a.RefusedHash, a.Reason = "", ""
		}
	}
	a.State = a.state(now)
}

func (a *Agent) state(now time.Time) State {
	switch {
	case a.Wanted.Hash == "":
		return None
	case a.RefusedHash == a.Wanted.Hash, a.Reported == a.Wanted.Hash && a.ReportResult == ResultFailed:
		return Refused
	case a.Reported != a.Wanted.Hash || a.Unsure || a.ReportResult != ResultApplied:
		return Waiting
	case !a.HealthKnown(now) || a.Healthy != nil && !*a.Healthy:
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

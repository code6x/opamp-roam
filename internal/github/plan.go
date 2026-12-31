// Package github shows the state of the agents as deployments of the followed repo.
package github

import (
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/text"
)

// The states of a deployment that are used.
const (
	queued     = "queued"
	inProgress = "in_progress"
	success    = "success"
	failure    = "failure"
	inactive   = "inactive"
)

// maxDescription is a limit of GitHub.
const maxDescription = 140

// record is what GitHub has for one agent.
type record struct {
	Config agents.Config `json:"config"`
	ID     int64         `json:"id"`    // the deployment, 0: not made yet
	State  string        `json:"state"` // its last status

	retryAt time.Time // after an error that is about this agent only
}

type step int

const (
	nothing step = iota
	forget       // the record is about an older config, and is finished
	create       // make the deployment
	post         // post a status
)

// next compares what is posted with what is true, and gives the next thing to do.
func next(rec record, a *agents.Agent, now time.Time) (do step, state, about string) {
	if rec.Config != a.Wanted {
		// A deployment that ended keeps its result: GitHub itself ends an old success.
		if rec.ID != 0 && (rec.State == "" || rec.State == queued || rec.State == inProgress) {
			return post, inactive, "a newer config took its place"
		}
		return forget, "", ""
	}
	if a.Wanted.Hash == "" {
		return nothing, "", ""
	}
	if rec.ID == 0 {
		return create, "", ""
	}
	state, about = truth(a, now)
	if state == rec.State {
		return nothing, "", ""
	}
	return post, state, about
}

func truth(a *agents.Agent, now time.Time) (state, about string) {
	switch a.State {
	case agents.Active:
		return success, "applied"
	case agents.Refused:
		return failure, text.Clean("refused: "+a.Reason, maxDescription)
	case agents.Applied:
		return inProgress, text.Clean("applied, but not healthy: "+a.Health, maxDescription)
	}
	if a.Offered == a.Wanted.Hash && a.Connected(now) {
		return inProgress, "sent to the agent"
	}
	return queued, "waiting for the agent"
}

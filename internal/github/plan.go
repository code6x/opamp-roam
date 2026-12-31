// Package github shows the state of the agents as deployments of the followed repo.
package github

import (
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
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
	// Unclear is set before a write, and stays when the answer does not come. Then GitHub is asked first.
	Unclear bool `json:"unclear"`

	retryAt time.Time // after an error that is about this agent only
}

type step int

const (
	nothing step = iota
	forget       // the record is about an older config or an agent of before, and is finished
	create       // make the deployment
	post         // post a status
)

// next compares what is posted with what is true, and gives the next thing to do. The agent is nil when
// it is not in the server config any more.
//
// What GitHub gets are fixed texts: what an agent writes can hold something private.
func next(rec record, a *agents.Agent, now time.Time) (do step, state, about string) {
	if a == nil {
		if rec.ID != 0 && rec.State != inactive {
			return post, inactive, "the agent is not in the server config any more"
		}
		return forget, "", ""
	}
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
	if a.State == agents.Applied && a.Incomplete && rec.State == success {
		return nothing, "", "" // it will be known soon
	}
	return post, state, about
}

func truth(a *agents.Agent, now time.Time) (state, about string) {
	switch a.State {
	case agents.Active:
		return success, "applied"
	case agents.Refused:
		return failure, "the agent refused the config: the reason is in the status of the server"
	case agents.Applied:
		return inProgress, "applied, but the agent is not healthy"
	}
	if a.Offered.Hash == a.Wanted.Hash && a.Connected(now) {
		return inProgress, "sent to the agent"
	}
	return queued, "waiting for the agent"
}

package github

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/statefile"
	"github.com/code6x/opamp-roam/internal/text"
)

const (
	postedFile = "github.json"
	// lookEvery finds an agent that went away: that is no change of its state.
	lookEvery  = 30 * time.Second
	agentPause = time.Hour
	firstPause = 10 * time.Second
	maxPause   = 10 * time.Minute
)

// posted is the state file.
type posted struct {
	Repository string             `json:"repository"`
	Agents     map[string]*record `json:"agents"`
}

// Sink keeps the deployments on GitHub equal to the state of the agents. Only Run talks to GitHub,
// one request at a time.
type Sink struct {
	client *client
	store  *agents.Store
	dir    string
	log    *slog.Logger
	posted posted

	between time.Duration // two writes
	pause   time.Duration // after the last error

	mu      sync.Mutex
	problem string
}

// New makes a sink that goes on from what was posted before a restart.
func New(repository, tokenFile, dir string, store *agents.Store, log *slog.Logger) *Sink {
	s := &Sink{client: newClient(repository, tokenFile), store: store, dir: dir, log: log, between: time.Second}
	if _, err := statefile.Load(dir, postedFile, &s.posted); err != nil {
		log.Error("what was posted to GitHub before is not known", "error", err)
	}
	if s.posted.Repository != repository || s.posted.Agents == nil {
		s.posted = posted{Repository: repository, Agents: map[string]*record{}}
	}
	return s
}

// Problem is the error of now, or empty.
func (s *Sink) Problem() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.problem
}

// Run works until the context ends.
func (s *Sink) Run(ctx context.Context) {
	changed := s.store.Watch()
	look := time.NewTicker(lookEvery)
	defer look.Stop()
	for {
		if err := s.catchUp(ctx); err != nil && ctx.Err() == nil {
			sleep(ctx, s.failed(err))
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-look.C:
		}
	}
}

// catchUp posts all that is missing. It stops at an error that is not about one agent only.
func (s *Sink) catchUp(ctx context.Context) error {
	for _, agent := range s.store.List() {
		rec := s.posted.Agents[agent.Name]
		if rec == nil {
			rec = &record{}
			s.posted.Agents[agent.Name] = rec
		}
		for more := true; more; {
			var err error
			if more, err = s.step(ctx, agent.Name, rec); err != nil {
				if err = s.onlyThisAgent(agent.Name, rec, err); err != nil {
					return err
				}
				break
			}
		}
	}
	return ctx.Err()
}

// step does one thing for an agent, and tells if there may be more.
func (s *Sink) step(ctx context.Context, name string, rec *record) (more bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	agent, _ := s.store.Get(name) // what is true now, not when the round began
	now := time.Now()
	do, state, about := next(*rec, &agent, now)
	if do == forget {
		*rec = record{Config: agent.Wanted}
		return true, nil
	}
	if do == nothing || now.Before(rec.retryAt) {
		return false, nil
	}
	if do == create {
		err = s.create(ctx, name, rec)
	} else if err = s.client.post(ctx, rec.ID, state, about); err == nil {
		rec.State = state
	}
	if err != nil {
		return false, err
	}
	s.worked()
	if err := statefile.Save(s.dir, postedFile, s.posted); err != nil {
		s.log.Error("what is posted to GitHub is not saved", "error", err)
	}
	sleep(ctx, s.between)
	return true, nil
}

func (s *Sink) create(ctx context.Context, name string, rec *record) error {
	id, state, err := s.client.find(ctx, name, rec.Config)
	if err == nil && id == 0 {
		id, err = s.client.create(ctx, name, rec.Config)
	}
	if err != nil {
		return err
	}
	rec.ID, rec.State = id, state
	return nil
}

// onlyThisAgent takes an error that must not stop the other agents. It returns all others.
func (s *Sink) onlyThisAgent(name string, rec *record, err error) error {
	var answer *apiError
	if !errors.As(err, &answer) {
		return err
	}
	switch {
	case answer.status == http.StatusNotFound && rec.ID != 0:
		// Somebody deleted the deployment: make a new one, but not at once.
		rec.ID, rec.State = 0, ""
		rec.retryAt = time.Now().Add(firstPause)
	case answer.status == http.StatusUnprocessableEntity || answer.status == http.StatusConflict:
		rec.retryAt = time.Now().Add(agentPause)
	default:
		return err
	}
	s.log.Error("GitHub refuses the deployment of the agent", "agent", name, "error", err)
	return nil
}

func (s *Sink) worked() {
	s.pause = 0
	s.setProblem("")
}

// failed gives the time to be quiet: as long as GitHub asks, or a time that grows.
func (s *Sink) failed(err error) time.Duration {
	s.pause = min(max(2*s.pause, firstPause), maxPause)
	wait := s.pause
	var answer *apiError
	if errors.As(err, &answer) {
		wait = max(wait, answer.wait)
		if answer.wait == 0 && (answer.status == http.StatusForbidden || answer.status == http.StatusTooManyRequests) {
			wait = max(wait, time.Minute) // the rule of GitHub for a limit without a time
		}
	}
	message := text.Clean(err.Error(), 500)
	if s.setProblem(message) != message {
		s.log.Error("GitHub does not get the state of the agents: trying again later", "error", message, "wait", wait)
	}
	return wait
}

func (s *Sink) setProblem(message string) (before string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, s.problem = s.problem, message
	if before != "" && message == "" {
		s.log.Info("GitHub gets the state of the agents again")
	}
	return before
}

func sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

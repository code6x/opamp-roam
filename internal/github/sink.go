package github

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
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

	first   string        // the agent that the next round begins with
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

// catchUp posts all that is missing. In a round each agent gets one write at most, so an agent that
// changes all the time cannot hold up the others. It stops at an error that is not about one agent only.
func (s *Sink) catchUp(ctx context.Context) error {
	for again := true; again; {
		again = false
		names := s.names()
		for i, name := range names {
			more, err := s.step(ctx, name)
			if err != nil {
				s.first = names[(i+1)%len(names)] // the error may come only with this one
				return err
			}
			if more {
				again = true
				s.worked()
				sleep(ctx, s.between)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.worked() // an error of before does not count when nothing is missing
	return nil
}

// names has the agents of now, and those of before that are still on GitHub.
func (s *Sink) names() []string {
	var names []string
	for _, agent := range s.store.List() {
		names = append(names, agent.Name)
		if s.posted.Agents[agent.Name] == nil {
			s.posted.Agents[agent.Name] = &record{}
		}
	}
	names = slices.AppendSeq(names, maps.Keys(s.posted.Agents))
	slices.Sort(names)
	names = slices.Compact(names)
	first, _ := slices.BinarySearch(names, s.first)
	return append(names[first:], names[:first]...)
}

// step does what is needed for an agent, until one write or until nothing is missing. An error that is
// about this agent only is kept in its record, and there may be more to do then.
func (s *Sink) step(ctx context.Context, name string) (more bool, err error) {
	rec := s.posted.Agents[name]
	for ctx.Err() == nil {
		if rec.Unclear {
			if time.Now().Before(rec.retryAt) {
				return false, nil
			}
			if err := s.look(ctx, name, rec); err != nil {
				return true, s.onlyThisAgent(name, rec, err)
			}
		}
		agent := s.agent(name) // what is true now, not when the round began
		now := time.Now()
		do, state, about := next(*rec, agent, now)
		switch {
		case do == forget && agent == nil:
			delete(s.posted.Agents, name)
			s.save()
			return false, nil
		case do == forget:
			*rec = record{Config: agent.Wanted}
			continue
		case do == nothing || now.Before(rec.retryAt):
			return false, nil
		case do == create:
			err = s.create(ctx, name, rec)
		default:
			err = s.write(rec, func() error { return s.client.post(ctx, rec.ID, state, about) })
			if err == nil {
				rec.State = state
			}
		}
		if err != nil {
			return true, s.onlyThisAgent(name, rec, err)
		}
		s.save()
		return true, nil
	}
	return false, ctx.Err()
}

func (s *Sink) agent(name string) *agents.Agent {
	for _, agent := range s.store.List() {
		if agent.Name == name {
			return &agent
		}
	}
	return nil
}

func (s *Sink) save() {
	if err := statefile.Save(s.dir, postedFile, s.posted); err != nil {
		s.log.Error("what is posted to GitHub is not saved", "error", err)
	}
}

// look reads what GitHub has, after a write without a clear answer.
func (s *Sink) look(ctx context.Context, name string, rec *record) (err error) {
	if rec.ID == 0 {
		rec.ID, rec.State, err = s.client.find(ctx, name, rec.Config)
	} else {
		rec.State, err = s.client.state(ctx, rec.ID)
	}
	if err == nil {
		rec.Unclear = false
	}
	return err
}

// write marks the record before a write. The mark goes away when GitHub says yes or no.
func (s *Sink) write(rec *record, do func() error) error {
	rec.Unclear = true
	s.save()
	err := do()
	rec.Unclear = !isAnswer(err)
	return err
}

// isAnswer is false when it is not known what GitHub did.
func isAnswer(err error) bool {
	var answer *apiError
	return err == nil || errors.As(err, &answer) && answer.status < 500
}

func (s *Sink) create(ctx context.Context, name string, rec *record) error {
	id, state, err := s.client.find(ctx, name, rec.Config)
	if err != nil {
		return err
	}
	if id == 0 {
		err = s.write(rec, func() error { id, err = s.client.create(ctx, name, rec.Config); return err })
		if err != nil {
			return err
		}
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
	gone := answer.status == http.StatusNotFound && rec.ID != 0
	refused := answer.status == http.StatusUnprocessableEntity || answer.status == http.StatusConflict
	if !gone && !refused {
		return err
	}
	agent := s.agent(name)
	switch {
	case agent == nil || rec.Config != agent.Wanted:
		// It is about a deployment of before: nothing depends on it any more.
		*rec = record{}
	case gone:
		// Somebody deleted the deployment: make a new one, but not at once.
		*rec = record{Config: rec.Config, retryAt: time.Now().Add(firstPause)}
	default:
		rec.retryAt = time.Now().Add(agentPause)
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

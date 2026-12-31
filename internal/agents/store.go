package agents

import (
	"context"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/statefile"
	"github.com/code6x/opamp-roam/internal/text"
)

const stateFile = "agents.json"

// Store has the state of all agents and the config that each one should have. No method waits for
// the network or the disk while it holds the lock.
type Store struct {
	Now func() time.Time // the clock, for tests

	dir    string
	source config.Origin
	log    *slog.Logger

	mu       sync.Mutex
	agents   map[string]*Agent
	configs  map[string]*render.Config // nil until a good revision is in use
	unsaved  bool                      // only the time of the last contact is not saved
	watchers []chan struct{}
}

// saved is the state file.
type saved struct {
	Source config.Origin     `json:"source"`
	Agents map[string]*Agent `json:"agents"`
}

// NewStore reads the state of before a restart. Only the agents of the server config are kept.
func NewStore(dir string, source config.Origin, names []string, log *slog.Logger) *Store {
	s := &Store{Now: time.Now, dir: dir, source: source, log: log, agents: map[string]*Agent{}}
	var last saved
	if _, err := statefile.Load(dir, stateFile, &last); err != nil {
		log.Error("the saved state cannot be read: starting without it", "error", err)
		last = saved{}
	}
	now := s.Now()
	for _, name := range names {
		agent := last.Agents[name]
		if agent == nil {
			agent = &Agent{State: None}
		}
		agent.Name = name
		if last.Source != source {
			agent.forgetRevisions()
		}
		if agent.Missing.After(now) {
			agent.Missing = now // the clock was wrong
		}
		s.agents[name] = agent
	}
	return s
}

// Watch gives a channel that gets a signal after a change.
func (s *Store) Watch() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan struct{}, 1)
	s.watchers = append(s.watchers, ch)
	return ch
}

func (s *Store) notify() {
	for _, ch := range s.watchers {
		select {
		case ch <- struct{}{}:
		default: // it has a signal already
		}
	}
}

// Publish puts the configs of a revision in use.
func (s *Store) Publish(revision string, configs map[string]*render.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs = configs
	for _, name := range slices.Sorted(maps.Keys(s.agents)) {
		if config := configs[name]; config != nil {
			next := Config{Hash: config.Hash, Revision: revision}
			if next.Hash == "" {
				next = Config{}
			}
			s.change(name, func(a *Agent) { a.want(next) })
		}
	}
}

// Update changes one agent, and returns a copy of it.
func (s *Store) Update(name string, change func(a *Agent)) Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.change(name, change)
	return s.agents[name].copy()
}

// Offer returns the wanted config when it is due, and keeps that it was sent now. It is one step, so a new
// revision cannot come in between.
func (s *Store) Offer(name string, due func(a *Agent) bool) *render.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	config := s.configs[name]
	if config == nil || config.Hash == "" || !due(s.agents[name]) {
		return nil // no good revision yet, no file for this agent, or not now
	}
	s.change(name, func(a *Agent) { a.SetOffered(s.Now()) })
	return config
}

// Get gives a copy of one agent, or nil when it is not in the server config.
func (s *Store) Get(name string) *Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agents[name] == nil {
		return nil
	}
	agent := s.look(name)
	return &agent
}

// look gives a copy. The time alone can change the state: an agent that went away tells nothing.
func (s *Store) look(name string) Agent {
	if a := s.agents[name]; a.State != a.state(s.Now()) {
		s.change(name, func(*Agent) {})
	}
	return s.agents[name].copy()
}

func (s *Store) change(name string, change func(a *Agent)) {
	agent := s.agents[name]
	before := agent.copy()
	change(agent)
	agent.settle(s.Now())
	if agent.State != before.State {
		s.logState(before.State, agent)
	}
	if same(before, agent.copy()) {
		s.unsaved = true
		return
	}
	s.notify()
}

// same leaves out the time of the last contact: that alone is not written at once.
func same(a, b Agent) bool {
	a.LastContact = b.LastContact
	return reflect.DeepEqual(a, b)
}

func (s *Store) logState(before State, a *Agent) {
	level := slog.LevelInfo
	if a.State == Refused {
		level = slog.LevelWarn
	}
	args := []any{"agent", a.Name, "state", a.State, "before", before, "revision", text.Short(a.Wanted.Revision)}
	if a.State == Refused || a.State == Applied {
		args = append(args, "reason", "see opamp-roam status") // the text of an agent can hold something private
	}
	s.log.Log(context.Background(), level, "agent state", args...)
}

func (a *Agent) copy() Agent {
	c := *a
	c.Known = slices.Clone(a.Known)
	return c
}

// List gives a copy of all agents, sorted by name.
func (s *Store) List() []Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]Agent, 0, len(s.agents))
	for _, name := range slices.Sorted(maps.Keys(s.agents)) {
		list = append(list, s.look(name))
	}
	return list
}

// Run saves the state after a change, and once more at the end.
func (s *Store) Run(ctx context.Context) {
	changed := s.Watch()
	s.save() // a change may have come before the watch
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	for {
		select {
		case <-ctx.Done():
			s.save()
			return
		case <-changed:
			s.save()
			// Many agents may change at the same time, after a commit for example.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		case <-minute.C:
			s.List() // writes the changes of a state that came with the time to the log
			s.saveContacts()
		}
	}
}

func (s *Store) saveContacts() {
	s.mu.Lock()
	unsaved := s.unsaved
	s.mu.Unlock()
	if unsaved {
		s.save()
	}
}

func (s *Store) save() {
	s.mu.Lock()
	s.unsaved = false
	s.mu.Unlock()
	list := s.List()
	all := make(map[string]*Agent, len(list))
	for i := range list {
		all[list[i].Name] = &list[i]
	}
	if err := statefile.Save(s.dir, stateFile, saved{s.source, all}); err != nil {
		s.log.Error("the state of the agents is not saved", "error", err)
		s.mu.Lock()
		s.unsaved = true
		s.mu.Unlock()
	}
}

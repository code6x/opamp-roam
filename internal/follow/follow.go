// Package follow looks for new revisions, and puts the good ones in use.
package follow

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/source"
	"github.com/code6x/opamp-roam/internal/statefile"
	"github.com/code6x/opamp-roam/internal/text"
)

const (
	savedFile = "last-good.json"
	maxDelay  = 10 * time.Minute
	// firstTry is how long agents wait after a start for the newest revision, before the saved one is used.
	firstTry = 30 * time.Second
	maxError = 4000
)

// Status tells how the source is doing.
type Status struct {
	Revision        string    `json:"revision"`         // in use
	RefusedRevision string    `json:"refused_revision"` // the newest one, when it is not good
	RefusedReason   string    `json:"refused_reason"`
	SourceError     string    `json:"source_error"`   // why the source cannot be read now
	SourceContact   time.Time `json:"source_contact"` // when it was read last
}

// Follower keeps the last good revision in use.
type Follower struct {
	cfg *config.Config
	src source.Source
	use func(revision string, configs map[string]*render.Config)
	log *slog.Logger

	render func(*config.Config, map[string][]byte) (map[string]*render.Config, error) // a test can change it
	marks  marks

	seen     string // the newest revision, good or bad
	failures int    // of the source, one after the other

	mu     sync.Mutex
	status Status
}

// New makes a follower. It calls use for each good revision.
func New(cfg *config.Config, src source.Source, log *slog.Logger, use func(string, map[string]*render.Config)) *Follower {
	return &Follower{cfg: cfg, src: src, log: log, use: use, render: render.Render, marks: marks{dir: cfg.StateDir}}
}

// Status returns a copy.
func (f *Follower) Status() Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *Follower) set(change func(s *Status)) (before Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	before = f.status
	change(&f.status)
	return before
}

// Run works until the context ends.
func (f *Follower) Run(ctx context.Context) {
	if err := f.marks.load(); err != nil {
		f.log.Error("it is not known if a revision ended the server", "error", err)
	}
	// The saved revision may be old: an agent must not get it when a newer one is some seconds away.
	f.poll(ctx, firstTry)
	if f.Status().Revision == "" && ctx.Err() == nil {
		f.useSaved(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.delay()):
			f.poll(ctx, 0)
		}
	}
}

// delay doubles with each failure of the source.
func (f *Follower) delay() time.Duration {
	delay := f.cfg.Source.Poll
	for range f.failures - 1 {
		if delay *= 2; delay >= maxDelay {
			return max(maxDelay, f.cfg.Source.Poll)
		}
	}
	return delay
}

// poll looks for a new revision, for at most limit. 0 is no limit.
func (f *Follower) poll(ctx context.Context, limit time.Duration) {
	fetching, cancel := context.WithCancel(ctx)
	if limit > 0 {
		fetching, cancel = context.WithTimeout(ctx, limit)
	}
	defer cancel()
	snap, err := f.src.Fetch(fetching, f.seen)
	var bad *source.BadRevisionError
	switch {
	case errors.As(err, &bad):
		f.sourceWorks()
		f.refuse(bad.Revision, bad.Err)
	case err != nil:
		if ctx.Err() != nil {
			return // the server stops
		}
		f.sourceFails(err)
	case snap == nil:
		f.sourceWorks()
	default:
		f.sourceWorks()
		f.try(ctx, snap)
	}
}

func (f *Follower) sourceWorks() {
	f.failures = 0
	before := f.set(func(s *Status) { s.SourceError, s.SourceContact = "", time.Now() })
	if before.SourceError != "" {
		f.log.Info("the source works again")
	}
}

func (f *Follower) sourceFails(err error) {
	f.failures++
	message := text.Clean(err.Error(), maxError)
	before := f.set(func(s *Status) { s.SourceError = message })
	if before.SourceError != message {
		f.log.Error("the source cannot be read", "error", message)
	}
}

func (f *Follower) refuse(revision string, err error) {
	f.seen = revision
	message := text.Cut(err.Error(), maxError)
	before := f.set(func(s *Status) { s.RefusedRevision, s.RefusedReason = revision, message })
	if before.RefusedRevision != revision || before.RefusedReason != message {
		f.log.Error("the new revision is not used", "revision", text.Short(revision), "in_use", text.Short(before.Revision), "error", message)
	}
}

// try uses a revision when all of it is good.
func (f *Follower) try(ctx context.Context, snap *source.Snapshot) {
	if f.marks.ends(snap.Revision) {
		f.refuse(snap.Revision, errEnded)
		return
	}
	f.marks.forget()
	end, err := f.marks.begin(ctx, snap.Revision)
	if err != nil {
		f.sourceFails(err)
		return
	}
	configs, err := f.render(f.cfg, snap.Files)
	f.unmark(end)
	if err != nil {
		f.refuse(snap.Revision, err)
		return
	}
	// Saved first: else a restart could give agents an older config than the one they have.
	if err := statefile.Save(f.cfg.StateDir, savedFile, saved{originOf(f.cfg.Source), *snap}); err != nil {
		f.sourceFails(err)
		return
	}
	f.seen = snap.Revision
	before := f.set(func(s *Status) {
		s.Revision, s.RefusedRevision, s.RefusedReason = snap.Revision, "", ""
	})
	if before.Revision != snap.Revision {
		f.log.Info("new revision in use", "revision", text.Short(snap.Revision), "before", text.Short(before.Revision))
	}
	f.use(snap.Revision, configs)
}

var errEnded = errors.New("the server ended while it checked this revision, so it is not tried again. " +
	"Push a new one, or remove " + triedFile + " in state_dir and start the server again")

func (f *Follower) unmark(end func() error) {
	if err := end(); err != nil {
		f.log.Error("the mark of the revision stays: it will be refused after a restart", "error", err)
	}
}

// saved is the file with the last good revision.
type saved struct {
	Source origin `json:"source"`
	source.Snapshot
}

// origin is where a revision comes from. It has no login.
type origin struct {
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch,omitempty"`
	Dir    string `json:"dir,omitempty"`
	Folder string `json:"folder,omitempty"`
}

func originOf(cfg config.Source) origin {
	if cfg.Git == nil {
		return origin{Folder: cfg.Folder}
	}
	from := origin{Branch: cfg.Git.Branch, Dir: cfg.Git.Dir}
	if u, err := url.Parse(cfg.Git.URL); err == nil {
		u.User = nil
		from.URL = u.String()
	}
	return from
}

// useSaved checks the last good revision with the server config of now.
func (f *Follower) useSaved(ctx context.Context) {
	var last saved
	found, err := statefile.Load(f.cfg.StateDir, savedFile, &last)
	if err != nil {
		f.log.Error("the last good revision cannot be read", "error", err)
		return
	}
	if !found {
		return
	}
	revision := text.Short(last.Revision)
	if last.Source != originOf(f.cfg.Source) {
		f.log.Warn("the last good revision is from another source: nothing is offered until a new one comes", "revision", revision)
		return
	}
	if f.marks.ends(last.Revision) {
		f.log.Error("the last good revision is not used", "revision", revision, "error", errEnded)
		return
	}
	if end, err := f.marks.begin(ctx, last.Revision); err != nil {
		f.log.Error("the last good revision is used without a mark", "error", err) // better than no config
	} else {
		defer f.unmark(end)
	}
	configs, err := f.render(f.cfg, last.Files)
	if err != nil {
		f.log.Error("the last good revision does not pass the server config of now: nothing is offered until a good one comes",
			"revision", revision, "error", text.Cut(err.Error(), maxError))
		return
	}
	f.set(func(s *Status) { s.Revision = last.Revision })
	f.log.Info("the last good revision is in use", "revision", revision)
	f.use(last.Revision, configs)
}

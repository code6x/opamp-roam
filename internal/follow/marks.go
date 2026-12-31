package follow

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/code6x/opamp-roam/internal/statefile"
)

const triedFile = "trying.json"

// marks keeps in a file which revision is rendered now. What is there after a start was rendered when
// the program ended, for example because it needed too much memory. A second try would end the program
// again, and again after the next start.
type marks struct {
	dir string

	mu    sync.Mutex
	ended []string // the revisions that the program ended with
}

// triedState is the content of the file.
type triedState struct {
	Revisions []string `json:"revisions"`
}

func (m *marks) load() error {
	var state triedState
	_, err := statefile.Load(m.dir, triedFile, &state)
	m.ended = state.Revisions
	return err
}

// ends tells if the program ended while it rendered this revision.
func (m *marks) ends(revision string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.ended, revision)
}

// forget takes the marks from before away: a new revision is there.
func (m *marks) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ended = nil
}

// begin marks a revision until end is called. When the server is told to stop, the mark goes away at
// once: if the program is killed then, the revision is not the reason.
func (m *marks) begin(ctx context.Context, revision string) (end func() error, err error) {
	if err := m.set(revision); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = m.set("") })
	return func() error {
		stop()
		return m.set("")
	}, nil
}

// set writes the file. now is the revision that is rendered now, if any.
func (m *marks) set(now string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	revisions := slices.Clone(m.ended)
	if now != "" {
		revisions = append(revisions, now)
	}
	if len(revisions) > 0 {
		return statefile.Save(m.dir, triedFile, triedState{revisions})
	}
	err := os.Remove(filepath.Join(m.dir, triedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

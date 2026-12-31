// Package source reads the followed folder, from git or from the disk.
package source

import (
	"context"
	"fmt"
	"io/fs"
	"regexp"
)

// Limits for what a revision may hold. They are low because a parsed file needs much more memory.
const (
	maxFile  = 256 << 10
	maxTotal = 4 << 20
	maxFiles = 10000
)

// Snapshot is the followed folder at one revision. Nobody may change it.
type Snapshot struct {
	Revision string            `json:"revision"`
	Files    map[string][]byte `json:"files"` // path in the followed folder → content
}

// Source gives the newest revision.
type Source interface {
	// Fetch returns nil when the newest revision is the one that was seen before.
	Fetch(ctx context.Context, seen string) (*Snapshot, error)
}

// BadRevisionError says that the source works, but this revision cannot be used.
type BadRevisionError struct {
	Revision string
	Err      error
}

func (e *BadRevisionError) Error() string { return e.Err.Error() }
func (e *BadRevisionError) Unwrap() error { return e.Err }

// Only plain names: nothing here needs more, and a name goes into logs.
var pathPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*(/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`)

// budget checks each file before it is read.
type budget struct {
	files int
	bytes int64
}

func (b *budget) add(path string, mode fs.FileMode, size int64) error {
	b.files++
	b.bytes += size
	switch {
	case !pathPattern.MatchString(path) || len(path) > 500:
		return fmt.Errorf("%.200q: a name may have only letters, digits and _ . -, and not start with . or -", path)
	case mode&fs.ModeSymlink != 0:
		return fmt.Errorf("%q is a symlink", path)
	case !mode.IsRegular():
		return fmt.Errorf("%q is not a file", path)
	case size > maxFile:
		return fmt.Errorf("%q is over the limit of %d bytes", path, maxFile)
	case b.files > maxFiles:
		return fmt.Errorf("more than %d files", maxFiles)
	case b.bytes > maxTotal:
		return fmt.Errorf("all files together are over the limit of %d bytes", maxTotal)
	}
	return nil
}

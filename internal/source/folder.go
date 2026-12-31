package source

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"time"
)

// Folder follows a folder on the disk.
type Folder struct {
	dir   string
	pause time.Duration // between the two reads
}

// NewFolder makes a source for a folder.
func NewFolder(dir string) *Folder {
	return &Folder{dir: dir, pause: time.Second}
}

// Fetch reads the folder twice: somebody may be writing to it now.
func (f *Folder) Fetch(ctx context.Context, seen string) (*Snapshot, error) {
	first, err := ReadFolder(f.dir)
	if err != nil {
		return nil, err
	}
	if first.Revision == seen {
		return nil, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(f.pause):
	}
	second, err := ReadFolder(f.dir)
	if err != nil {
		return nil, err
	}
	if first.Revision != second.Revision {
		return nil, errors.New("the folder is changing")
	}
	return second, nil
}

// ReadFolder reads a folder once.
func ReadFolder(dir string) (*Snapshot, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("the followed folder: %w", err)
	}
	defer root.Close()
	files := map[string][]byte{}
	var limit budget
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := limit.add(path, info.Mode(), info.Size()); err != nil {
			return &BadRevisionError{Err: err}
		}
		files[path], err = readFile(root, path)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("the followed folder: %w", err)
	}
	return &Snapshot{Revision: folderRevision(files), Files: files}, nil
}

func readFile(root *os.Root, path string) ([]byte, error) {
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFile+1))
	if err == nil && len(data) > maxFile {
		err = fmt.Errorf("%q grew while it was read", path)
	}
	return data, err
}

func folderRevision(files map[string][]byte) string {
	h := sha256.New()
	part := func(data []byte) {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(data))))
		h.Write(data)
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		part([]byte(path))
		part(files[path])
	}
	return hex.EncodeToString(h.Sum(nil))
}

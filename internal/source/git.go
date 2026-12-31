package source

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
)

const (
	fetchTimeout = 2 * time.Minute
	readTimeout  = 30 * time.Second
	headRef      = "refs/opamp-roam/head"
	// maxCache is how big the cache may be, and how much one fetch may bring.
	maxCache = 64 << 20
	// watchEvery is how often the size is looked at during a fetch.
	watchEvery = 200 * time.Millisecond
)

var errTooMuch = errors.New("the fetch brings too much")

// Git follows a branch. The bare repo on the disk is only a cache: it is made again after an error.
type Git struct {
	cfg      config.Git
	repo     string
	maxCache int64
}

// NewGit makes a source for a git repo that keeps its cache in stateDir.
func NewGit(cfg config.Git, stateDir string) *Git {
	return &Git{cfg: cfg, repo: filepath.Join(stateDir, "repo.git"), maxCache: maxCache}
}

// Fetch gets the branch, and reads its files when the commit is a new one.
func (g *Git) Fetch(ctx context.Context, seen string) (*Snapshot, error) {
	snap, err := g.fetch(ctx, seen)
	var bad *BadRevisionError
	if err != nil && !errors.As(err, &bad) && ctx.Err() == nil {
		// A broken cache would fail forever.
		err = errors.Join(err, os.RemoveAll(g.repo))
	}
	return snap, err
}

func (g *Git) fetch(ctx context.Context, seen string) (*Snapshot, error) {
	if dirSize(g.repo) > g.maxCache {
		// The objects of old commits stay for weeks.
		if err := os.RemoveAll(g.repo); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(g.repo, "HEAD")); err != nil {
		if _, err := g.git(ctx, readTimeout, nil, "init", "--quiet", "--bare", "--template="); err != nil {
			return nil, err
		}
	}
	if err := g.download(ctx); err != nil {
		return nil, err
	}
	out, err := g.git(ctx, readTimeout, nil, "rev-parse", "--verify", "--quiet", headRef+"^{commit}")
	if err != nil {
		return nil, err
	}
	commit := strings.TrimSpace(string(out))
	if commit == seen {
		return nil, nil
	}
	return g.read(ctx, commit)
}

// download brings the branch into the cache. It stops when that needs too much space on the disk.
func (g *Git) download(ctx context.Context) error {
	limit := dirSize(g.repo) + g.maxCache
	watched, stop := context.WithCancelCause(ctx)
	var watcher sync.WaitGroup
	watcher.Go(func() {
		for {
			select {
			case <-watched.Done():
				return
			case <-time.After(watchEvery):
			}
			if dirSize(g.repo) > limit {
				stop(errTooMuch)
			}
		}
	})
	// The + makes a branch that was pushed with force work.
	refspec := "+refs/heads/" + g.cfg.Branch + ":" + headRef
	_, err := g.git(watched, fetchTimeout, nil, "fetch", "--quiet", "--depth=1", "--no-tags",
		"--no-recurse-submodules", "--no-write-fetch-head", "--", g.cfg.URL, refspec)
	tooMuch := errors.Is(context.Cause(watched), errTooMuch) || dirSize(g.repo) > limit
	stop(nil)
	watcher.Wait()
	if tooMuch {
		return fmt.Errorf("%w: the limit is %d bytes", errTooMuch, g.maxCache)
	}
	return err
}

// dirSize adds up the files. Git may take files away meanwhile, so errors do not count. A new file has two names for
// a moment, as git links it to its place: each name counts for its part.
func dirSize(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // see above
		}
		if info, err := entry.Info(); err == nil {
			names := int64(1)
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				names = max(int64(stat.Nlink), 1) //nolint:gosec // a small number
			}
			size += info.Size() / names
		}
		return nil
	})
	return size
}

type treeEntry struct {
	path   string
	object string
	size   int64
}

func (g *Git) read(ctx context.Context, commit string) (*Snapshot, error) {
	if g.cfg.Dir != "" {
		// Only with success and no output it is sure that the folder is not there.
		found, err := g.git(ctx, readTimeout, nil, "ls-tree", "-d", "-z", "--full-tree", commit, "--", g.cfg.Dir)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(string(found), "040000 tree ") {
			return nil, &BadRevisionError{commit, fmt.Errorf("there is no folder %q in the repo", g.cfg.Dir)}
		}
	}
	out, err := g.git(ctx, readTimeout, nil, "ls-tree", "-r", "-z", "-l", "--full-tree", commit+":"+g.cfg.Dir)
	if errors.Is(err, errOutput) {
		return nil, &BadRevisionError{commit, fmt.Errorf("more than %d files", maxFiles)}
	}
	if err != nil {
		return nil, err
	}
	entries, err := parseTree(out)
	if err != nil {
		return nil, &BadRevisionError{commit, err}
	}
	files, err := g.readObjects(ctx, entries)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Revision: commit, Files: files}, nil
}

// parseTree reads the lines of ls-tree: MODE SP TYPE SP OBJECT SP SIZE TAB PATH NUL.
func parseTree(out []byte) ([]treeEntry, error) {
	var entries []treeEntry
	var limit budget
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if line == "" {
			continue
		}
		meta, path, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return nil, errors.New("git ls-tree gave a line that is not known")
		}
		size, _ := strconv.ParseInt(fields[3], 10, 64) // a submodule has "-"
		if err := limit.add(path, treeMode(fields[0]), size); err != nil {
			return nil, err
		}
		entries = append(entries, treeEntry{path: path, object: fields[2], size: size})
	}
	return entries, nil
}

func treeMode(mode string) fs.FileMode {
	switch mode {
	case "100644", "100755":
		return 0
	case "120000":
		return fs.ModeSymlink
	}
	return fs.ModeIrregular // a submodule
}

func (g *Git) readObjects(ctx context.Context, entries []treeEntry) (map[string][]byte, error) {
	var ask bytes.Buffer
	for _, entry := range entries {
		fmt.Fprintln(&ask, entry.object)
	}
	out, err := g.git(ctx, readTimeout, &ask, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(entries))
	answer := bufio.NewReader(bytes.NewReader(out))
	for _, entry := range entries {
		head, err := answer.ReadString('\n')
		if err != nil || head != fmt.Sprintf("%s blob %d\n", entry.object, entry.size) {
			return nil, fmt.Errorf("git cat-file did not give %q", entry.path)
		}
		body := make([]byte, entry.size+1) // with the line end that git adds
		if _, err := io.ReadFull(answer, body); err != nil {
			return nil, fmt.Errorf("git cat-file did not give %q: %w", entry.path, err)
		}
		files[entry.path] = body[:entry.size:entry.size]
	}
	return files, nil
}

// scheme is safe to take from the URL: the server config was checked.
func (g *Git) scheme() string {
	u, err := url.Parse(g.cfg.URL)
	if err != nil {
		return ""
	}
	return u.Scheme
}

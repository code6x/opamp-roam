package opamp

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/code6x/opamp-roam/internal/secret"
)

const minToken = 20

// Tokens knows the token of each agent. It keeps only their hashes.
type Tokens struct {
	dir   string
	names []string // sorted
	log   *slog.Logger

	mu     sync.RWMutex
	hashes map[string][sha256.Size]byte
	faults map[string]string // name → what is wrong, to log it once
}

// NewTokens reads the token files of the agents.
func NewTokens(dir string, names []string, log *slog.Logger) *Tokens {
	t := &Tokens{dir: dir, names: slices.Sorted(slices.Values(names)), log: log}
	t.Reload()
	return t
}

// Reload reads the files again. It returns the agents whose token is another one now, or is gone.
func (t *Tokens) Reload() []string {
	hashes := map[string][sha256.Size]byte{}
	owner := map[[sha256.Size]byte]string{}
	faults := map[string]string{}
	for _, name := range t.names {
		token, err := readToken(filepath.Join(t.dir, name))
		if err != nil {
			faults[name] = err.Error()
			continue
		}
		hash := sha256.Sum256([]byte(token))
		if other, twice := owner[hash]; twice {
			faults[name] = fmt.Sprintf("the agent %s has the same token", other)
			faults[other] = fmt.Sprintf("the agent %s has the same token", name)
			delete(hashes, other)
			continue
		}
		owner[hash] = name
		hashes[name] = hash
	}
	return t.replace(hashes, faults)
}

func (t *Tokens) replace(hashes map[string][sha256.Size]byte, faults map[string]string) (changed []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range t.names {
		if fault := faults[name]; fault != t.faults[name] {
			if fault == "" {
				t.log.Info("the token of the agent is good now", "agent", name)
			} else {
				t.log.Error("the agent cannot log in", "agent", name, "error", fault)
			}
		}
		if before, ok := t.hashes[name]; ok && before != hashes[name] {
			changed = append(changed, name)
		}
	}
	t.hashes, t.faults = hashes, faults
	return changed
}

func readToken(file string) (string, error) {
	token, err := secret.Read(file)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("it has no token file")
	}
	if err == nil && len(token) < minToken {
		return "", fmt.Errorf("the token has less than %d characters", minToken)
	}
	return token, err
}

// Login finds the agent of a request. The time does not depend on how much of a token is right.
func (t *Tokens) Login(r *http.Request) (string, bool) {
	user, password, basic := r.BasicAuth()
	if !basic {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") {
			return "", false
		}
		password = strings.TrimSpace(token)
	}
	given := sha256.Sum256([]byte(password))
	t.mu.RLock()
	defer t.mu.RUnlock()
	found := ""
	for _, name := range t.names {
		hash, ok := t.hashes[name]
		right := subtle.ConstantTimeCompare(given[:], hash[:]) == 1
		if ok && right && (!basic || user == name) {
			found = name
		}
	}
	return found, found != ""
}

// Knows tells if there is an agent with this name.
func (t *Tokens) Knows(name string) bool { return slices.Contains(t.names, name) }

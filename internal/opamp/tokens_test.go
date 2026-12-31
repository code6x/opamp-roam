package opamp

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	tokenA = "token-of-a-0123456789"
	tokenB = "token-of-b-0123456789"
)

func writeToken(t *testing.T, dir, name, token string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func testTokens(t *testing.T) (*Tokens, string, *bytes.Buffer) {
	dir := t.TempDir()
	writeToken(t, dir, "a", tokenA+"\n")
	writeToken(t, dir, "b", tokenB)
	var log bytes.Buffer
	return NewTokens(dir, []string{"b", "a"}, slog.New(slog.NewTextHandler(&log, nil))), dir, &log
}

func login(tokens *Tokens, header string) string {
	r := &http.Request{Header: http.Header{}}
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	name, ok := tokens.Login(r)
	if ok != (name != "") {
		return "not consistent"
	}
	return name
}

func basic(user, password string) string {
	r := &http.Request{Header: http.Header{}}
	r.SetBasicAuth(user, password)
	return r.Header.Get("Authorization")
}

func TestLogin(t *testing.T) {
	tokens, dir, _ := testTokens(t)
	tokens.names = append(tokens.names, "c") // an agent without a token
	writeToken(t, dir, "x", "token-of-x-0123456789")
	for _, tt := range []struct{ name, header, want string }{
		{"basic", basic("a", tokenA), "a"},
		{"bearer", "Bearer " + tokenB, "b"},
		{"bearer in small letters", "bearer " + tokenB, "b"},
		{"token of another agent", basic("a", tokenB), ""},
		{"wrong token", basic("a", "wrong"), ""},
		{"no token", basic("a", ""), ""},
		{"no name", basic("", tokenA), ""},
		{"unknown agent", basic("x", "token-of-x-0123456789"), ""},
		{"unknown bearer", "Bearer token-of-x-0123456789", ""},
		{"agent without a token", basic("c", ""), ""},
		{"empty bearer", "Bearer ", ""},
		{"zero hash", "Bearer " + string(make([]byte, 32)), ""},
		{"nothing", "", ""},
		{"other scheme", "Digest " + tokenA, ""},
		{"token alone", tokenA, ""},
		{"broken basic", "Basic !!!", ""},
	} {
		if got := login(tokens, tt.header); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestTokensAreReadAgain(t *testing.T) {
	tokens, dir, log := testTokens(t)
	if changed := tokens.Reload(); len(changed) != 0 {
		t.Errorf("nothing changed, but got %v", changed)
	}
	writeToken(t, dir, "a", "new-"+tokenA)
	os.Remove(filepath.Join(dir, "b"))
	if changed := tokens.Reload(); !slices.Equal(changed, []string{"a", "b"}) {
		t.Errorf("changed: %v", changed)
	}
	if login(tokens, "Bearer "+tokenA) != "" || login(tokens, "Bearer new-"+tokenA) != "a" || login(tokens, "Bearer "+tokenB) != "" {
		t.Error("the old tokens must not work, and the new one must")
	}
	tokens.Reload()
	if lines := strings.Count(log.String(), "\n"); lines != 1 {
		t.Errorf("a fault must be logged once:\n%s", log)
	}
	writeToken(t, dir, "b", tokenB)
	if changed := tokens.Reload(); len(changed) != 0 || login(tokens, "Bearer "+tokenB) != "b" {
		t.Errorf("a token that comes back: changed %v", changed)
	}
}

func TestBadTokens(t *testing.T) {
	for name, tt := range map[string]struct{ a, b, want string }{
		"short":           {"SECRET-123456789012", tokenB, "less than 20"},
		"empty":           {"\n", tokenB, "is empty"},
		"the same":        {tokenB + "\n", tokenB, "the agent b has the same token"},
		"space":           {"SECRET 0123456789012345", tokenB, "has a space"},
		"two lines":       {"SECRET-0123456789012345\nSECRET", tokenB, "has a space"},
		"other alphabet":  {"SECRET-ключ-0123456789012345", tokenB, "not ASCII"},
		"much too long":   {strings.Repeat("SECRET", 1000), tokenB, "too big"},
		"not a file at a": {"", tokenB, ""},
	} {
		t.Run(name, func(t *testing.T) {
			tokens, dir, log := testTokens(t)
			writeToken(t, dir, "a", tt.a)
			if name == "not a file at a" {
				os.Remove(filepath.Join(dir, "a"))
				_ = os.Mkdir(filepath.Join(dir, "a"), 0o700)
			}
			tokens.Reload()
			if !strings.Contains(log.String(), tt.want) || !strings.Contains(log.String(), "agent=a") {
				t.Errorf("log %s, want %q", log, tt.want)
			}
			if strings.Contains(log.String(), "SECRET") || strings.Contains(log.String(), tokenB) {
				t.Errorf("the log has a token: %s", log)
			}
			if got := login(tokens, basic("a", strings.TrimSpace(tt.a))); got != "" {
				t.Errorf("the token must not work: %q", got)
			}
			if got := login(tokens, basic("b", tokenB)); (got == "b") != (name != "the same") {
				t.Errorf("login of b: %q", got)
			}
		})
	}
}

func TestThreeAgentsWithTheSameToken(t *testing.T) {
	dir := t.TempDir()
	names := []string{"a", "b", "c"}
	for _, name := range names {
		writeToken(t, dir, name, tokenA)
	}
	var log bytes.Buffer
	tokens := NewTokens(dir, names, slog.New(slog.NewTextHandler(&log, nil)))
	if got := login(tokens, "Bearer "+tokenA); got != "" || strings.Count(log.String(), "cannot log in") != 3 {
		t.Errorf("login %q, log:\n%s", got, &log)
	}
}

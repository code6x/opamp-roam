package source

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/code6x/opamp-roam/internal/secret"
	"github.com/code6x/opamp-roam/internal/text"
)

// maxOutput is a little more than all files together may have.
const maxOutput = maxTotal + 4<<20

// CheckGit makes sure that git is there and is new enough: before 2.32 it does not know
// GIT_CONFIG_GLOBAL, and would read the config of the user.
func CheckGit(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "git", "version").Output()
	if err != nil {
		return fmt.Errorf("the git program does not run: %w", err)
	}
	return checkGitVersion(string(out))
}

var versionPattern = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

func checkGitVersion(out string) error {
	match := versionPattern.FindStringSubmatch(out)
	if match == nil {
		return fmt.Errorf("the version of git is not known: %s", text.Clean(out, 100))
	}
	major, _ := strconv.Atoi(match[1])
	minor, _ := strconv.Atoi(match[2])
	if major < 2 || major == 2 && minor < 32 {
		return fmt.Errorf("git %d.%d is too old: 2.32 or newer is needed", major, minor)
	}
	return nil
}

// git runs one git command on the bare repo.
func (g *Git) git(ctx context.Context, timeout time.Duration, stdin io.Reader, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	token, err := g.token()
	if err != nil {
		return nil, err
	}
	stdout, stderr := &limited{max: maxOutput}, &limited{max: 16 << 10, drop: true}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = g.env(token)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	// The signal goes to the whole group: else git-remote-https or ssh would stay behind. A git that
	// does not listen is killed after WaitDelay.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Run()
	if err == nil {
		return stdout.buf.Bytes(), nil
	}
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case stdout.full:
		err = errOutput
	}
	return nil, fmt.Errorf("git %s: %w: %s", args[0], err, text.Clean(redact(stderr.buf.String(), token), 500))
}

func (g *Git) token() (string, error) {
	if g.cfg.TokenFile == "" {
		return "", nil
	}
	token, err := secret.Read(g.cfg.TokenFile)
	if err != nil {
		return "", fmt.Errorf("the token for git: %w", err)
	}
	return token, nil
}

// env is all that git gets from outside. The config goes in here too, so no config file counts.
func (g *Git) env(token string) []string {
	env := []string{
		"LC_ALL=C",
		"HOME=/nonexistent", // no .netrc
		"GIT_DIR=" + g.repo,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=" + g.scheme(),
	}
	for _, name := range []string{"PATH", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "GIT_SSL_CAINFO"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	if g.cfg.KeyFile != "" {
		env = append(env, "GIT_SSH_VARIANT=ssh", "GIT_SSH_COMMAND="+sshCommand(g.cfg.KeyFile, g.cfg.KnownHostsFile))
	}
	settings := [][2]string{
		{"core.hooksPath", "/dev/null"},
		{"http.followRedirects", "false"},
		{"http.lowSpeedLimit", "1000"},
		{"http.lowSpeedTime", "30"},
		{"init.defaultBranch", "main"},
		// A small pack can hold huge files. So what comes in goes to the disk at once and is not kept in
		// memory, and files that are stored as a difference are put together one after the other.
		{"fetch.unpackLimit", "1"},
		{"core.bigFileThreshold", "1m"},
		{"pack.threads", "1"},
		// The clean-up after a fetch must not go on in the background.
		{"gc.autoDetach", "false"},
		{"maintenance.autoDetach", "false"},
	}
	if token != "" {
		settings = append(settings, [2]string{"http." + g.cfg.URL + ".extraHeader", "Authorization: Basic " + basicLogin(token)})
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(settings)))
	for i, setting := range settings {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, setting[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, setting[1]))
	}
	return env
}

// basicLogin is the form that GitHub and other git servers take.
func basicLogin(token string) string {
	return base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
}

func sshCommand(keyFile, knownHosts string) string {
	return strings.Join([]string{"ssh", "-F", "/dev/null", "-i", keyFile,
		"-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "GlobalKnownHostsFile=/dev/null", "-o", "ConnectTimeout=20", "-o", "ServerAliveInterval=15"}, " ")
}

var urlLogin = regexp.MustCompile(`://[^/\s@]*@`)

// redact takes logins out of the output of git.
func redact(s, token string) string {
	if token != "" {
		s = strings.NewReplacer(token, "***", basicLogin(token), "***").Replace(s)
	}
	return urlLogin.ReplaceAllString(s, "://***@")
}

// limited keeps at most max bytes. More is an error, or is dropped.
type limited struct {
	buf  bytes.Buffer
	max  int
	drop bool
	full bool
}

var errOutput = errors.New("too much output")

func (l *limited) Write(p []byte) (int, error) {
	space := l.max - l.buf.Len()
	if len(p) <= space {
		return l.buf.Write(p)
	}
	l.full = true
	if !l.drop {
		return 0, errOutput
	}
	l.buf.Write(p[:space])
	return len(p), nil
}

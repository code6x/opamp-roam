package config

import (
	"errors"
	"fmt"
	"maps"
	"mime"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	filePattern   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`)
	// The paths for ssh go through a shell and through the option parser of ssh.
	sshPathPattern = regexp.MustCompile(`^[A-Za-z0-9_./@+-]+$`)
)

// Readme is a file that is allowed in each followed folder, and is not used.
const Readme = "README.md"

// problems collects all errors, so that a person sees them in one run.
type problems []error

func (p *problems) add(format string, args ...any) {
	*p = append(*p, fmt.Errorf(format, args...))
}

func (c *Config) check() error {
	var p problems
	if c.Version != 1 {
		p.add("version must be 1")
	}
	c.checkServer(&p)
	c.Source.check(&p)
	for _, name := range slices.Sorted(maps.Keys(c.Profiles)) {
		c.Profiles[name].check(&p, name)
	}
	if len(c.Agents) == 0 {
		p.add("agents: at least one is needed")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Agents)) {
		c.checkAgent(&p, name)
	}
	if c.Sinks.GitHub != nil {
		c.checkGitHub(&p)
	}
	return errors.Join(p...)
}

func (c *Config) checkServer(p *problems) {
	checkAddress(p, "listen", c.Listen)
	if c.StatusListen != "" {
		checkAddress(p, "status_listen", c.StatusListen)
	}
	if !strings.HasPrefix(c.Path, "/") || path.Clean(c.Path) != c.Path || strings.ContainsAny(c.Path, "{} ") {
		p.add("path must be a clean path that starts with /")
	}
	if c.StateDir == "" {
		p.add("state_dir is missing")
	}
	if c.TokensDir == "" {
		p.add("tokens_dir is missing")
	}
	if c.TLS != nil && (c.TLS.CertFile == "" || c.TLS.KeyFile == "") {
		p.add("tls needs cert_file and key_file")
	}
}

func checkAddress(p *problems, name, address string) {
	if _, port, err := net.SplitHostPort(address); err != nil || port == "" {
		p.add("%s must be HOST:PORT", name)
	}
}

func (s Source) check(p *problems) {
	if (s.Git == nil) == (s.Folder == "") {
		p.add("source needs exactly one of git and folder")
	}
	if s.Poll < time.Second {
		p.add("source.poll must be 1s or more")
	}
	if s.Git != nil {
		s.Git.check(p)
	}
}

func (g *Git) check(p *problems) {
	if !branchPattern.MatchString(g.Branch) || strings.Contains(g.Branch, "..") || strings.Contains(g.Branch, "//") ||
		strings.HasSuffix(g.Branch, "/") || strings.HasSuffix(g.Branch, ".lock") {
		p.add("source.git.branch is missing or is not a branch name")
	}
	if g.Dir != "" && !cleanDir(g.Dir) {
		p.add("source.git.dir must be a folder in the repo, like configs/devices")
	}
	// No error here shows the URL: it may hold a login.
	u, err := url.Parse(g.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "ssh" && u.Scheme != "file") {
		p.add("source.git.url must start with https://, ssh:// or file://")
		return
	}
	_, password := u.User.Password()
	if password || (u.User != nil && u.Scheme != "ssh") || u.RawQuery != "" || u.Fragment != "" {
		p.add("source.git.url must not hold a login or a query: use token_file")
	}
	if u.Path == "" || (u.Scheme != "file" && u.Host == "") || strings.HasPrefix(u.Host, "-") {
		p.add("source.git.url is not complete")
	}
	if g.TokenFile != "" && u.Scheme != "https" {
		p.add("source.git.token_file is for https")
	}
	ssh := g.KeyFile != "" && g.KnownHostsFile != ""
	switch {
	case u.Scheme == "ssh" && !ssh:
		p.add("source.git: ssh needs key_file and known_hosts_file")
	case u.Scheme == "ssh" && (!sshPathPattern.MatchString(g.KeyFile) || !sshPathPattern.MatchString(g.KnownHostsFile)):
		p.add("source.git: key_file and known_hosts_file may have only letters, digits and _ . / @ + -")
	case u.Scheme != "ssh" && (g.KeyFile != "" || g.KnownHostsFile != ""):
		p.add("source.git: key_file and known_hosts_file are for ssh")
	}
}

func cleanDir(dir string) bool {
	for part := range strings.SplitSeq(dir, "/") {
		if !filePattern.MatchString(part) {
			return false
		}
	}
	return true
}

func (pr Profile) check(p *problems, name string) {
	if !namePattern.MatchString(name) {
		p.add("profile %q: %s", name, nameRule)
	}
	if len(pr.Files) == 0 {
		p.add("profile %q has no files", name)
	}
	files, keys := map[string]bool{}, map[string]bool{}
	for _, f := range pr.Files {
		where := fmt.Sprintf("profile %q, file %q", name, f.File)
		if files[f.File] {
			p.add("%s: the same file twice", where)
		}
		if keys[f.Key] {
			p.add("%s: the key %q is used twice", where, f.Key)
		}
		files[f.File], keys[f.Key] = true, true
		f.check(p, where)
	}
}

const nameRule = "a name has a-z, 0-9 and -, does not start with - and has at most 63 characters"

func (f File) check(p *problems, where string) {
	if !filePattern.MatchString(f.File) || f.File == Readme {
		p.add("%s: file must be the name of a file, without a folder", where)
	}
	if _, _, err := mime.ParseMediaType(f.Type); err != nil {
		p.add("%s: type must be a content type, like application/json", where)
	}
	if !f.Allow.given() {
		p.add("%s: allow is missing: give a list, or the word all", where)
	}
	if f.Format() != Opaque {
		return
	}
	if f.Merge {
		p.add("%s: files of the type %q cannot be merged", where, f.Type)
	}
	if f.Allow.given() && !f.Allow.All {
		p.add("%s: the server cannot read the type %q, so allow can only be all", where, f.Type)
	}
}

func (c *Config) checkAgent(p *problems, name string) {
	agent := c.Agents[name]
	if !namePattern.MatchString(name) {
		p.add("agent %q: %s", name, nameRule)
	}
	if _, ok := c.Profiles[agent.Profile]; !ok {
		p.add("agent %q: there is no profile %q", name, agent.Profile)
	}
	seen := map[string]bool{}
	for _, group := range agent.Groups {
		if !namePattern.MatchString(group) {
			p.add("agent %q, group %q: %s", name, group, nameRule)
		}
		if seen[group] {
			p.add("agent %q: the group %q twice", name, group)
		}
		seen[group] = true
	}
}

func (c *Config) checkGitHub(p *problems) {
	if !repoPattern.MatchString(c.Sinks.GitHub.Repository) {
		p.add("sinks.github.repository must be OWNER/NAME")
	}
	if c.Sinks.GitHub.TokenFile == "" {
		p.add("sinks.github.token_file is missing")
	}
	if c.Source.Git == nil {
		p.add("sinks.github needs source.git: a deployment is made for a commit")
	}
}

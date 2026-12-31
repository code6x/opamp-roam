// Package config reads the server config. It is strict: an unknown key or a wrong value is an error.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the server config.
type Config struct {
	Version      int                `yaml:"version"`
	Listen       string             `yaml:"listen"`
	Path         string             `yaml:"path"`
	TLS          *TLS               `yaml:"tls"`
	StatusListen string             `yaml:"status_listen"`
	StateDir     string             `yaml:"state_dir"`
	TokensDir    string             `yaml:"tokens_dir"`
	Source       Source             `yaml:"source"`
	Profiles     map[string]Profile `yaml:"profiles"`
	Agents       map[string]Agent   `yaml:"agents"`
	Sinks        Sinks              `yaml:"sinks"`
}

// TLS names the certificate of the OpAMP port.
type TLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// Source says what is followed: exactly one of Git and Folder.
type Source struct {
	Git    *Git          `yaml:"git"`
	Folder string        `yaml:"folder"`
	Poll   time.Duration `yaml:"poll"`
}

// Git is a branch of a git repo.
type Git struct {
	URL            string `yaml:"url"`
	Branch         string `yaml:"branch"`
	Dir            string `yaml:"dir"`
	TokenFile      string `yaml:"token_file"`
	KeyFile        string `yaml:"key_file"`
	KnownHostsFile string `yaml:"known_hosts_file"`
}

// Origin is where a revision comes from. It has no login. What is kept from one origin means nothing in another.
type Origin struct {
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch,omitempty"`
	Dir    string `json:"dir,omitempty"`
	Folder string `json:"folder,omitempty"`
}

// Origin follows from the source.
func (s Source) Origin() Origin {
	if s.Git == nil {
		return Origin{Folder: s.Folder}
	}
	from := Origin{Branch: s.Git.Branch, Dir: s.Git.Dir}
	if u, err := url.Parse(s.Git.URL); err == nil {
		u.User = nil
		from.URL = u.String()
	}
	return from
}

// Profile is a type of agent.
type Profile struct {
	Files []File `yaml:"files"`
}

// File is one file that the agents of a profile get.
type File struct {
	File  string `yaml:"file"`
	Key   string `yaml:"key"`
	Type  string `yaml:"type"`
	Merge bool   `yaml:"merge"`
	Allow Allow  `yaml:"allow"`
}

// Agent is one login.
type Agent struct {
	Profile string   `yaml:"profile"`
	Groups  []string `yaml:"groups"`
}

// Sinks are the places that get the state of the agents.
type Sinks struct {
	GitHub *GitHub `yaml:"github"`
}

// GitHub is the sink that writes deployments.
type GitHub struct {
	Repository string `yaml:"repository"`
	TokenFile  string `yaml:"token_file"`
}

// Format is how the server reads a file.
type Format int

// The formats. The server cannot look into an opaque file.
const (
	Opaque Format = iota
	JSON
	YAML
)

// Format follows from the content type.
func (f File) Format() Format {
	mediaType, _, err := mime.ParseMediaType(f.Type)
	if err != nil {
		return Opaque
	}
	switch mediaType {
	case "application/json":
		return JSON
	case "application/yaml", "text/yaml", "application/x-yaml":
		return YAML
	}
	return Opaque
}

// Load reads and checks a server config file.
func Load(file string) (*Config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("server config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("server config %s: %w", file, err)
	}
	return cfg, nil
}

// Parse reads and checks a server config.
func Parse(data []byte) (*Config, error) {
	cfg := &Config{
		Listen: "127.0.0.1:4320",
		Path:   "/v1/opamp",
		Source: Source{Poll: time.Minute},
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); errors.Is(err, io.EOF) {
		return nil, errors.New("the file is empty")
	} else if err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one YAML document")
	}
	if err := errors.Join(checkLists(data), cfg.check()); err != nil {
		return nil, err
	}
	return cfg, nil
}

// checkLists refuses a null in a list. The YAML library leaves it out without a word, so a list would
// say something else than what a person reads: [secret, ~] would be [secret], which allows more.
func checkLists(data []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	return checkNulls(&root)
}

func checkNulls(node *yaml.Node) error {
	for _, child := range node.Content {
		if node.Kind == yaml.SequenceNode && child.ShortTag() == "!!null" {
			return fmt.Errorf("line %d: an empty element in a list", child.Line)
		}
		if err := checkNulls(child); err != nil {
			return err
		}
	}
	return nil
}

package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Allow is what a commit may set in a file. The zero value is "not given", which is an error.
type Allow struct {
	All   bool
	Paths [][]string
}

func (a Allow) given() bool { return a.All || a.Paths != nil }

// Match tells if a path of keys is an allowed one, or is below an allowed one.
func (a Allow) Match(path []string) bool {
	return a.All || slices.ContainsFunc(a.Paths, func(entry []string) bool {
		if len(path) < len(entry) {
			return false
		}
		for i, key := range entry {
			if key != "*" && key != path[i] {
				return false
			}
		}
		return true
	})
}

// UnmarshalYAML reads the word `all` or a list of entries.
func (a *Allow) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Value == "all" {
		*a = Allow{All: true}
		return nil
	}
	if node.Kind != yaml.SequenceNode {
		return fmt.Errorf("line %d: allow must be a list or the word all", node.Line)
	}
	paths := make([][]string, 0, len(node.Content))
	for _, item := range node.Content {
		entry, err := allowEntry(item)
		if err != nil {
			return fmt.Errorf("line %d: allow: %w", item.Line, err)
		}
		paths = append(paths, entry)
	}
	*a = Allow{Paths: paths}
	return nil
}

var errNotAnEntry = errors.New("an entry must be a text or a list of keys. Put a number in quotes")

func isText(node *yaml.Node) bool { return node.Kind == yaml.ScalarNode && node.ShortTag() == "!!str" }

func allowEntry(node *yaml.Node) ([]string, error) {
	var keys []string
	switch {
	case isText(node):
		keys = strings.Split(node.Value, ".")
		if slices.Contains(keys, "") {
			return nil, fmt.Errorf("%q has an empty key", node.Value)
		}
	case node.Kind == yaml.SequenceNode:
		for _, key := range node.Content {
			if !isText(key) {
				return nil, fmt.Errorf("the key %q is not a text: put it in quotes", key.Value)
			}
			keys = append(keys, key.Value)
		}
		if len(keys) == 0 {
			return nil, errors.New("an entry without keys")
		}
	default:
		return nil, errNotAnEntry
	}
	for _, key := range keys {
		if key != "*" && strings.Contains(key, "*") {
			return nil, fmt.Errorf("%q: * must be a whole key", key)
		}
	}
	return keys, nil
}

// Package render makes the config of each agent from the files of a revision. It only calculates: the
// same input gives the same output.
package render

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/code6x/opamp-roam/internal/config"
)

// MaxMessage is the limit for one OpAMP message.
const MaxMessage = 1 << 20

// maxConfig leaves space in the message for all that is not config.
const maxConfig = MaxMessage - 4096

// File is one entry of the OpAMP config map.
type File struct {
	Key  string
	Type string
	Body []byte
}

// Config is all that one agent gets. Without files there is nothing to offer, and Hash is empty.
type Config struct {
	Files []File // sorted by key
	Hash  string // hex
}

// Render checks all files and makes the config of each agent of the server config. The files are named
// by their path in the followed folder. After an error nothing may be used.
func Render(cfg *config.Config, files map[string][]byte) (map[string]*Config, error) {
	docs, err := readLayers(cfg, files)
	if err != nil {
		return nil, err
	}
	configs := make(map[string]*Config, len(cfg.Agents))
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(cfg.Agents)) {
		configs[name], err = renderAgent(cfg, docs, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("agent %s: %w", name, err))
		}
	}
	if err := errors.Join(firsts(errs)...); err != nil {
		return nil, err
	}
	return configs, nil
}

// readLayers checks each file alone: its place, its syntax and what it sets.
func readLayers(cfg *config.Config, files map[string][]byte) (map[string]*document, error) {
	place := newLayout(cfg)
	docs := make(map[string]*document, len(files))
	var errs []error
	for _, path := range slices.Sorted(maps.Keys(files)) {
		file, err := place.find(path)
		if err == nil && file != nil {
			docs[path], err = readLayer(*file, files[path])
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%q: %w", path, err))
		}
	}
	return docs, errors.Join(firsts(errs)...)
}

func readLayer(file config.File, raw []byte) (*document, error) {
	doc, err := parse(file.Format(), raw)
	if err != nil {
		return nil, err
	}
	return doc, doc.checkAllowed(file.Allow)
}

func renderAgent(cfg *config.Config, docs map[string]*document, name string) (*Config, error) {
	agent := cfg.Agents[name]
	result := &Config{}
	size := 0
	for _, file := range cfg.Profiles[agent.Profile].Files {
		var layers []*document
		for _, folder := range layerFolders(name, agent) {
			if doc, ok := docs[folder+"/"+file.File]; ok {
				layers = append(layers, doc)
			}
		}
		if len(layers) == 0 {
			continue
		}
		body, err := renderFile(file, layers)
		if err != nil {
			return nil, fmt.Errorf("file %s: %w", file.File, err)
		}
		result.Files = append(result.Files, File{Key: file.Key, Type: file.Type, Body: body})
		size += len(file.Key) + len(file.Type) + len(body) + 64
	}
	if size > maxConfig {
		return nil, fmt.Errorf("the config is over the limit of %d bytes", maxConfig)
	}
	slices.SortFunc(result.Files, func(a, b File) int { return cmp.Compare(a.Key, b.Key) })
	result.Hash = fingerprint(result.Files)
	return result, nil
}

func renderFile(file config.File, layers []*document) ([]byte, error) {
	doc := layers[len(layers)-1]
	if file.Merge && len(layers) > 1 {
		if file.Format() == config.YAML {
			for _, layer := range layers {
				if err := checkPlain(layer.yaml); err != nil {
					return nil, fmt.Errorf("more than one layer has this file: %w", err)
				}
			}
		}
		doc = merge(layers)
	}
	body, err := doc.write()
	if err != nil {
		return nil, err
	}
	if file.Format() == config.Opaque {
		return body, nil
	}
	// The agent gets this text, so this text is checked, not what it was made from.
	_, err = readLayer(file, body)
	return body, err
}

func fingerprint(files []File) string {
	if len(files) == 0 {
		return ""
	}
	h := sha256.New()
	part := func(data []byte) {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(data))))
		h.Write(data)
	}
	for _, f := range files {
		part([]byte(f.Key))
		part([]byte(f.Type))
		part(f.Body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

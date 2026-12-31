package render

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/code6x/opamp-roam/internal/config"
)

// layout knows which folders and files may be there.
type layout struct {
	profiles map[string]config.Profile
	folders  map[string]string // folder → profile, for the folders that hold files of a layer
	parents  map[string]bool   // the folders above them
}

// layerFolders are the folders of an agent. Later wins.
func layerFolders(name string, agent config.Agent) []string {
	folders := []string{agent.Profile + "/base"}
	for _, group := range agent.Groups {
		folders = append(folders, agent.Profile+"/groups/"+group)
	}
	return append(folders, agent.Profile+"/agents/"+name)
}

func newLayout(cfg *config.Config) *layout {
	l := &layout{profiles: cfg.Profiles, folders: map[string]string{}, parents: map[string]bool{".": true}}
	for name := range cfg.Profiles {
		l.folders[name+"/base"] = name
		for _, parent := range []string{name, name + "/groups", name + "/agents"} {
			l.parents[parent] = true
		}
	}
	for name, agent := range cfg.Agents {
		for _, folder := range layerFolders(name, agent) {
			l.folders[folder] = agent.Profile
		}
	}
	return l
}

// find returns what the server config says about a file, or nil for a README.md.
func (l *layout) find(file string) (*config.File, error) {
	folder, name := path.Split(file)
	folder = path.Clean(folder)
	profile, isLayer := l.folders[folder]
	switch {
	case !isLayer && !l.parents[folder]:
		return nil, unknownFolder(folder)
	case name == config.Readme:
		return nil, nil
	case !isLayer:
		return nil, errors.New("only README.md may be in this folder")
	}
	for _, f := range l.profiles[profile].Files {
		if f.File == name {
			return &f, nil
		}
	}
	return nil, fmt.Errorf("the profile %q has no file %.*q", profile, maxShownText, name)
}

func unknownFolder(folder string) error {
	parts := strings.Split(folder, "/")
	if len(parts) == 3 && parts[1] == "agents" {
		return fmt.Errorf("the server config has no agent %.*q with the profile %.*q", maxShownText, parts[2], maxShownText, parts[0])
	}
	if len(parts) == 3 && parts[1] == "groups" {
		return fmt.Errorf("no agent of the profile %.*q is in the group %.*q", maxShownText, parts[0], maxShownText, parts[2])
	}
	return errors.New("this folder is not known: it is not PROFILE/base, PROFILE/groups/GROUP or PROFILE/agents/AGENT")
}

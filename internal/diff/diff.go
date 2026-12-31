// Package diff tells what a change of the followed folder means for each agent.
package diff

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/text"
)

const (
	maxLine = 300
	// maxComment is under the limit of 65536 characters for a comment on GitHub.
	maxComment = 60000
)

// Change is one change, and all agents that it is the same for.
type Change struct {
	Agents []string
	Lines  []string
}

// Compare finds the changes. Agents without a change are left out.
func Compare(before, after map[string]*render.Config) []Change {
	var changes []Change
	byText := map[string]int{}
	names := map[string]*render.Config{}
	maps.Copy(names, before)
	maps.Copy(names, after)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		lines := compareAgent(before[name], after[name])
		if len(lines) == 0 {
			continue
		}
		key := strings.Join(lines, "\n")
		i, ok := byText[key]
		if !ok {
			i = len(changes)
			byText[key] = i
			changes = append(changes, Change{Lines: lines})
		}
		changes[i].Agents = append(changes[i].Agents, name)
	}
	return changes
}

func compareAgent(before, after *render.Config) []string {
	switch {
	case after == nil:
		return []string{"- the agent is not in the server config any more"}
	case before == nil && len(after.Files) == 0:
		return []string{"+ new agent, without a config"}
	case before == nil:
		before = &render.Config{}
	case before.Hash == after.Hash:
		return nil
	case len(after.Files) == 0:
		return []string{"- no file any more: the agent keeps the config that it has"}
	}
	old, now := byKey(before), byKey(after)
	keys := maps.Clone(old)
	maps.Copy(keys, now)
	var lines []string
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		changed := compareFile(old[key], now[key])
		if len(keys) > 1 && len(changed) > 0 {
			lines = append(lines, fmt.Sprintf("  file %q", key))
		}
		lines = append(lines, changed...)
	}
	return lines
}

func byKey(config *render.Config) map[string]*render.File {
	files := map[string]*render.File{}
	for i := range config.Files {
		files[config.Files[i].Key] = &config.Files[i]
	}
	return files
}

func compareFile(before, after *render.File) []string {
	old, oldOK := values(before)
	now, nowOK := values(after)
	if !oldOK || !nowOK {
		return compareBytes(before, after)
	}
	var lines []string
	if before != nil && after != nil && before.Type != after.Type {
		lines = append(lines, "- type "+before.Type, "+ type "+after.Type)
	}
	oldText, newText := byPath(old), byPath(now)
	for _, v := range old {
		next, stays := newText[v.path]
		if stays && next == v.text {
			continue
		}
		lines = append(lines, "- "+v.String())
		if stays {
			lines = append(lines, "+ "+value{v.path, next}.String())
		}
	}
	for _, v := range now {
		if _, was := oldText[v.path]; !was {
			lines = append(lines, "+ "+v.String())
		}
	}
	if len(lines) == 0 && before != nil && after != nil && string(before.Body) != string(after.Body) {
		lines = append(lines, "  only comments, order or style changed: the agent gets the file again")
	}
	return lines
}

func compareBytes(before, after *render.File) []string {
	switch {
	case before == nil:
		return []string{fmt.Sprintf("+ new file with %d bytes", len(after.Body))}
	case after == nil:
		return []string{"- the file is not sent any more"}
	case before.Type != after.Type || string(before.Body) != string(after.Body):
		return []string{fmt.Sprintf("- %s, %d bytes", before.Type, len(before.Body)), fmt.Sprintf("+ %s, %d bytes", after.Type, len(after.Body))}
	}
	return nil
}

type value struct{ path, text string }

func byPath(list []value) map[string]string {
	texts := make(map[string]string, len(list))
	for _, v := range list {
		texts[v.path] = v.text
	}
	return texts
}

func (v value) String() string {
	if v.path == "" {
		return text.Cut(v.text, maxLine)
	}
	return text.Cut(v.path+": "+v.text, maxLine)
}

// values is empty for a file that is not there.
func values(file *render.File) ([]value, bool) {
	if file == nil {
		return nil, true
	}
	list, ok := render.Values(*file)
	out := make([]value, len(list))
	for i, v := range list {
		out[i] = value{render.PathText(v.Path), v.Text}
	}
	return out, ok
}

// Text is for a terminal.
func Text(changes []Change) string {
	if len(changes) == 0 {
		return "No agent gets a new config.\n"
	}
	var b strings.Builder
	for _, change := range changes {
		fmt.Fprintf(&b, "%s:\n", strings.Join(change.Agents, ", "))
		for _, line := range change.Lines {
			fmt.Fprintf(&b, "  %s\n", line)
		}
	}
	return b.String()
}

// Markdown is for a comment on a pull request.
func Markdown(changes []Change) string {
	if len(changes) == 0 {
		return "No agent gets a new config.\n"
	}
	var b strings.Builder
	for i, change := range changes {
		part := markdownPart(change)
		if b.Len()+len(part) > maxComment {
			fmt.Fprintf(&b, "Not shown: %d more changes. The text is too long for a comment.\n", len(changes)-i)
			break
		}
		b.WriteString(part)
	}
	return b.String()
}

func markdownPart(change Change) string {
	body := strings.Join(change.Lines, "\n")
	if len(body) > maxComment/2 {
		body = strings.ToValidUTF8(body[:maxComment/2], "") + "\n… cut"
	}
	names := strings.Join(change.Agents, "`, `")
	return fmt.Sprintf("**`%s`**\n\n%s\n\n", names, Fence("diff", body))
}

// Fence makes a code block that its content cannot close.
func Fence(language, body string) string {
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + language + "\n" + body + "\n" + fence
}

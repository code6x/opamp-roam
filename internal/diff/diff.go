// Package diff tells what a change of the followed folder means for each agent.
package diff

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/text"
)

const (
	// maxLines is how many lines of one agent are shown. The others are counted.
	maxLines = 200
	// maxText is how many characters of a value are shown.
	maxText = 300
	// maxComment is under the limit of 65536 characters for a comment on GitHub.
	maxComment = 60000
)

// Change is one change, and all agents that it is the same for.
type Change struct {
	Agents []string
	Lines  []string
}

// report collects the lines of one agent. The hash is made of all changes, also of what is not shown,
// so that two agents are put together only when they have the same change.
type report struct {
	lines []string
	more  int
	all   hash.Hash
}

func (r *report) say(line string) {
	r.sum(line)
	r.show(func() string { return line })
}

// value adds a value with its path. sign is "- " or "+ ".
func (r *report) value(sign string, v render.Value) {
	r.sum(append([]string{sign, v.Text}, v.Path...)...)
	r.show(func() string {
		line := sign
		if len(v.Path) > 0 {
			line += render.PathText(v.Path) + ": "
		}
		return line + text.Cut(v.Text, maxText)
	})
}

func (r *report) show(line func() string) {
	if len(r.lines) == maxLines {
		r.more++
		return
	}
	r.lines = append(r.lines, line())
}

func (r *report) sum(parts ...string) { writeParts(r.all, parts) }

func writeParts(h hash.Hash, parts []string) {
	fmt.Fprintf(h, "%d ", len(parts))
	for _, part := range parts {
		fmt.Fprintf(h, "%d ", len(part))
		_, _ = io.WriteString(h, part)
	}
}

// Compare finds the changes. Agents without a change are left out.
func Compare(before, after map[string]*render.Config) []Change {
	var changes []Change
	same := map[string]int{}
	names := map[string]*render.Config{}
	maps.Copy(names, before)
	maps.Copy(names, after)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		r := &report{all: sha256.New()}
		compareAgent(r, before[name], after[name])
		if len(r.lines) == 0 {
			continue
		}
		key := string(r.all.Sum(nil))
		i, ok := same[key]
		if !ok {
			i = len(changes)
			same[key] = i
			if r.more > 0 {
				r.lines = append(r.lines, fmt.Sprintf("  … and %d more lines", r.more))
			}
			changes = append(changes, Change{Lines: r.lines})
		}
		changes[i].Agents = append(changes[i].Agents, name)
	}
	return changes
}

func compareAgent(r *report, before, after *render.Config) {
	switch {
	case after == nil:
		r.say("- the agent is not in the server config any more")
		return
	case before == nil && len(after.Files) == 0:
		r.say("+ new agent, without a config")
		return
	case before == nil:
		before = &render.Config{}
	case before.Hash == after.Hash:
		return
	case len(after.Files) == 0:
		r.say("- no file any more: the agent keeps the config that it has")
		return
	}
	old, now := byKey(before), byKey(after)
	keys := maps.Clone(old)
	maps.Copy(keys, now)
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if sameFile(old[key], now[key]) {
			continue
		}
		if len(keys) > 1 {
			r.say(fmt.Sprintf("  file %q", key))
		}
		compareFile(r, old[key], now[key])
	}
}

func sameFile(a, b *render.File) bool {
	return a != nil && b != nil && a.Type == b.Type && bytes.Equal(a.Body, b.Body)
}

func byKey(config *render.Config) map[string]*render.File {
	files := map[string]*render.File{}
	for i := range config.Files {
		files[config.Files[i].Key] = &config.Files[i]
	}
	return files
}

func compareFile(r *report, before, after *render.File) {
	old, oldOK := values(before)
	now, nowOK := values(after)
	if !oldOK || !nowOK {
		compareBytes(r, before, after)
		return
	}
	lines := len(r.lines) + r.more
	if before != nil && after != nil && before.Type != after.Type {
		r.say("- type " + before.Type)
		r.say("+ type " + after.Type)
	}
	was, is := byPath(old), byPath(now)
	for _, v := range old {
		next, stays := is[pathID(v)]
		if stays && now[next].Text == v.Text {
			continue
		}
		r.value("- ", v)
		if stays {
			r.value("+ ", now[next])
		}
	}
	for _, v := range now {
		if _, ok := was[pathID(v)]; !ok {
			r.value("+ ", v)
		}
	}
	if len(r.lines)+r.more == lines {
		r.say("  only comments, order or style changed: the agent gets the file again")
	}
}

func compareBytes(r *report, before, after *render.File) {
	if before == nil {
		r.say(fmt.Sprintf("+ new file with %d bytes", len(after.Body)))
		return
	}
	if after == nil {
		r.say("- the file is not sent any more")
		return
	}
	r.say(fmt.Sprintf("- %s, %d bytes", before.Type, len(before.Body)))
	r.say(fmt.Sprintf("+ %s, %d bytes", after.Type, len(after.Body)))
}

// values is empty for a file that is not there.
func values(file *render.File) ([]render.Value, bool) {
	if file == nil {
		return nil, true
	}
	return render.Values(*file)
}

// pathID stands for the path of a value: many long paths need much memory.
func pathID(v render.Value) [sha256.Size]byte {
	h := sha256.New()
	writeParts(h, v.Path)
	return [sha256.Size]byte(h.Sum(nil))
}

// byPath gives the place of each path in the list.
func byPath(list []render.Value) map[[sha256.Size]byte]int {
	places := make(map[[sha256.Size]byte]int, len(list))
	for i, v := range list {
		places[pathID(v)] = i
	}
	return places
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

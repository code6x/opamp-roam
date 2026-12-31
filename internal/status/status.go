// Package status shows the state of the server and of its agents: as JSON, as metrics and as a table.
package status

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/follow"
	"github.com/code6x/opamp-roam/internal/text"
)

// View is all that is shown. Its JSON form is /status.
type View struct {
	Version     string        `json:"version"`
	Source      follow.Status `json:"source"`
	GitHubError string        `json:"github_error"`
	Offers      int64         `json:"offers"`       // since the start
	WrongLogins int64         `json:"wrong_logins"` // since the start
	Agents      []Agent       `json:"agents"`
}

// Agent is one agent in a View.
type Agent struct {
	Name        string        `json:"name"`
	Profile     string        `json:"profile"`
	State       agents.State  `json:"state"`
	Reason      string        `json:"reason"`
	Healthy     *bool         `json:"healthy"` // null: not known, or it does not report its health
	Health      string        `json:"health"`
	Connected   bool          `json:"connected"`
	LastContact time.Time     `json:"last_contact"`
	Version     string        `json:"version"`
	Wanted      agents.Config `json:"wanted"`
	Running     agents.Config `json:"running"`
}

// NewAgent takes what is shown from the state of an agent.
func NewAgent(a *agents.Agent, profile string, now time.Time) Agent {
	healthy, health := a.Healthy, a.Health
	if !a.HealthKnown(now) {
		healthy, health = nil, "not known: messages of the agent are missing"
	}
	reason := ""
	if a.State == agents.Refused {
		reason = a.Reason // else it is about another config
	}
	return Agent{
		Name: a.Name, Profile: profile, State: a.State, Reason: reason, Healthy: healthy, Health: health,
		Connected: a.Connected(now), LastContact: a.LastContact, Version: a.Version, Wanted: a.Wanted, Running: a.Running,
	}
}

// Handler answers /status, /metrics and /healthz.
func Handler(view func() View) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(view())
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, Metrics(view()))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// Table writes the view for a person.
func Table(w io.Writer, view View, now time.Time) error {
	s := view.Source
	fmt.Fprintf(w, "Revision in use: %s\n", orNone(text.Short(s.Revision)))
	if s.RefusedReason != "" {
		fmt.Fprintf(w, "Not used: %s: %s\n", orNone(text.Short(s.RefusedRevision)), text.Clean(s.RefusedReason, 1000))
	}
	if s.SourceError != "" {
		fmt.Fprintf(w, "The source cannot be read: %s\n", text.Clean(s.SourceError, 1000))
	}
	if view.GitHubError != "" {
		fmt.Fprintf(w, "GitHub: %s\n", text.Clean(view.GitHubError, 1000))
	}
	fmt.Fprintln(w)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "AGENT\tSTATE\tCONNECTED\tLAST CONTACT\tWANTED\tRUNS\tVERSION\tABOUT")
	for _, a := range view.Agents {
		connected := "no"
		if a.Connected {
			connected = "yes"
		}
		cells := []string{a.Name, string(a.State), connected, ago(a.LastContact, now), configText(a.Wanted), configText(a.Running),
			orNone(a.Version), about(a)}
		for i := range cells {
			cells[i] = text.Clean(cells[i], 200) // the text came over the network
		}
		fmt.Fprintln(table, strings.Join(cells, "\t"))
	}
	return table.Flush()
}

func about(a Agent) string {
	if a.State == agents.Refused {
		return a.Reason
	}
	return a.Health
}

// configText names a config by its commit. The commit is not known for a config from somewhere else.
func configText(c agents.Config) string {
	if c.Revision == "" && c.Hash != "" {
		return "unknown"
	}
	return orNone(text.Short(c.Revision))
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func ago(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

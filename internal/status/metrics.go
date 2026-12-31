package status

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
)

// metricsText builds the Prometheus text format.
type metricsText struct{ strings.Builder }

func (m *metricsText) family(name, kind, help string) {
	fmt.Fprintf(m, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// sample writes one line. The labels are pairs of a name and a value.
func (m *metricsText) sample(name string, value float64, labels ...string) {
	m.WriteString(name)
	for i := 0; i < len(labels); i += 2 {
		m.WriteString(map[bool]string{true: "{", false: ","}[i == 0])
		fmt.Fprintf(m, `%s="%s"`, labels[i], escapeLabel.Replace(labels[i+1]))
	}
	if len(labels) > 0 {
		m.WriteString("}")
	}
	m.WriteString(" " + strconv.FormatFloat(value, 'f', -1, 64) + "\n")
}

var escapeLabel = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (m *metricsText) one(name, kind, help string, value float64) {
	m.family(name, kind, help)
	m.sample(name, value)
}

func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

func seconds(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.Unix())
}

// Metrics writes the view in the text format of Prometheus.
func Metrics(view View) string {
	m := &metricsText{}
	m.family("opamp_roam_build_info", "gauge", "The version of the server.")
	m.sample("opamp_roam_build_info", 1, "version", view.Version)
	m.family("opamp_roam_revision_info", "gauge", "The revision in use.")
	m.sample("opamp_roam_revision_info", 1, "revision", view.Source.Revision)
	m.one("opamp_roam_source_up", "gauge", "1 when the source can be read.", flag(view.Source.SourceError == "" && !view.Source.SourceContact.IsZero()))
	m.one("opamp_roam_source_last_contact_timestamp_seconds", "gauge", "When the source was read last.", seconds(view.Source.SourceContact))
	m.one("opamp_roam_revision_refused", "gauge", "1 when the newest revision is bad and not used.", flag(view.Source.RefusedReason != ""))
	m.one("opamp_roam_github_up", "gauge", "0 when GitHub does not take the state of the agents.", flag(view.GitHubError == ""))
	m.one("opamp_roam_offers_total", "counter", "Configs sent to agents.", float64(view.Offers))
	m.one("opamp_roam_wrong_logins_total", "counter", "Requests with a wrong login.", float64(view.WrongLogins))

	m.family("opamp_roam_agent_state", "gauge", "1 for the state that the agent is in.")
	for _, a := range view.Agents {
		for _, state := range agents.States {
			m.sample("opamp_roam_agent_state", flag(a.State == state), "agent", a.Name, "state", string(state))
		}
	}
	m.family("opamp_roam_agent_connected", "gauge", "1 when the agent is connected, or polled a short time ago.")
	for _, a := range view.Agents {
		m.sample("opamp_roam_agent_connected", flag(a.Connected), "agent", a.Name)
	}
	m.family("opamp_roam_agent_healthy", "gauge", "1 when the agent says that it is healthy. Missing when it does not say.")
	for _, a := range view.Agents {
		if a.Healthy != nil {
			m.sample("opamp_roam_agent_healthy", flag(*a.Healthy), "agent", a.Name)
		}
	}
	m.family("opamp_roam_agent_last_contact_timestamp_seconds", "gauge", "When the agent was heard last. 0: never.")
	for _, a := range view.Agents {
		m.sample("opamp_roam_agent_last_contact_timestamp_seconds", seconds(a.LastContact), "agent", a.Name)
	}
	m.family("opamp_roam_agent_info", "gauge", "The revision that the agent should run and the one that it runs.")
	for _, a := range view.Agents {
		m.sample("opamp_roam_agent_info", 1, "agent", a.Name, "profile", a.Profile, "version", a.Version,
			"wanted_revision", a.Wanted.Revision, "running_revision", a.Running.Revision)
	}
	return m.String()
}

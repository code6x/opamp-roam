package status

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/follow"
)

var now = time.Unix(1700000000, 0)

func view() View {
	yes := true
	active := agents.Agent{Name: "phone-a", State: agents.Active, Healthy: &yes, Health: "ok", Open: true, LastContact: now.Add(-90 * time.Second),
		Version: `1.0 "x\y`, Wanted: agents.Config{Hash: "aa", Revision: strings.Repeat("a", 40)}, Running: agents.Config{Hash: "ff"}}
	refused := agents.Agent{Name: "phone-b", State: agents.Refused, Reason: "bad\x1b[31m\nkey"}
	return View{Version: "v1", Source: follow.Status{Revision: strings.Repeat("a", 40), RefusedReason: "line one\nline two", SourceContact: now},
		WrongLogins: 3, Agents: []Agent{NewAgent(&active, "android", now), NewAgent(&refused, "android", now)}}
}

func TestMetrics(t *testing.T) {
	got := Metrics(view())
	for _, want := range []string{
		`opamp_roam_agent_state{agent="phone-a",state="active"} 1`,
		`opamp_roam_agent_state{agent="phone-a",state="refused"} 0`,
		`opamp_roam_agent_connected{agent="phone-b"} 0`,
		`opamp_roam_agent_last_contact_timestamp_seconds{agent="phone-a"} 1699999910`,
		`opamp_roam_agent_last_contact_timestamp_seconds{agent="phone-b"} 0`,
		`opamp_roam_revision_refused 1`, `opamp_roam_source_up 1`, `opamp_roam_wrong_logins_total 3`,
		`version="1.0 \"x\\y",`, `# TYPE opamp_roam_offers_total counter`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in\n%s", want, got)
		}
	}
	if strings.Contains(got, `opamp_roam_agent_healthy{agent="phone-b"}`) {
		t.Error("the health of an agent that does not report it must be left out")
	}
	for line := range strings.Lines(got) {
		if !strings.HasPrefix(line, "opamp_roam_") && !strings.HasPrefix(line, "# HELP ") && !strings.HasPrefix(line, "# TYPE ") {
			t.Errorf("a wrong line: %q", line)
		}
	}
}

func TestHandler(t *testing.T) {
	server := httptest.NewServer(Handler(view))
	defer server.Close()
	get := func(path string) string {
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusOK {
			t.Errorf("%s: status %d", path, response.StatusCode)
		}
		return string(body)
	}
	if got := get("/healthz"); got != "ok\n" {
		t.Errorf("healthz: %q", got)
	}
	if !strings.Contains(get("/metrics"), "opamp_roam_build_info") {
		t.Error("no metrics")
	}
	var got View
	if err := json.Unmarshal([]byte(get("/status")), &got); err != nil || len(got.Agents) != 2 || got.Agents[0].State != agents.Active {
		t.Errorf("status: %+v, error %v", got, err)
	}
}

func TestHealthOfAnIncompleteState(t *testing.T) {
	yes := true
	agent := agents.Agent{Name: "phone-a", State: agents.Applied, Healthy: &yes, Health: "ok", Missing: now.Add(-time.Minute)}
	if a := NewAgent(&agent, "android", now); a.Healthy != nil || !strings.Contains(a.Health, "not known") {
		t.Errorf("%+v", a)
	}
	if a := NewAgent(&agent, "android", now.Add(-time.Second)); a.Healthy == nil || a.Health != "ok" {
		t.Errorf("before a minute: %+v", a)
	}
}

// The reason is kept while another config is wanted, but it is not about that one.
func TestReasonOfARefusedConfig(t *testing.T) {
	agent := agents.Agent{Name: "phone-a", State: agents.Refused, Reason: "no"}
	if a := NewAgent(&agent, "android", now); a.Reason != "no" {
		t.Errorf("refused: %+v", a)
	}
	agent.State = agents.Waiting
	if a := NewAgent(&agent, "android", now); a.Reason != "" {
		t.Errorf("waiting: %+v", a)
	}
}

func TestTable(t *testing.T) {
	var b strings.Builder
	if err := Table(&b, view(), now); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{"Revision in use: aaaaaaaaaaaa\n", "line one line two", "phone-a  active   yes        1m ago        aaaaaaaaaaaa  unknown", "never", "bad [31m key"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing in\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Error("the table has a control character")
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0s ago", 5 * time.Second: "5s ago", 3 * time.Hour: "3h ago", 80 * time.Hour: "3d ago",
	} {
		if got := ago(now.Add(-d), now); got != want {
			t.Errorf("%v: %s, want %s", d, got, want)
		}
	}
}

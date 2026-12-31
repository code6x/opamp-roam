package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/secret"
	"github.com/code6x/opamp-roam/internal/text"
)

const (
	defaultAPI = "https://api.github.com"
	// task marks the deployments of this program.
	task = "opamp-roam"
)

// client talks to the deployments API of one repository.
type client struct {
	api       string
	repo      string
	tokenFile string
	http      *http.Client
}

func newClient(repo, tokenFile string) *client {
	return &client{api: defaultAPI, repo: repo, tokenFile: tokenFile, http: &http.Client{
		Timeout: 30 * time.Second,
		// The token must not go to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// apiError is an answer of GitHub that is not a success.
type apiError struct {
	status  int
	message string
	wait    time.Duration // GitHub asks for this, 0: it did not say
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub answered %d: %s", e.status, e.message)
}

type deployment struct {
	ID      int64           `json:"id"`
	Ref     string          `json:"ref"`
	Payload json.RawMessage `json:"payload"`
}

type payload struct {
	ConfigHash string `json:"config_hash"`
}

type newDeployment struct {
	Ref                   string   `json:"ref"`
	Task                  string   `json:"task"`
	AutoMerge             bool     `json:"auto_merge"`
	RequiredContexts      []string `json:"required_contexts"`
	Payload               payload  `json:"payload"`
	Environment           string   `json:"environment"`
	Description           string   `json:"description"`
	TransientEnvironment  bool     `json:"transient_environment"`
	ProductionEnvironment bool     `json:"production_environment"`
}

type newStatus struct {
	State       string `json:"state"`
	Description string `json:"description"`
}

// find looks for a deployment of before: an answer can get lost, and so can the state folder.
func (c *client) find(ctx context.Context, agent string, config agents.Config) (id int64, state string, err error) {
	query := url.Values{"environment": {agent}, "task": {task}, "per_page": {"1"}}
	var last []deployment
	if err := c.call(ctx, http.MethodGet, "/deployments?"+query.Encode(), nil, &last); err != nil {
		return 0, "", err
	}
	var about payload
	if len(last) == 0 || last[0].Ref != config.Revision ||
		json.Unmarshal(last[0].Payload, &about) != nil || about.ConfigHash != config.Hash {
		return 0, "", nil
	}
	state, err = c.state(ctx, last[0].ID)
	if err != nil {
		return 0, "", err
	}
	return last[0].ID, state, nil
}

// state reads the last status of a deployment. It is empty when there is none.
func (c *client) state(ctx context.Context, id int64) (string, error) {
	var statuses []newStatus
	if err := c.call(ctx, http.MethodGet, fmt.Sprintf("/deployments/%d/statuses?per_page=1", id), nil, &statuses); err != nil {
		return "", err
	}
	if len(statuses) == 0 {
		return "", nil
	}
	return statuses[0].State, nil
}

func (c *client) create(ctx context.Context, agent string, config agents.Config) (int64, error) {
	var made deployment
	err := c.call(ctx, http.MethodPost, "/deployments", newDeployment{
		Ref:              config.Revision,
		Task:             task,
		RequiredContexts: []string{}, // without it GitHub waits for the checks of the commit
		Payload:          payload{ConfigHash: config.Hash},
		Environment:      agent,
		Description:      text.Cut("config "+text.Short(config.Hash)+" for "+agent, maxDescription),
	}, &made)
	if err == nil && made.ID == 0 {
		err = fmt.Errorf("GitHub made no deployment for %s", agent)
	}
	return made.ID, err
}

func (c *client) post(ctx context.Context, id int64, state, about string) error {
	status := newStatus{State: state, Description: text.Cut(about, maxDescription)}
	return c.call(ctx, http.MethodPost, fmt.Sprintf("/deployments/%d/statuses", id), status, nil)
}

func (c *client) call(ctx context.Context, method, path string, in, out any) error {
	token, err := secret.Read(c.tokenFile)
	if err != nil {
		return fmt.Errorf("the token for GitHub: %w", err)
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.api+"/repos/"+c.repo+path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", task)
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return newAPIError(response, data)
	}
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func newAPIError(response *http.Response, data []byte) *apiError {
	var about struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &about) != nil || about.Message == "" {
		about.Message = http.StatusText(response.StatusCode)
	}
	return &apiError{response.StatusCode, text.Clean(about.Message, 200), askedWait(response.Header, time.Now())}
}

// maxWait is the longest time to be quiet. GitHub counts its limits for an hour. The clocks of the two
// can differ, and a wrong one must not stop the sink for days.
const maxWait = time.Hour

// askedWait reads how long GitHub wants us to be quiet.
func askedWait(header http.Header, now time.Time) time.Duration {
	limited := func(d time.Duration) time.Duration { return min(max(d, 0), maxWait) }
	if after := header.Get("Retry-After"); after != "" {
		if seconds, err := strconv.Atoi(after); err == nil {
			return limited(time.Duration(min(seconds, int(maxWait/time.Second))) * time.Second)
		}
		if at, err := http.ParseTime(after); err == nil {
			return limited(at.Sub(now))
		}
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return limited(time.Unix(reset, 0).Sub(now) + time.Second)
		}
	}
	return 0
}

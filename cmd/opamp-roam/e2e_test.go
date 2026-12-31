package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-telemetry/opamp-go/client"
	"github.com/open-telemetry/opamp-go/client/types"
	"github.com/open-telemetry/opamp-go/protobufs"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/gittest"
	"github.com/code6x/opamp-roam/internal/status"
)

const (
	tokenA = "e2e-SECRET-token-of-phone-a"
	tokenB = "e2e-SECRET-token-of-phone-b"
)

const serverConfig = `
version: 1
listen: 127.0.0.1:0
status_listen: 127.0.0.1:0
state_dir: %[1]s/state
tokens_dir: %[1]s/tokens
source:
  git: {url: "%[2]s", branch: main, dir: configs}
profiles:
  android:
    files:
      - {file: config.json, type: application/json, merge: true, allow: [battery_save, name, collectors.*.enabled]}
agents:
  phone-a: {profile: android, groups: [phones]}
  phone-b: {profile: android}
`

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testServer is the whole program with a real git repo.
type testServer struct {
	t         *testing.T
	repo      *gittest.Repo
	cfg       *config.Config
	log       safeBuffer
	statusURL string
	stop      func()
}

func newServer(t *testing.T) *testServer {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "tokens"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"phone-a": tokenA, "phone-b": tokenB} {
		if err := os.WriteFile(filepath.Join(dir, "tokens", name), []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repo := gittest.New(t)
	cfg, err := config.Parse(fmt.Appendf(nil, serverConfig, dir, repo.URL()))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Source.Poll = 50 * time.Millisecond
	return &testServer{t: t, repo: repo, cfg: cfg}
}

// start keeps the ports for the next start, so the agents find the server again.
func (s *testServer) start() {
	s.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- serve(ctx, s.cfg, newLogger(&s.log), func(opampAddr, statusAddr string) {
			s.cfg.Listen, s.cfg.StatusListen = opampAddr, statusAddr
			s.statusURL = "http://" + statusAddr + "/status"
			close(ready)
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		s.t.Fatalf("the server does not start: %v", err)
	}
	var once sync.Once
	s.stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					s.t.Errorf("the server stopped with an error: %v", err)
				}
			case <-time.After(20 * time.Second):
				s.t.Error("the server does not stop")
			}
		})
	}
	s.t.Cleanup(func() {
		s.stop()
		if strings.Contains(s.log.String(), "SECRET") {
			s.t.Errorf("the log has a token:\n%s", &s.log)
		}
	})
}

func (s *testServer) view() (view status.View) {
	s.t.Helper()
	response, err := http.Get(s.statusURL)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	if err := json.NewDecoder(response.Body).Decode(&view); err != nil {
		s.t.Fatal(err)
	}
	return view
}

func (s *testServer) agent() status.Agent { return s.view().Agents[0] }

// eventually waits until the check is true.
func (s *testServer) eventually(what string, check func() bool) {
	s.t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if check() {
			return
		}
	}
	s.t.Fatalf("not reached: %s\nagent: %+v\nlog:\n%s", what, s.agent(), &s.log)
}

func (s *testServer) waitFor(state agents.State, revision string) {
	s.t.Helper()
	s.eventually(string(state)+" with "+revision, func() bool {
		a := s.agent()
		return a.State == state && a.Wanted.Revision == revision
	})
}

// testAgent is a phone. It refuses a config with the word "bad", and keeps its status like a real one.
type testAgent struct {
	server   *testServer
	webSock  bool
	tls      *tls.Config
	uid      types.InstanceUid
	client   client.OpAMPClient
	mu       sync.Mutex
	received []string
	saved    *protobufs.RemoteConfigStatus
}

type constantBackoff struct{}

func (constantBackoff) NextBackOff() time.Duration { return 50 * time.Millisecond }

func (a *testAgent) start() {
	t := a.server.t
	t.Helper()
	header := http.Header{}
	scheme := "http://"
	if a.webSock {
		scheme = "ws://"
		header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("phone-a:"+tokenA)))
		a.client = client.NewWebSocket(nil)
	} else {
		header.Set("Authorization", "Bearer "+tokenA)
		a.client = client.NewHTTP(nil)
	}
	if a.tls != nil {
		scheme = strings.Replace(scheme, "://", "s://", 1)
	}
	_, _ = rand.Read(a.uid[:])
	capabilities := protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsRemoteConfig |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHealth |
		protobufs.AgentCapabilities_AgentCapabilities_ReportsHeartbeat
	version := &protobufs.KeyValue{Key: "service.version", Value: &protobufs.AnyValue{Value: &protobufs.AnyValue_StringValue{StringValue: "1.2.3"}}}
	heartbeat := 50 * time.Millisecond
	a.mu.Lock()
	saved := a.saved
	a.mu.Unlock()
	for _, err := range []error{
		a.client.SetAgentDescription(&protobufs.AgentDescription{IdentifyingAttributes: []*protobufs.KeyValue{version}}),
		a.client.SetHealth(&protobufs.ComponentHealth{Healthy: true}),
		a.client.SetCapabilities(&capabilities),
		a.client.Start(t.Context(), types.StartSettings{
			OpAMPServerURL:     scheme + a.server.cfg.Listen + a.server.cfg.Path,
			Header:             header,
			TLSConfig:          a.tls,
			InstanceUid:        a.uid,
			RemoteConfigStatus: saved,
			HeartbeatInterval:  &heartbeat,
			EnableCompression:  true,
			BackoffPolicy:      func() types.BackoffPolicy { return constantBackoff{} },
			Callbacks: types.Callbacks{OnMessage: func(_ context.Context, msg *types.MessageData) {
				if msg.RemoteConfig != nil {
					a.take(msg.RemoteConfig)
				}
			}},
		}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func (a *testAgent) take(offer *protobufs.AgentRemoteConfig) {
	body := string(offer.Config.ConfigMap[""].Body)
	result := &protobufs.RemoteConfigStatus{LastRemoteConfigHash: offer.ConfigHash,
		Status: protobufs.RemoteConfigStatuses_RemoteConfigStatuses_APPLIED}
	if strings.Contains(body, "bad") {
		result.Status, result.ErrorMessage = protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED, "this name\nis bad"
	}
	a.mu.Lock()
	a.received = append(a.received, body)
	a.saved = result
	a.mu.Unlock()
	if err := a.client.SetRemoteConfigStatus(result); err != nil {
		a.server.t.Error(err)
	}
}

func (a *testAgent) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.client.Stop(ctx); err != nil {
		a.server.t.Error(err)
	}
}

// got returns what came since the last call.
func (a *testAgent) got() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	received := a.received
	a.received = nil
	return received
}

func (a *testAgent) want(want ...string) {
	a.server.t.Helper()
	if got := a.got(); !slices.Equal(got, want) {
		a.server.t.Errorf("the agent got %q, want %q", got, want)
	}
}

func TestEndToEnd(t *testing.T) {
	for name, webSocket := range map[string]bool{"WebSocket": true, "HTTP": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			story(t, webSocket)
		})
	}
}

func story(t *testing.T, webSocket bool) {
	const quiet = 300 * time.Millisecond // enough for some polls of git and of the agent
	s := newServer(t)
	commit := func(body string) string {
		return s.repo.Commit(map[string]string{"configs/android/groups/phones/config.json": body})
	}
	first := s.repo.Commit(map[string]string{
		"configs/android/base/config.json": `{"battery_save": false, "collectors": {"cpu": {"enabled": true}}}`, "README.md": "x"})
	s.start()
	phone := &testAgent{server: s, webSock: webSocket}
	phone.start()
	defer func() { phone.stop() }()

	s.waitFor(agents.Active, first)
	phone.want(`{"battery_save":false,"collectors":{"cpu":{"enabled":true}}}`)
	if a := s.agent(); a.Running != a.Wanted || !a.Connected || a.Version != "1.2.3" || a.Healthy == nil || !*a.Healthy {
		t.Errorf("agent: %+v", a)
	}

	// A new commit.
	second := commit(`{"battery_save": true}`)
	s.waitFor(agents.Active, second)
	phone.want(`{"battery_save":true,"collectors":{"cpu":{"enabled":true}}}`)

	// A commit that changes nothing for this agent.
	other := s.repo.Commit(map[string]string{"configs/android/agents/phone-b/config.json": `{"name": "b"}`, "configs/README.md": "x"})
	s.eventually("the other commit", func() bool { return s.view().Source.Revision == other })
	time.Sleep(quiet)
	phone.want()
	if a := s.agent(); a.Wanted.Revision != second || a.State != agents.Active {
		t.Errorf("agent: %+v", a)
	}

	// A bad commit: one agent has a key that is not allowed, so no agent gets anything.
	bad := s.repo.Commit(map[string]string{
		"configs/android/base/config.json":           `{"battery_save": false}`,
		"configs/android/agents/phone-b/config.json": `{"opamp": {"endpoint": "https://example.com"}}`})
	s.eventually("the bad commit", func() bool { return s.view().Source.RefusedRevision == bad })
	time.Sleep(quiet)
	phone.want()
	if view := s.view(); view.Source.Revision != other || !strings.Contains(view.Source.RefusedReason, "opamp.endpoint is not allowed") {
		t.Errorf("source: %+v", view.Source)
	}

	// The agent refuses a config that git and the server find good.
	s.repo.Commit(map[string]string{"configs/android/agents/phone-b/config.json": `{}`,
		"configs/android/base/config.json": `{"battery_save": false}`})
	refused := commit(`{"name": "bad"}`)
	s.waitFor(agents.Refused, refused)
	time.Sleep(quiet)
	if got := phone.got(); len(got) == 0 || got[len(got)-1] != `{"battery_save":false,"name":"bad"}` || len(got) > 2 {
		t.Errorf("the agent got %q", got)
	}
	if a := s.agent(); a.Reason != "this name is bad" || a.Running.Revision == refused {
		t.Errorf("agent: %+v", a)
	}

	// The agent is away. It comes back and gets the newest config only.
	phone.stop()
	if webSocket {
		s.eventually("the agent is away", func() bool { return !s.agent().Connected })
	}
	commit(`{"name": "in between"}`)
	s.eventually("the one in between", func() bool { return s.agent().State == agents.Waiting })
	newest := commit(`{"name": "newest"}`)
	s.waitFor(agents.Waiting, newest)
	phone.start()
	s.waitFor(agents.Active, newest)
	phone.want(`{"battery_save":false,"name":"newest"}`)

	// The server starts again while git is down.
	s.stop()
	hidden := s.repo.Dir + ".hidden"
	if err := os.Rename(s.repo.Dir, hidden); err != nil {
		t.Fatal(err)
	}
	s.start()
	s.eventually("the saved revision", func() bool {
		view := s.view()
		return view.Source.Revision == newest && view.Source.SourceError != "" && view.Agents[0].Connected
	})
	time.Sleep(quiet)
	phone.want()
	if a := s.agent(); a.State != agents.Active || a.Running.Revision != newest {
		t.Errorf("agent: %+v", a)
	}

	// Git is back.
	if err := os.Rename(hidden, s.repo.Dir); err != nil {
		t.Fatal(err)
	}
	last := commit(`{"name": "last"}`)
	s.waitFor(agents.Active, last)
	phone.want(`{"battery_save":false,"name":"last"}`)
	s.eventually("the source works", func() bool { return s.view().Source.SourceError == "" })
	s.stop()
}

// certificate makes a key pair for 127.0.0.1.
func certificate(t *testing.T, dir string) (*config.TLS, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, _ := x509.MarshalPKCS8PrivateKey(key)
	files := &config.TLS{CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
	if err := errors.Join(os.WriteFile(files.CertFile, certPEM, 0o600), os.WriteFile(files.KeyFile, keyPEM, 0o600)); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return files, pool
}

func TestEndToEndWithTLS(t *testing.T) {
	for name, webSocket := range map[string]bool{"WebSocket": true, "HTTP": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newServer(t)
			files, pool := certificate(t, t.TempDir())
			s.cfg.TLS = files
			first := s.repo.Commit(map[string]string{"configs/android/base/config.json": `{"name": "x"}`})
			s.start()
			phone := &testAgent{server: s, webSock: webSocket, tls: &tls.Config{RootCAs: pool}}
			phone.start()
			defer phone.stop()
			s.waitFor(agents.Active, first)
			phone.want(`{"name":"x"}`)
		})
	}
}

func TestStatusCommand(t *testing.T) {
	s := newServer(t)
	commit := s.repo.Commit(map[string]string{"configs/android/base/config.json": `{"name": "x"}`})
	s.start()
	s.waitFor(agents.Waiting, commit)
	var out, errOut bytes.Buffer
	address := strings.TrimSuffix(s.statusURL, "/status")
	for _, url := range []string{address, address + "/", s.statusURL} {
		out.Reset()
		if code := run(t.Context(), []string{"status", "--url", url}, &out, &errOut); code != 0 {
			t.Fatalf("%s: exit code %d: %s", url, code, &errOut)
		}
		if !strings.Contains(out.String(), "phone-a  waiting  no") || !strings.Contains(out.String(), commit[:12]) {
			t.Errorf("%s: output:\n%s", url, &out)
		}
	}
	s.stop()
	if code := run(t.Context(), []string{"status", "--url", s.statusURL}, &out, &errOut); code != 1 {
		t.Errorf("exit code %d without a server", code)
	}
}

// The same files come from another place, so the revision of before means nothing any more.
func TestAnotherSource(t *testing.T) {
	const body = `{"name":"same"}`
	s := newServer(t)
	git := s.cfg.Source
	s.cfg.Source = config.Source{Folder: folder(t, map[string]string{"android/base/config.json": body}), Poll: git.Poll}
	s.start()
	phone := &testAgent{server: s}
	phone.start()
	defer phone.stop()
	s.eventually("the folder", func() bool { return s.agent().State == agents.Active })
	s.stop()

	s.cfg.Source = git
	commit := s.repo.Commit(map[string]string{"configs/android/base/config.json": body})
	s.start()
	s.waitFor(agents.Active, commit)
	if a := s.agent(); a.Running != a.Wanted {
		t.Errorf("agent: %+v", a)
	}
	phone.want(body)
}

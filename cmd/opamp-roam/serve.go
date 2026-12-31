package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/code6x/opamp-roam/internal/agents"
	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/follow"
	"github.com/code6x/opamp-roam/internal/github"
	"github.com/code6x/opamp-roam/internal/opamp"
	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/source"
	"github.com/code6x/opamp-roam/internal/status"
)

const (
	tokensEvery = time.Minute
	stopTimeout = 10 * time.Second
)

func serveCommand(ctx context.Context, args []string, _, stderr io.Writer) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	configFile := flags.String("config", "", "the server config")
	if err := parse(flags, args, stderr, "config"); err != nil {
		return err
	}
	cfg, err := config.Load(*configFile)
	if err != nil {
		return err
	}
	return serve(ctx, cfg, newLogger(stderr), nil)
}

// app is the running server.
type app struct {
	cfg      *config.Config
	log      *slog.Logger
	store    *agents.Store
	tokens   *opamp.Tokens
	opamp    *opamp.Server
	follower *follow.Follower
	github   *github.Sink // nil: off
}

// serve runs until the context ends. Ready, when it is set, gets the addresses of the open ports.
func serve(ctx context.Context, cfg *config.Config, log *slog.Logger, ready func(opampAddr, statusAddr string)) error {
	a, err := newApp(ctx, cfg, log)
	if err != nil {
		return err
	}
	var certificate *tls.Certificate
	if cfg.TLS != nil {
		loaded, err := tls.LoadX509KeyPair(cfg.TLS.CertFile, cfg.TLS.KeyFile)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		certificate = &loaded
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // the server closed it already, if it did run
	statusListener, statusAddr, err := listenStatus(ctx, cfg.StatusListen)
	if err != nil {
		return err
	}
	log.Info("started", "version", versionText(), "listen", listener.Addr(), "tls", certificate != nil, "status_listen", statusAddr)
	if ready != nil {
		ready(listener.Addr().String(), statusAddr)
	}
	return a.run(ctx, listener, certificate, statusListener)
}

func listenStatus(ctx context.Context, address string) (net.Listener, string, error) {
	if address == "" {
		return nil, "", nil
	}
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err != nil {
		return nil, "", err
	}
	return listener, listener.Addr().String(), nil
}

func newApp(ctx context.Context, cfg *config.Config, log *slog.Logger) (*app, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("state_dir: %w", err)
	}
	var src source.Source = source.NewFolder(cfg.Source.Folder)
	if cfg.Source.Git != nil {
		if err := source.CheckGit(ctx); err != nil {
			return nil, err
		}
		src = source.NewGit(*cfg.Source.Git, cfg.StateDir)
	}
	names := slices.Collect(maps.Keys(cfg.Agents))
	a := &app{cfg: cfg, log: log}
	a.store = agents.NewStore(cfg.StateDir, cfg.Source.Origin(), names, log)
	a.tokens = opamp.NewTokens(cfg.TokensDir, names, log)
	var err error
	if a.opamp, err = opamp.New(cfg.Path, a.store, a.tokens, log); err != nil {
		return nil, err
	}
	a.follower = follow.New(cfg, src, versionText(), log, func(revision string, configs map[string]*render.Config) {
		a.store.Publish(revision, configs)
		a.opamp.Push()
	})
	if sink := cfg.Sinks.GitHub; sink != nil {
		a.github = github.New(sink.Repository, sink.TokenFile, cfg.StateDir, a.store, log)
	}
	return a, nil
}

func (a *app) run(ctx context.Context, listener net.Listener, certificate *tls.Certificate, statusListener net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 2)
	var servers, workers sync.WaitGroup
	servers.Go(func() { failed <- a.opamp.Serve(listener, certificate) })
	statusServer := &http.Server{
		Handler:           status.Handler(a.view),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		ErrorLog:          slog.NewLogLogger(a.log.Handler(), slog.LevelDebug),
	}
	if statusListener != nil {
		servers.Go(func() { failed <- statusServer.Serve(statusListener) })
	}
	workers.Go(func() { a.follower.Run(ctx) })
	workers.Go(func() { a.readTokens(ctx) })
	if a.github != nil {
		workers.Go(func() { a.github.Run(ctx) })
	}
	// The state is saved last, when no agent can change it any more.
	saving, stopSaving := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSaving()
	saved := make(chan struct{})
	go func() { a.store.Run(saving); close(saved) }()

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	cancel()
	a.log.Info("stopping")
	grace, stop := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
	defer stop()
	err = errors.Join(err, a.opamp.Stop(grace), statusServer.Shutdown(grace))
	servers.Wait()
	workers.Wait()
	stopSaving()
	<-saved
	return err
}

// readTokens makes a new token work without a restart.
func (a *app) readTokens(ctx context.Context) {
	every := time.NewTicker(tokensEvery)
	defer every.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-every.C:
			a.opamp.Drop(a.tokens.Reload())
		}
	}
}

func (a *app) view() status.View {
	now := time.Now()
	view := status.View{
		Version:     versionText(),
		Source:      a.follower.Status(),
		Offers:      a.opamp.Offers.Load(),
		WrongLogins: a.opamp.WrongLogins.Load(),
		Agents:      []status.Agent{},
	}
	if a.github != nil {
		view.GitHubError = a.github.Problem()
	}
	for _, agent := range a.store.List() {
		view.Agents = append(view.Agents, status.NewAgent(&agent, a.cfg.Agents[agent.Name].Profile, now))
	}
	return view
}

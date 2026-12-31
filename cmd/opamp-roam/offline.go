package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/code6x/opamp-roam/internal/config"
	"github.com/code6x/opamp-roam/internal/diff"
	"github.com/code6x/opamp-roam/internal/render"
	"github.com/code6x/opamp-roam/internal/source"
	"github.com/code6x/opamp-roam/internal/status"
	"github.com/code6x/opamp-roam/internal/text"
)

// maxErrorText is under the limit of GitHub for a comment.
const maxErrorText = 30000

func checkCommand(_ context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("check", flag.ContinueOnError)
	configFile := flags.String("config", "", "the server config")
	dir := flags.String("dir", "", "the followed folder")
	if err := parse(flags, args, stderr, "config"); err != nil {
		return err
	}
	cfg, err := config.Load(*configFile)
	if err != nil {
		return err
	}
	if *dir == "" {
		fmt.Fprintln(stdout, "The server config is good.")
		return nil
	}
	configs, err := renderFolder(cfg, *dir)
	if err != nil {
		return err
	}
	with := 0
	for _, c := range configs {
		if c.Hash != "" {
			with++
		}
	}
	fmt.Fprintf(stdout, "The server config and the folder are good: %d agents, %d with a config.\n", len(configs), with)
	return nil
}

func renderFolder(cfg *config.Config, dir string) (map[string]*render.Config, error) {
	snap, err := source.ReadFolder(dir)
	if err != nil {
		return nil, err
	}
	return render.Render(cfg, snap.Files)
}

func diffCommand(_ context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("diff", flag.ContinueOnError)
	configFile := flags.String("config", "", "the server config")
	oldConfigFile := flags.String("old-config", "", "the server config of before, when it changed too")
	oldDir := flags.String("old", "", "the followed folder of before")
	newDir := flags.String("new", "", "the followed folder with the change")
	markdown := flags.Bool("markdown", false, "write a comment for a pull request")
	if err := parse(flags, args, stderr, "config", "old", "new"); err != nil {
		return err
	}
	if *oldConfigFile == "" {
		*oldConfigFile = *configFile
	}
	after, err := loadAndRender(*configFile, *newDir)
	if err != nil {
		// The comment must say it too: a person may not look into the log of the CI run.
		if *markdown {
			fmt.Fprintf(stdout, "**This change is not good. The server would not use it.**\n\n%s\n", diff.Fence("text", text.Cut(err.Error(), maxErrorText)))
		}
		return err
	}
	before, err := loadAndRender(*oldConfigFile, *oldDir)
	if err != nil {
		fmt.Fprintln(stdout, "The state of before is not good, so all is shown as new.")
		fmt.Fprintln(stdout)
		fmt.Fprintln(stderr, "opamp-roam: the state of before:", err)
	}
	changes := diff.Compare(before, after)
	if *markdown {
		_, err = io.WriteString(stdout, diff.Markdown(changes))
	} else {
		_, err = io.WriteString(stdout, diff.Text(changes))
	}
	return err
}

func loadAndRender(configFile, dir string) (map[string]*render.Config, error) {
	cfg, err := config.Load(configFile)
	if err != nil {
		return nil, err
	}
	return renderFolder(cfg, dir)
}

func statusCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	address := flags.String("url", "http://127.0.0.1:4321", "the address of status_listen, or of its page /status")
	if err := parse(flags, args, stderr, "url"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, *address, nil)
	if err != nil {
		return errors.New("--url is not a URL")
	}
	if request.URL.Path == "" || request.URL.Path == "/" {
		request.URL.Path = "/status"
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", response.Status)
	}
	var view status.View
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&view); err != nil {
		return fmt.Errorf("this is not the status of opamp-roam: %w", err)
	}
	return status.Table(stdout, view, time.Now())
}

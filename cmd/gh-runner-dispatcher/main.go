// Command gh-runner-dispatcher starts a just-in-time GitHub Actions runner in a
// fresh Docker container for every queued job and removes it afterwards.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/config"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/dispatch"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/docker"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/server"
)

func main() {
	path := flag.String("config", os.Getenv("CONFIG"), "path to the JSON config file")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(*path, log); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(path string, log *slog.Logger) error {
	cfg, err := config.Load(path, os.Getenv)
	if err != nil {
		return err
	}
	app, err := ghapp.LoadApp(cfg.StateDir)
	if err != nil {
		return err
	}
	gh := ghapp.NewClient(app)
	launch := &docker.Launcher{
		JobsDir: cfg.JobsDir, RunnerDist: cfg.RunnerDist, ToolCache: cfg.ToolCache,
		ExtraArgs: cfg.DockerArgs, Exec: docker.RealExec,
	}
	d := dispatch.New(gh, launch, cfg.Images, cfg.MaxJobs, time.Duration(cfg.IdleTimeout), log)
	owners := map[string]bool{}
	for _, o := range cfg.Owners {
		owners[strings.ToLower(o)] = true
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := adopt(ctx, d, launch); err != nil {
		return err
	}

	srv := &server.Server{
		Queue: d, GitHub: gh, Owners: owners, Images: cfg.Images, PublicURL: cfg.PublicURL,
		AppName: cfg.AppName, SetupToken: cfg.SetupToken, Log: log,
		SaveApp: func(a *ghapp.App) error { return ghapp.SaveApp(cfg.StateDir, a) },
	}
	httpSrv := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	go d.Run(ctx)
	go reconcileLoop(ctx, d, gh, owners, time.Duration(cfg.ReconcileInterval), log)
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdown); err != nil {
			log.Error("http shutdown", "err", err)
		}
	}()
	log.Info("listening", "addr", cfg.Listen, "app_registered", app != nil)
	if err := httpSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// adopt takes over the containers of a previous process: running ones keep
// their slot until they exit, finished ones are removed.
func adopt(ctx context.Context, d *dispatch.Dispatcher, l *docker.Launcher) error {
	names, err := l.Existing(ctx)
	if err != nil {
		return fmt.Errorf("list leftover containers: %w", err)
	}
	for _, n := range names {
		d.Adopt(ctx, n, l.JobDir(n))
	}
	return nil
}

func reconcileLoop(ctx context.Context, d *dispatch.Dispatcher, gh *ghapp.Client, owners map[string]bool, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if gh.App() != nil {
			n, err := d.Reconcile(ctx, gh, owners)
			if err != nil {
				log.Error("reconcile", "err", err)
			} else if n > 0 {
				log.Info("reconcile queued lost jobs", "count", n)
			}
			d.PruneSeen(24 * time.Hour)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

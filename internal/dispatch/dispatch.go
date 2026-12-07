// Package dispatch starts one just-in-time runner container per queued job and
// keeps at most MaxJobs of them running at the same time.
package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/webhook"
)

// API is the part of the GitHub API a job needs.
type API interface {
	JobStatus(ctx context.Context, inst int64, repo string, job int64) (string, error)
	Run(ctx context.Context, inst int64, repo string, run int64) (ghapp.RunInfo, error)
	JITConfig(ctx context.Context, inst int64, repo, name, label, workFolder string) (ghapp.JITRunner, error)
	RunnerBusy(ctx context.Context, inst int64, repo string, runner int64) (busy, exists bool, err error)
	DeleteRunner(ctx context.Context, inst int64, repo string, runner int64) error
}

// Launcher runs runner containers.
type Launcher interface {
	// Prepare creates the job directory with a copy of the runner and returns it.
	Prepare(name string) (dir string, err error)
	Start(ctx context.Context, name, image, dir, jitConfig string) error
	// Wait blocks until the container exits.
	Wait(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	// Collect moves the tool versions a finished job installed into the
	// shared store and returns them.
	Collect(dir string) ([]string, error)
	// Remove deletes the container and the job directory.
	Remove(ctx context.Context, name, dir string) error
}

// Dispatcher owns the queue and the running slots.
type Dispatcher struct {
	API         API
	Launch      Launcher
	Images      map[string]string
	IdleTimeout time.Duration
	Log         *slog.Logger

	slots chan struct{}
	queue chan webhook.Job

	mu      sync.Mutex
	seen    map[int64]time.Time
	requeue map[int64]int
}

// maxRequeue bounds how often a job that still waits after its runner exited
// gets another runner at once. A runner that dies at start leaves its job
// waiting too; past the bound only the reconcile pass retries it.
const maxRequeue = 3

// New returns a dispatcher with maxJobs slots.
func New(api API, l Launcher, images map[string]string, maxJobs int, idle time.Duration, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		API: api, Launch: l, Images: images, IdleTimeout: idle, Log: log,
		slots:   make(chan struct{}, maxJobs),
		queue:   make(chan webhook.Job, 4096),
		seen:    map[int64]time.Time{},
		requeue: map[int64]int{},
	}
}

// Enqueue adds a job unless it was seen before. It reports whether the job was
// added.
func (d *Dispatcher) Enqueue(j webhook.Job) bool {
	d.mu.Lock()
	if _, dup := d.seen[j.ID]; dup {
		d.mu.Unlock()
		return false
	}
	d.seen[j.ID] = time.Now()
	d.mu.Unlock()
	select {
	case d.queue <- j:
		return true
	default:
		d.forget(j.ID)
		d.Log.Error("queue full, job left for the next reconcile", "job", j.ID, "repo", j.Repo)
		return false
	}
}

func (d *Dispatcher) forget(id int64) {
	d.mu.Lock()
	delete(d.seen, id)
	d.mu.Unlock()
}

// PruneSeen drops remembered job IDs older than age.
func (d *Dispatcher) PruneSeen(age time.Duration) {
	cutoff := time.Now().Add(-age)
	d.mu.Lock()
	for id, t := range d.seen {
		if t.Before(cutoff) {
			delete(d.seen, id)
		}
	}
	for id := range d.requeue {
		if _, ok := d.seen[id]; !ok {
			delete(d.requeue, id)
		}
	}
	d.mu.Unlock()
}

// Run takes jobs from the queue until ctx ends. Each job waits for a free slot.
func (d *Dispatcher) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-d.queue:
			select {
			case d.slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-d.slots }()
				d.handle(ctx, j)
			}()
		}
	}
}

// Adopt counts a container that outlived a restart against the slots and
// cleans it up when it exits.
func (d *Dispatcher) Adopt(ctx context.Context, name, dir string) {
	go func() {
		d.slots <- struct{}{}
		defer func() { <-d.slots }()
		if err := d.Launch.Wait(ctx, name); err != nil {
			d.Log.Error("wait adopted container", "name", name, "err", err)
		}
		d.collect(dir, d.Log.With("name", name))
		if err := d.Launch.Remove(context.WithoutCancel(ctx), name, dir); err != nil {
			d.Log.Error("remove adopted container", "name", name, "err", err)
		}
	}()
}

func (d *Dispatcher) handle(ctx context.Context, j webhook.Job) {
	log := d.Log.With("job", j.ID, "repo", j.Repo, "label", j.Label)
	start, err := d.shouldStart(ctx, j)
	if err != nil {
		log.Error("check job", "err", err)
		d.forget(j.ID)
		return
	}
	if !start {
		return
	}
	if err := d.runJob(ctx, j, log); err != nil {
		log.Error("run job", "err", err)
		d.forget(j.ID)
		return
	}
	d.requeueIfStillQueued(context.WithoutCancel(ctx), j, log)
}

// requeueIfStillQueued gives a job that still waits after its runner exited
// another runner at once: a JIT runner takes any queued job of its repository
// and label, so it may have run another one.
func (d *Dispatcher) requeueIfStillQueued(ctx context.Context, j webhook.Job, log *slog.Logger) {
	status, err := d.API.JobStatus(ctx, j.InstallationID, j.Repo, j.ID)
	if err != nil {
		log.Error("check job after runner exit", "err", err)
		d.forget(j.ID)
		return
	}
	d.mu.Lock()
	if status != "queued" {
		delete(d.requeue, j.ID)
		d.mu.Unlock()
		return
	}
	d.requeue[j.ID]++
	n := d.requeue[j.ID]
	d.mu.Unlock()
	d.forget(j.ID)
	if n > maxRequeue {
		log.Warn("job still queued after its runner exited, left for the next reconcile", "runners", n)
		return
	}
	log.Info("job still queued after its runner exited, starting another runner", "attempt", n)
	d.Enqueue(j)
}

// shouldStart refuses a job that no longer waits and a job of a pull request
// from a fork, whose code must never reach this host.
func (d *Dispatcher) shouldStart(ctx context.Context, j webhook.Job) (bool, error) {
	status, err := d.API.JobStatus(ctx, j.InstallationID, j.Repo, j.ID)
	if err != nil {
		return false, err
	}
	if status != "queued" {
		d.Log.Info("job no longer queued", "job", j.ID, "status", status)
		return false, nil
	}
	run, err := d.API.Run(ctx, j.InstallationID, j.Repo, j.RunID)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(run.HeadRepo, run.Repo) {
		d.Log.Warn("refusing job from a fork", "job", j.ID, "repo", run.Repo, "head", run.HeadRepo, "event", run.Event)
		return false, nil
	}
	return true, nil
}

func (d *Dispatcher) runJob(ctx context.Context, j webhook.Job, log *slog.Logger) error {
	name := fmt.Sprintf("ghr-%d", j.ID)
	dir, err := d.Launch.Prepare(name)
	if err != nil {
		return fmt.Errorf("prepare: %w", err)
	}
	cleanCtx := context.WithoutCancel(ctx)
	defer func() {
		if err := d.Launch.Remove(cleanCtx, name, dir); err != nil {
			log.Error("remove container", "err", err)
		}
	}()
	jit, err := d.API.JITConfig(ctx, j.InstallationID, j.Repo, name, j.Label, dir+"/work")
	if err != nil {
		return fmt.Errorf("jit config: %w", err)
	}
	defer func() {
		if err := d.API.DeleteRunner(cleanCtx, j.InstallationID, j.Repo, jit.ID); err != nil {
			log.Error("delete runner", "runner", jit.ID, "err", err)
		}
	}()
	if err := d.Launch.Start(ctx, name, d.Images[j.Label], dir, jit.Encoded); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	log.Info("runner started", "name", name, "runner", jit.ID)
	stopIdle := d.watchIdle(ctx, j, name, jit.ID, log)
	defer stopIdle()
	if err := d.Launch.Wait(ctx, name); err != nil {
		return fmt.Errorf("wait: %w", err)
	}
	log.Info("runner finished", "name", name)
	d.collect(dir, log)
	return nil
}

// collect promotes the job's new tool versions; a failure only costs the next
// job a download, so it is logged and the job still counts as done.
func (d *Dispatcher) collect(dir string, log *slog.Logger) {
	promoted, err := d.Launch.Collect(dir)
	if err != nil {
		log.Error("collect tools", "err", err)
	}
	if len(promoted) > 0 {
		log.Info("tools cached", "versions", promoted)
	}
}

// watchIdle stops a runner that got no job within IdleTimeout, for example
// because the job was cancelled or another runner of the repo took it.
func (d *Dispatcher) watchIdle(ctx context.Context, j webhook.Job, name string, runner int64, log *slog.Logger) func() {
	t := time.AfterFunc(d.IdleTimeout, func() {
		busy, exists, err := d.API.RunnerBusy(ctx, j.InstallationID, j.Repo, runner)
		if err != nil {
			log.Error("idle check", "err", err)
			return
		}
		if busy || !exists {
			return
		}
		log.Warn("runner idle, stopping", "name", name)
		if err := d.Launch.Stop(ctx, name); err != nil {
			log.Error("stop idle runner", "err", err)
		}
	})
	return func() { t.Stop() }
}

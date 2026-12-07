package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/webhook"
)

type fakeAPI struct {
	mu       sync.Mutex
	status   string
	run      ghapp.RunInfo
	jitErr   error
	jits     int
	deleted  []int64
	busyResp bool
	done     map[int64]bool
}

// finish marks the job of runner name as run, the way GitHub reports a job
// its runner took.
func (f *fakeAPI) finish(name string) {
	var id int64
	if _, err := fmt.Sscanf(name, "ghr-%d", &id); err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		f.done = map[int64]bool{}
	}
	f.done[id] = true
}

func (f *fakeAPI) JobStatus(_ context.Context, _ int64, _ string, id int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done[id] {
		return "completed", nil
	}
	return f.status, nil
}
func (f *fakeAPI) Run(context.Context, int64, string, int64) (ghapp.RunInfo, error) {
	return f.run, nil
}
func (f *fakeAPI) JITConfig(_ context.Context, _ int64, _, _, _, _ string) (ghapp.JITRunner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.jitErr != nil {
		return ghapp.JITRunner{}, f.jitErr
	}
	f.jits++
	return ghapp.JITRunner{ID: int64(100 + f.jits), Encoded: "enc"}, nil
}
func (f *fakeAPI) RunnerBusy(context.Context, int64, string, int64) (bool, bool, error) {
	return f.busyResp, true, nil
}
func (f *fakeAPI) DeleteRunner(_ context.Context, _ int64, _ string, id int64) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, id)
	f.mu.Unlock()
	return nil
}

// fakeLauncher holds every started container until release is closed and
// records the highest number running at once.
type fakeLauncher struct {
	mu        sync.Mutex
	running   int
	peak      int
	started   int
	stopped   []string
	removed   []string
	collected []string
	release   chan struct{}
	waiting   chan string
	onExit    func(name string)
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{release: make(chan struct{}), waiting: make(chan string, 100)}
}

func (l *fakeLauncher) Prepare(name string) (string, error) { return "/jobs/" + name, nil }
func (l *fakeLauncher) Start(context.Context, string, string, string, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started++
	l.running++
	l.peak = max(l.peak, l.running)
	return nil
}
func (l *fakeLauncher) Wait(_ context.Context, name string) error {
	l.waiting <- name
	<-l.release
	if l.onExit != nil {
		l.onExit(name)
	}
	l.mu.Lock()
	l.running--
	l.mu.Unlock()
	return nil
}
func (l *fakeLauncher) Stop(_ context.Context, name string) error {
	l.mu.Lock()
	l.stopped = append(l.stopped, name)
	l.mu.Unlock()
	return nil
}
func (l *fakeLauncher) Collect(dir string) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.collected = append(l.collected, dir)
	return nil, nil
}
func (l *fakeLauncher) Remove(_ context.Context, name, _ string) error {
	l.mu.Lock()
	l.removed = append(l.removed, name)
	l.mu.Unlock()
	return nil
}

var images = map[string]string{"gh-runner": "img:24.04"}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func job(id int64) webhook.Job {
	return webhook.Job{ID: id, RunID: 1, InstallationID: 1, Repo: "octo/app", Owner: "octo", Label: "gh-runner"}
}

func ownRun() ghapp.RunInfo {
	return ghapp.RunInfo{Event: "push", Repo: "octo/app", HeadRepo: "octo/app"}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 3s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The owner chose 2 concurrent jobs: a third job must wait for a free slot.
func TestRunNeverExceedsMaxJobs(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun()}
	l := newFakeLauncher()
	l.onExit = api.finish
	d := New(api, l, images, 2, time.Hour, quietLog())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)
	for id := int64(1); id <= 5; id++ {
		d.Enqueue(job(id))
	}
	<-l.waiting
	<-l.waiting
	time.Sleep(50 * time.Millisecond) // give a wrong implementation time to start a third
	l.mu.Lock()
	started, peak := l.started, l.peak
	l.mu.Unlock()
	if started != 2 || peak != 2 {
		t.Fatalf("started=%d peak=%d while 2 slots are busy, want 2 and 2", started, peak)
	}
	close(l.release)
	waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.removed) == 5 })
	if l.peak != 2 {
		t.Fatalf("peak=%d, want 2", l.peak)
	}
}

func TestEnqueueRefusesASeenJob(t *testing.T) {
	d := New(&fakeAPI{}, newFakeLauncher(), images, 2, time.Hour, quietLog())
	if !d.Enqueue(job(7)) {
		t.Fatal("first enqueue refused")
	}
	if d.Enqueue(job(7)) {
		t.Fatal("the same job was queued twice")
	}
}

// A pull request from a fork runs code its author controls; it must never get
// a runner on this host, whatever its workflow file says.
func TestForkPullRequestGetsNoRunner(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ghapp.RunInfo{Event: "pull_request", Repo: "octo/app", HeadRepo: "mallory/app"}}
	l := newFakeLauncher()
	close(l.release) // a wrongly started container must not block the test
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.handle(context.Background(), job(1))
	if api.jits != 0 || l.started != 0 {
		t.Fatalf("fork job got a runner: jit=%d started=%d", api.jits, l.started)
	}
}

func TestJobThatNoLongerWaitsGetsNoRunner(t *testing.T) {
	api := &fakeAPI{status: "completed", run: ownRun()}
	l := newFakeLauncher()
	close(l.release) // a wrongly started container must not block the test
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.handle(context.Background(), job(1))
	if api.jits != 0 || l.started != 0 {
		t.Fatalf("finished job got a runner: jit=%d started=%d", api.jits, l.started)
	}
}

// After a job the runner registration and the container are both removed, so
// nothing is left idle on GitHub or on the host.
func TestFinishedJobLeavesNothingBehind(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun()}
	l := newFakeLauncher()
	close(l.release)
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.handle(context.Background(), job(9))
	if len(api.deleted) != 1 || api.deleted[0] != 101 {
		t.Errorf("deleted runners %v, want [101]", api.deleted)
	}
	if len(l.removed) != 1 || l.removed[0] != "ghr-9" {
		t.Errorf("removed containers %v, want [ghr-9]", l.removed)
	}
	if len(l.collected) != 1 || l.collected[0] != "/jobs/ghr-9" {
		t.Errorf("collected tools of %v, want [/jobs/ghr-9]", l.collected)
	}
}

func TestFailedRegistrationRemovesTheJobDir(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun(), jitErr: errors.New("403")}
	l := newFakeLauncher()
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.handle(context.Background(), job(4))
	if l.started != 0 || len(l.removed) != 1 {
		t.Fatalf("started=%d removed=%v, want 0 and [ghr-4]", l.started, l.removed)
	}
}

// A job whose runner could not start must not stay remembered for a day: the
// next reconcile pass has to be able to queue it again.
func TestFailedStartLetsReconcileRetry(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun(), jitErr: errors.New("502")}
	l := newFakeLauncher()
	d := New(api, l, images, 2, time.Hour, quietLog())
	if !d.Enqueue(job(4)) {
		t.Fatal("first enqueue refused")
	}
	<-d.queue
	d.handle(context.Background(), job(4))
	if !d.Enqueue(job(4)) {
		t.Fatal("a job whose start failed can never be retried")
	}
}

// A JIT runner takes any queued job of its repository and label. When it ran
// another job, or exited without one, this job still waits and needs a new
// runner from the next reconcile pass.
func TestJobStillQueuedAfterTheRunnerExitsIsRetried(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun()}
	l := newFakeLauncher()
	close(l.release)
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.Enqueue(job(6))
	<-d.queue
	d.handle(context.Background(), job(6))
	select {
	case got := <-d.queue:
		if got.ID != 6 {
			t.Fatalf("queued job %d, want 6", got.ID)
		}
	default:
		t.Fatal("a job left waiting after its runner exited did not get another runner")
	}
}

// A runner that dies at start leaves its job waiting as well. Restarting it at
// once must stop after maxRequeue runners, or a broken image registers JIT
// runners in a tight loop.
func TestRunnerThatKeepsExitingIsNotRestartedForever(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun()}
	l := newFakeLauncher()
	close(l.release)
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.Enqueue(job(7))
	for range 10 {
		select {
		case j := <-d.queue:
			d.handle(context.Background(), j)
		default:
		}
	}
	if api.jits != 1+maxRequeue {
		t.Fatalf("%d runners registered, want %d", api.jits, 1+maxRequeue)
	}
	if len(d.queue) != 0 {
		t.Fatal("job still queued after the bound")
	}
	if !d.Enqueue(job(7)) {
		t.Fatal("reconcile can no longer queue the job after the bound")
	}
}

func TestFinishedJobIsNotRetried(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun()}
	l := newFakeLauncher()
	d := New(api, l, images, 2, time.Hour, quietLog())
	d.Enqueue(job(8))
	<-d.queue
	done := make(chan struct{})
	go func() { d.handle(context.Background(), job(8)); close(done) }()
	<-l.waiting
	api.mu.Lock()
	api.status = "completed"
	api.mu.Unlock()
	close(l.release)
	<-done
	if d.Enqueue(job(8)) {
		t.Fatal("a completed job was queued again")
	}
}

// A runner that got no job within the idle timeout is stopped.
func TestIdleRunnerIsStopped(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun(), busyResp: false}
	l := newFakeLauncher()
	d := New(api, l, images, 2, 20*time.Millisecond, quietLog())
	done := make(chan struct{})
	go func() { d.handle(context.Background(), job(3)); close(done) }()
	waitFor(t, func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.stopped) == 1 })
	close(l.release)
	<-done
}

func TestBusyRunnerIsNotStopped(t *testing.T) {
	api := &fakeAPI{status: "queued", run: ownRun(), busyResp: true}
	l := newFakeLauncher()
	d := New(api, l, images, 2, 10*time.Millisecond, quietLog())
	done := make(chan struct{})
	go func() { d.handle(context.Background(), job(3)); close(done) }()
	time.Sleep(80 * time.Millisecond)
	close(l.release)
	<-done
	if len(l.stopped) != 0 {
		t.Fatalf("busy runner stopped: %v", l.stopped)
	}
}

type fakeLister struct {
	insts []ghapp.Installation
	repos map[int64][]string
	jobs  map[string][]ghapp.QueuedJob
}

func (f fakeLister) Installations(context.Context) ([]ghapp.Installation, error) { return f.insts, nil }
func (f fakeLister) InstallationRepos(_ context.Context, id int64) ([]string, error) {
	return f.repos[id], nil
}
func (f fakeLister) QueuedJobs(_ context.Context, _ int64, repo string) ([]ghapp.QueuedJob, error) {
	return f.jobs[repo], nil
}

func TestReconcileQueuesOnlyOwnServedJobsOnce(t *testing.T) {
	l := fakeLister{
		insts: []ghapp.Installation{{ID: 1, Account: "Octo"}, {ID: 2, Account: "stranger"}},
		repos: map[int64][]string{1: {"Octo/app"}, 2: {"stranger/x"}},
		jobs: map[string][]ghapp.QueuedJob{
			"Octo/app": {
				{ID: 1, Labels: []string{"gh-runner"}},
				{ID: 2, Labels: []string{"ubuntu-latest"}},
			},
			"stranger/x": {{ID: 3, Labels: []string{"gh-runner"}}},
		},
	}
	d := New(&fakeAPI{}, newFakeLauncher(), images, 2, time.Hour, quietLog())
	owners := map[string]bool{"octo": true}
	n, err := d.Reconcile(context.Background(), l, owners)
	if err != nil || n != 1 {
		t.Fatalf("first pass: n=%d err=%v, want 1", n, err)
	}
	if n, _ := d.Reconcile(context.Background(), l, owners); n != 0 {
		t.Fatalf("second pass queued %d again, want 0", n)
	}
}

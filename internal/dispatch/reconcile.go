package dispatch

import (
	"context"
	"fmt"
	"strings"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/webhook"
)

// Lister finds queued jobs without webhooks.
type Lister interface {
	Installations(ctx context.Context) ([]ghapp.Installation, error)
	InstallationRepos(ctx context.Context, inst int64) ([]string, error)
	QueuedJobs(ctx context.Context, inst int64, repo string) ([]ghapp.QueuedJob, error)
}

// Accepts reports whether a job of owner with labels is served, and with which
// label. The webhook handler and the reconcile pass share this rule.
func Accepts(owners map[string]bool, images map[string]string, owner string, labels []string) (string, bool) {
	if !owners[strings.ToLower(owner)] {
		return "", false
	}
	return webhook.MatchLabel(labels, images)
}

// Reconcile enqueues every queued job of the installations of allowed owners
// that a lost webhook left without a runner. It returns how many it added.
func (d *Dispatcher) Reconcile(ctx context.Context, l Lister, owners map[string]bool) (int, error) {
	insts, err := l.Installations(ctx)
	if err != nil {
		return 0, fmt.Errorf("list installations: %w", err)
	}
	added := 0
	for _, inst := range insts {
		if !owners[strings.ToLower(inst.Account)] {
			continue
		}
		n, err := d.reconcileInstallation(ctx, l, owners, inst)
		added += n
		if err != nil {
			return added, err
		}
	}
	return added, nil
}

func (d *Dispatcher) reconcileInstallation(ctx context.Context, l Lister, owners map[string]bool, inst ghapp.Installation) (int, error) {
	repos, err := l.InstallationRepos(ctx, inst.ID)
	if err != nil {
		return 0, fmt.Errorf("list repos of %s: %w", inst.Account, err)
	}
	added := 0
	for _, repo := range repos {
		jobs, err := l.QueuedJobs(ctx, inst.ID, repo)
		if err != nil {
			return added, fmt.Errorf("queued jobs of %s: %w", repo, err)
		}
		owner, _, _ := strings.Cut(repo, "/")
		for _, qj := range jobs {
			label, ok := Accepts(owners, d.Images, owner, qj.Labels)
			if !ok {
				continue
			}
			j := webhook.Job{ID: qj.ID, RunID: qj.RunID, InstallationID: inst.ID, Repo: repo, Owner: owner, Label: label}
			if d.Enqueue(j) {
				added++
			}
		}
	}
	return added, nil
}

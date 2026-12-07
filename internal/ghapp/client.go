package ghapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNotFound reports a 404 from GitHub.
var ErrNotFound = errors.New("github: not found")

// ErrNoApp reports a call made before the app is registered.
var ErrNoApp = errors.New("github app is not registered yet")

// Client calls the GitHub REST API as the app or one of its installations.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Now     func() time.Time

	app    atomic.Pointer[App]
	mu     sync.Mutex
	tokens map[int64]token
}

type token struct {
	value   string
	expires time.Time
}

// NewClient returns a client for api.github.com.
func NewClient(app *App) *Client {
	c := &Client{
		BaseURL: "https://api.github.com",
		HTTP:    &http.Client{Timeout: 30 * time.Second},
		Now:     time.Now,
		tokens:  map[int64]token{},
	}
	c.app.Store(app)
	return c
}

// SetApp installs the app after registration.
func (c *Client) SetApp(a *App) { c.app.Store(a) }

// App returns the registered app or nil.
func (c *Client) App() *App { return c.app.Load() }

// InstallationToken returns a cached token, refreshed 5 minutes before expiry.
func (c *Client) InstallationToken(ctx context.Context, inst int64) (string, error) {
	c.mu.Lock()
	t, ok := c.tokens[inst]
	c.mu.Unlock()
	if ok && c.Now().Add(5*time.Minute).Before(t.expires) {
		return t.value, nil
	}
	jwt, err := c.appJWT()
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", inst)
	if err := c.do(ctx, http.MethodPost, path, jwt, nil, &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	c.mu.Lock()
	c.tokens[inst] = token{value: out.Token, expires: out.ExpiresAt}
	c.mu.Unlock()
	return out.Token, nil
}

func (c *Client) appJWT() (string, error) {
	a := c.app.Load()
	if a == nil {
		return "", ErrNoApp
	}
	return a.JWT(c.Now())
}

// do sends one request. body is JSON-encoded when not nil; out is decoded when
// not nil. A non-2xx answer is an error that carries the status and the start of
// the body.
func (c *Client) do(ctx context.Context, method, path, auth string, body, out any) error {
	req, err := c.newRequest(ctx, method, path, auth, body)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if cerr := resp.Body.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close body: %w", cerr))
	}
	if err != nil {
		return fmt.Errorf("%s %s: read body: %w", method, path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: status %d: %.300s", method, path, resp.StatusCode, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: decode: %w", method, path, err)
	}
	return nil
}

func (c *Client) newRequest(ctx context.Context, method, path, auth string, body any) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode body: %w", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// asInstallation runs do with an installation token.
func (c *Client) asInstallation(ctx context.Context, inst int64, method, path string, body, out any) error {
	tok, err := c.InstallationToken(ctx, inst)
	if err != nil {
		return err
	}
	return c.do(ctx, method, path, tok, body, out)
}

// JITRunner is a just-in-time runner registration.
type JITRunner struct {
	ID      int64
	Encoded string
}

// JITConfig registers a single-job runner on repo ("owner/name").
func (c *Client) JITConfig(ctx context.Context, inst int64, repo, name, label, workFolder string) (JITRunner, error) {
	body := map[string]any{
		"name":            name,
		"runner_group_id": 1,
		"labels":          []string{label},
		"work_folder":     workFolder,
	}
	var out struct {
		Runner  struct{ ID int64 } `json:"runner"`
		Encoded string             `json:"encoded_jit_config"`
	}
	path := "/repos/" + repo + "/actions/runners/generate-jitconfig"
	if err := c.asInstallation(ctx, inst, http.MethodPost, path, body, &out); err != nil {
		return JITRunner{}, err
	}
	return JITRunner{ID: out.Runner.ID, Encoded: out.Encoded}, nil
}

// JobStatus returns the status of a workflow job ("queued", "in_progress", ...).
func (c *Client) JobStatus(ctx context.Context, inst int64, repo string, job int64) (string, error) {
	var out struct {
		Status string `json:"status"`
	}
	path := "/repos/" + repo + "/actions/jobs/" + strconv.FormatInt(job, 10)
	if err := c.asInstallation(ctx, inst, http.MethodGet, path, nil, &out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// RunInfo is the part of a workflow run the fork check needs.
type RunInfo struct {
	Event    string
	Repo     string
	HeadRepo string
}

// Run returns the event and the head repository of a workflow run.
func (c *Client) Run(ctx context.Context, inst int64, repo string, run int64) (RunInfo, error) {
	var out struct {
		Event      string `json:"event"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		HeadRepository struct {
			FullName string `json:"full_name"`
		} `json:"head_repository"`
	}
	path := "/repos/" + repo + "/actions/runs/" + strconv.FormatInt(run, 10)
	if err := c.asInstallation(ctx, inst, http.MethodGet, path, nil, &out); err != nil {
		return RunInfo{}, err
	}
	return RunInfo{Event: out.Event, Repo: out.Repository.FullName, HeadRepo: out.HeadRepository.FullName}, nil
}

// RunnerBusy reports whether a runner is running a job. exists is false after
// GitHub removed the runner.
func (c *Client) RunnerBusy(ctx context.Context, inst int64, repo string, runner int64) (busy, exists bool, err error) {
	var out struct {
		Busy bool `json:"busy"`
	}
	path := "/repos/" + repo + "/actions/runners/" + strconv.FormatInt(runner, 10)
	err = c.asInstallation(ctx, inst, http.MethodGet, path, nil, &out)
	if errors.Is(err, ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return out.Busy, true, nil
}

// DeleteRunner removes a runner registration; a runner that is already gone is
// not an error.
func (c *Client) DeleteRunner(ctx context.Context, inst int64, repo string, runner int64) error {
	path := "/repos/" + repo + "/actions/runners/" + strconv.FormatInt(runner, 10)
	err := c.asInstallation(ctx, inst, http.MethodDelete, path, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Installation is one account the app is installed on.
type Installation struct {
	ID      int64
	Account string
}

// Installations lists the app's installations.
func (c *Client) Installations(ctx context.Context) ([]Installation, error) {
	jwt, err := c.appJWT()
	if err != nil {
		return nil, err
	}
	var out []struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	if err := c.do(ctx, http.MethodGet, "/app/installations?per_page=100", jwt, nil, &out); err != nil {
		return nil, err
	}
	list := make([]Installation, 0, len(out))
	for _, i := range out {
		list = append(list, Installation{ID: i.ID, Account: i.Account.Login})
	}
	return list, nil
}

// InstallationRepos lists the full names of the repositories an installation covers.
func (c *Client) InstallationRepos(ctx context.Context, inst int64) ([]string, error) {
	var names []string
	for page := 1; ; page++ {
		var out struct {
			Repositories []struct {
				FullName string `json:"full_name"`
				Archived bool   `json:"archived"`
			} `json:"repositories"`
		}
		path := "/installation/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := c.asInstallation(ctx, inst, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}
		for _, r := range out.Repositories {
			if !r.Archived {
				names = append(names, r.FullName)
			}
		}
		if len(out.Repositories) < 100 {
			return names, nil
		}
	}
}

// QueuedJob is a job that waits for a runner.
type QueuedJob struct {
	ID     int64
	RunID  int64
	Labels []string
}

// QueuedJobs lists the queued jobs of the latest unfinished runs of repo. The
// runs endpoint's status filter is not used: it left out a run whose own
// status was "queued" while two of its jobs still waited.
func (c *Client) QueuedJobs(ctx context.Context, inst int64, repo string) ([]QueuedJob, error) {
	var runs struct {
		Runs []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	path := "/repos/" + repo + "/actions/runs?per_page=100"
	if err := c.asInstallation(ctx, inst, http.MethodGet, path, nil, &runs); err != nil {
		return nil, err
	}
	var jobs []QueuedJob
	for _, r := range runs.Runs {
		if r.Status == "completed" {
			continue
		}
		got, err := c.runQueuedJobs(ctx, inst, repo, r.ID)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, got...)
	}
	return jobs, nil
}

func (c *Client) runQueuedJobs(ctx context.Context, inst int64, repo string, run int64) ([]QueuedJob, error) {
	var out struct {
		Jobs []struct {
			ID     int64    `json:"id"`
			Status string   `json:"status"`
			Labels []string `json:"labels"`
		} `json:"jobs"`
	}
	path := "/repos/" + repo + "/actions/runs/" + strconv.FormatInt(run, 10) + "/jobs?filter=latest&per_page=100"
	if err := c.asInstallation(ctx, inst, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	var jobs []QueuedJob
	for _, j := range out.Jobs {
		if j.Status == "queued" {
			jobs = append(jobs, QueuedJob{ID: j.ID, RunID: run, Labels: j.Labels})
		}
	}
	return jobs, nil
}

// ConvertManifest exchanges the code of the app manifest flow for the app's
// credentials. The call needs no authentication; the code is single-use.
func (c *Client) ConvertManifest(ctx context.Context, code string) (*App, error) {
	var out struct {
		ID      int64  `json:"id"`
		Slug    string `json:"slug"`
		HTMLURL string `json:"html_url"`
		Owner   struct {
			Login string `json:"login"`
		} `json:"owner"`
		WebhookSecret string `json:"webhook_secret"`
		PEM           string `json:"pem"`
	}
	path := "/app-manifests/" + url.PathEscape(code) + "/conversions"
	if err := c.do(ctx, http.MethodPost, path, "", nil, &out); err != nil {
		return nil, err
	}
	return &App{
		ID: out.ID, Slug: out.Slug, Owner: out.Owner.Login, HTMLURL: out.HTMLURL,
		WebhookSecret: out.WebhookSecret, PEM: out.PEM,
	}, nil
}

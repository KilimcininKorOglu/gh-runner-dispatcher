// Package server serves the webhook endpoint and the one-time GitHub App
// registration pages.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/dispatch"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/webhook"
)

// MaxBody caps a webhook delivery; GitHub caps payloads at 25 MB, but a
// workflow_job delivery is a few kilobytes.
const MaxBody = 1 << 20

// Queue takes accepted jobs.
type Queue interface {
	Enqueue(j webhook.Job) bool
}

// Registrar exchanges a manifest code and stores the app.
type Registrar interface {
	ConvertManifest(ctx context.Context, code string) (*ghapp.App, error)
	App() *ghapp.App
	SetApp(a *ghapp.App)
}

// Server holds the handlers' dependencies.
type Server struct {
	Queue      Queue
	GitHub     Registrar
	Owners     map[string]bool
	Images     map[string]string
	PublicURL  string
	AppName    string
	SetupToken string
	SaveApp    func(a *ghapp.App) error
	Log        *slog.Logger
}

// Handler returns the routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", s.webhook)
	mux.HandleFunc("GET /setup", s.setup)
	mux.HandleFunc("GET /setup/callback", s.callback)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	app := s.GitHub.App()
	if app == nil {
		http.Error(w, "app not registered", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !webhook.Verify([]byte(app.WebhookSecret), body, r.Header.Get("X-Hub-Signature-256")) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	job, labels, ok, err := webhook.Parse(r.Header.Get("X-GitHub-Event"), body)
	if err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	if ok {
		s.accept(job, labels)
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) accept(job webhook.Job, labels []string) {
	label, ok := dispatch.Accepts(s.Owners, s.Images, job.Owner, labels)
	if !ok {
		return
	}
	job.Label = label
	if s.Queue.Enqueue(job) {
		s.Log.Info("job queued", "job", job.ID, "repo", job.Repo, "label", label)
	}
}

var setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<meta charset="utf-8"><title>Register the GitHub App</title>
<form method="post" action="https://github.com/settings/apps/new?state={{.State}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button type="submit">Create GitHub App</button>
</form>`))

// setup shows the manifest form. It answers 404 once an app exists and 403
// without the setup token, so nobody else can register an app here.
func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	if !s.setupAllowed(w, r.URL.Query().Get("token")) {
		return
	}
	manifest, err := json.Marshal(s.manifest())
	if err != nil {
		http.Error(w, "manifest", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	data := map[string]string{"State": s.SetupToken, "Manifest": string(manifest)}
	if err := setupPage.Execute(w, data); err != nil {
		s.Log.Error("render setup page", "err", err)
	}
}

func (s *Server) setupAllowed(w http.ResponseWriter, token string) bool {
	if s.GitHub.App() != nil {
		http.NotFound(w, nil)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.SetupToken)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) manifest() map[string]any {
	base := strings.TrimRight(s.PublicURL, "/")
	return map[string]any{
		"name":            s.AppName,
		"url":             base,
		"hook_attributes": map[string]any{"url": base + "/webhook", "active": true},
		"redirect_url":    base + "/setup/callback",
		"public":          false,
		"default_permissions": map[string]string{
			"administration": "write",
			"actions":        "read",
			"metadata":       "read",
		},
		"default_events": []string{"workflow_job"},
	}
}

// callback exchanges the code, checks the app belongs to an allowed owner and
// stores it, then sends the browser to the app's install page.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !s.setupAllowed(w, q.Get("state")) {
		return
	}
	app, err := s.GitHub.ConvertManifest(r.Context(), q.Get("code"))
	if err != nil {
		s.Log.Error("convert manifest", "err", err)
		http.Error(w, "could not register the app", http.StatusBadGateway)
		return
	}
	if !s.Owners[strings.ToLower(app.Owner)] {
		s.Log.Error("app owner not allowed", "owner", app.Owner)
		http.Error(w, "app owner is not allowed", http.StatusForbidden)
		return
	}
	if err := s.SaveApp(app); err != nil {
		s.Log.Error("save app", "err", err)
		http.Error(w, "could not save the app", http.StatusInternalServerError)
		return
	}
	s.GitHub.SetApp(app)
	s.Log.Info("app registered", "id", app.ID, "slug", app.Slug)
	http.Redirect(w, r, app.HTMLURL+"/installations/new", http.StatusSeeOther)
}

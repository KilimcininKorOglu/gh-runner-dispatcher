package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/ghapp"
	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/webhook"
)

const secret = "test-webhook-secret"

type fakeQueue struct{ jobs []webhook.Job }

func (q *fakeQueue) Enqueue(j webhook.Job) bool { q.jobs = append(q.jobs, j); return true }

type fakeGitHub struct {
	app       *ghapp.App
	converted *ghapp.App
}

func (g *fakeGitHub) ConvertManifest(context.Context, string) (*ghapp.App, error) {
	if g.converted == nil {
		return nil, errors.New("bad code")
	}
	return g.converted, nil
}
func (g *fakeGitHub) App() *ghapp.App     { return g.app }
func (g *fakeGitHub) SetApp(a *ghapp.App) { g.app = a }

func newServer(app *ghapp.App) (*Server, *fakeQueue, *fakeGitHub, *[]*ghapp.App) {
	q := &fakeQueue{}
	gh := &fakeGitHub{app: app}
	var saved []*ghapp.App
	s := &Server{
		Queue: q, GitHub: gh,
		Owners:     map[string]bool{"octo": true},
		Images:     map[string]string{"gh-runner": "img"},
		PublicURL:  "https://runner.example.com",
		AppName:    "test-app",
		SetupToken: "0123456789abcdef",
		SaveApp:    func(a *ghapp.App) error { saved = append(saved, a); return nil },
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return s, q, gh, &saved
}

func sign(body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func deliver(s *Server, body, sig string) int {
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("X-Hub-Signature-256", sig)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func queued(owner string, labels string) string {
	return `{"action":"queued","workflow_job":{"id":5,"run_id":6,"labels":` + labels + `},` +
		`"repository":{"full_name":"` + owner + `/app","owner":{"login":"` + owner + `"}},"installation":{"id":7}}`
}

func registered() *ghapp.App { return &ghapp.App{ID: 1, WebhookSecret: secret} }

func TestWebhookQueuesASignedOwnJob(t *testing.T) {
	s, q, _, _ := newServer(registered())
	body := queued("octo", `["gh-runner"]`)
	if code := deliver(s, body, sign(body)); code != http.StatusAccepted {
		t.Fatalf("status %d, want 202", code)
	}
	if len(q.jobs) != 1 || q.jobs[0].Label != "gh-runner" || q.jobs[0].Repo != "octo/app" {
		t.Fatalf("queued %+v, want one gh-runner job of octo/app", q.jobs)
	}
}

func TestWebhookRejectsBadSignature(t *testing.T) {
	s, q, _, _ := newServer(registered())
	body := queued("octo", `["gh-runner"]`)
	for name, sig := range map[string]string{
		"missing":    "",
		"other body": sign(body + " "),
		"other secret": func() string {
			m := hmac.New(sha256.New, []byte("guess"))
			m.Write([]byte(body))
			return "sha256=" + hex.EncodeToString(m.Sum(nil))
		}(),
	} {
		if code := deliver(s, body, sig); code != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, code)
		}
	}
	if len(q.jobs) != 0 {
		t.Fatalf("unsigned delivery queued %d jobs", len(q.jobs))
	}
}

func TestWebhookRejectsOversizedBody(t *testing.T) {
	s, q, _, _ := newServer(registered())
	body := strings.Repeat("x", MaxBody+1)
	if code := deliver(s, body, sign(body)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", code)
	}
	if len(q.jobs) != 0 {
		t.Fatal("oversized delivery queued a job")
	}
}

func TestWebhookIgnoresForeignOwnerAndOtherLabels(t *testing.T) {
	s, q, _, _ := newServer(registered())
	for _, body := range []string{
		queued("stranger", `["gh-runner"]`),
		queued("octo", `["ubuntu-latest"]`),
		queued("octo", `["self-hosted","gh-runner"]`),
	} {
		if code := deliver(s, body, sign(body)); code != http.StatusAccepted {
			t.Errorf("status %d, want 202", code)
		}
	}
	if len(q.jobs) != 0 {
		t.Fatalf("queued %+v, want none", q.jobs)
	}
}

func TestWebhookBeforeRegistrationIsUnavailable(t *testing.T) {
	s, _, _, _ := newServer(nil)
	body := queued("octo", `["gh-runner"]`)
	if code := deliver(s, body, sign(body)); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
}

func get(s *Server, url string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
	return rec
}

func TestSetupNeedsTheToken(t *testing.T) {
	s, _, _, _ := newServer(nil)
	for _, url := range []string{"/setup", "/setup?token=wrong", "/setup?token=0123456789abcde"} {
		if code := get(s, url).Code; code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", url, code)
		}
	}
	rec := get(s, "/setup?token=0123456789abcdef")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "workflow_job") {
		t.Fatalf("status %d, want 200 with the manifest", rec.Code)
	}
}

func TestSetupClosesOnceAnAppExists(t *testing.T) {
	s, _, _, _ := newServer(registered())
	if code := get(s, "/setup?token=0123456789abcdef").Code; code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", code)
	}
	if code := get(s, "/setup/callback?state=0123456789abcdef&code=x").Code; code != http.StatusNotFound {
		t.Fatalf("callback status %d, want 404", code)
	}
}

func TestCallbackRefusesAnAppOfAnotherOwner(t *testing.T) {
	s, _, gh, saved := newServer(nil)
	gh.converted = &ghapp.App{ID: 9, Owner: "mallory", HTMLURL: "https://github.com/apps/x"}
	rec := get(s, "/setup/callback?state=0123456789abcdef&code=abc")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	if len(*saved) != 0 || gh.app != nil {
		t.Fatal("foreign app was stored")
	}
}

func TestCallbackStoresTheOwnersApp(t *testing.T) {
	s, _, gh, saved := newServer(nil)
	gh.converted = &ghapp.App{ID: 9, Owner: "Octo", HTMLURL: "https://github.com/apps/x"}
	if code := get(s, "/setup/callback?state=wrong&code=abc").Code; code != http.StatusForbidden {
		t.Fatalf("wrong state: status %d, want 403", code)
	}
	rec := get(s, "/setup/callback?state=0123456789abcdef&code=abc")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "https://github.com/apps/x/installations/new" {
		t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(*saved) != 1 || gh.app == nil {
		t.Fatal("app not stored")
	}
}

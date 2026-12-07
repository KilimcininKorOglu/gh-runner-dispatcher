package ghapp

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testApp(t *testing.T) (*App, *rsa.PrivateKey) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
	return &App{ID: 42, Owner: "octo", WebhookSecret: "s", PEM: string(p)}, k
}

// GitHub requires an RS256 JWT whose iss is the app ID and whose lifetime is
// at most 10 minutes.
func TestJWTFollowsGitHubRules(t *testing.T) {
	app, key := testApp(t)
	now := time.Unix(1_700_000_000, 0)
	tok, err := app.JWT(now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	verifySignature(t, &key.PublicKey, parts)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.Iss != "42" || c.Exp-c.Iat > 600 || c.Exp <= now.Unix() || c.Iat > now.Unix() {
		t.Fatalf("claims %+v break GitHub's rules", c)
	}
}

func verifySignature(t *testing.T, pub *rsa.PublicKey, parts []string) {
	t.Helper()
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
}

func TestSaveAndLoadApp(t *testing.T) {
	app, _ := testApp(t)
	dir := filepath.Join(t.TempDir(), "state")
	if a, err := LoadApp(dir); a != nil || err != nil {
		t.Fatalf("missing app: %v %v, want nil nil", a, err)
	}
	if err := SaveApp(dir, app); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, appFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("app file perm %v err %v, want 0600", st.Mode().Perm(), err)
	}
	got, err := LoadApp(dir)
	if err != nil || got.ID != 42 || got.PEM != app.PEM {
		t.Fatalf("loaded %+v err %v", got, err)
	}
	if err := SaveApp(dir, &App{ID: 1, PEM: "not a key"}); err == nil {
		t.Fatal("app with a broken key saved")
	}
}

func TestInstallationTokenIsCached(t *testing.T) {
	app, _ := testApp(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("no bearer auth")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"tok","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`))
	}))
	defer srv.Close()
	c := NewClient(app)
	c.BaseURL = srv.URL
	for range 3 {
		tok, err := c.InstallationToken(context.Background(), 1)
		if err != nil || tok != "tok" {
			t.Fatalf("token %q err %v", tok, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("%d token requests, want 1", calls.Load())
	}
}

func TestErrorsAndMissingRunners(t *testing.T) {
	app, _ := testApp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/access_tokens"):
			_, _ = w.Write([]byte(`{"token":"tok","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`))
		case strings.Contains(r.URL.Path, "/actions/runners/"):
			http.NotFound(w, r)
		default:
			http.Error(w, `{"message":"Resource not accessible"}`, http.StatusForbidden)
		}
	}))
	defer srv.Close()
	c := NewClient(app)
	c.BaseURL = srv.URL
	ctx := context.Background()
	if err := c.DeleteRunner(ctx, 1, "octo/app", 5); err != nil {
		t.Errorf("deleting a gone runner: %v, want nil", err)
	}
	if busy, exists, err := c.RunnerBusy(ctx, 1, "octo/app", 5); busy || exists || err != nil {
		t.Errorf("gone runner: busy=%v exists=%v err=%v", busy, exists, err)
	}
	if _, err := c.JobStatus(ctx, 1, "octo/app", 5); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("403 answer: %v, want an error naming the status", err)
	}
	if _, err := NewClient(nil).Installations(ctx); !errors.Is(err, ErrNoApp) {
		t.Errorf("no app: %v, want ErrNoApp", err)
	}
}

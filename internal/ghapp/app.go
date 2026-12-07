// Package ghapp talks to the GitHub REST API as a GitHub App: it signs app JWTs,
// caches installation tokens and wraps the few endpoints the dispatcher needs.
package ghapp

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/atomicfs"
)

// App holds the credentials GitHub returns when the app is registered.
type App struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	Owner         string `json:"owner"`
	HTMLURL       string `json:"html_url"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
}

const appFile = "app.json"

// LoadApp reads the app from dir. It returns nil and no error when the app is not
// registered yet.
func LoadApp(dir string) (*App, error) {
	b, err := os.ReadFile(filepath.Join(dir, appFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read app: %w", err)
	}
	var a App
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("parse app: %w", err)
	}
	if _, err := a.key(); err != nil {
		return nil, err
	}
	return &a, nil
}

// SaveApp writes the app to dir, readable by the owner only.
func SaveApp(dir string, a *App) error {
	if _, err := a.key(); err != nil {
		return err
	}
	b, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("encode app: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	return atomicfs.WriteFile(filepath.Join(dir, appFile), b, 0o600)
}

func (a *App) key() (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(a.PEM))
	if block == nil {
		return nil, errors.New("app private key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("app private key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("app private key is not RSA")
	}
	return rk, nil
}

// JWT returns an RS256 token that authenticates as the app. GitHub accepts at
// most 10 minutes of lifetime; iat is set 60 seconds back against clock drift.
func (a *App) JWT(now time.Time) (string, error) {
	k, err := a.key()
	if err != nil {
		return "", err
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(a.ID, 10),
	})
	if err != nil {
		return "", err
	}
	signing := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign jwt: %w", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

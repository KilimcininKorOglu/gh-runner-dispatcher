package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const valid = `{
 "public_url": "https://runner.example.com",
 "owners": ["octo"],
 "images": {"gh-runner": "img:24.04"},
 "state_dir": "/s", "jobs_dir": "/j", "runner_dist": "/r", "tool_cache": "/t",
 "app_name": "test-app", "setup_token": "0123456789abcdef"
}`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaultsAndFile(t *testing.T) {
	c, err := Load(writeConfig(t, valid), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxJobs != 2 || c.Listen != "127.0.0.1:8090" || time.Duration(c.IdleTimeout) != 10*time.Minute {
		t.Fatalf("defaults not applied: %+v", c)
	}
}

// Every setting can come from an environment variable of the same name, and
// the environment wins over the file.
func TestEnvironmentWinsOverFile(t *testing.T) {
	c, err := Load(writeConfig(t, valid), env(map[string]string{
		"MAX_JOBS":     "4",
		"OWNERS":       "a, b",
		"IMAGES":       "gh-runner=x:1,gh-runner-22.04=x:2",
		"DOCKER_ARGS":  "--cpus 3 --memory 3500m",
		"IDLE_TIMEOUT": "90s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxJobs != 4 || len(c.Owners) != 2 || c.Owners[1] != "b" || c.Images["gh-runner-22.04"] != "x:2" ||
		len(c.DockerArgs) != 4 || time.Duration(c.IdleTimeout) != 90*time.Second {
		t.Fatalf("env not applied: %+v", c)
	}
}

func TestInvalidSettingsAreRefused(t *testing.T) {
	cases := map[string]func(string) string{
		"plain http url": env(map[string]string{"PUBLIC_URL": "http://runner.example.com"}),
		"zero jobs":      env(map[string]string{"MAX_JOBS": "0"}),
		"bad number":     env(map[string]string{"MAX_JOBS": "two"}),
		"bad image pair": env(map[string]string{"IMAGES": "gh-runner"}),
		"short token":    env(map[string]string{"SETUP_TOKEN": "short"}),
		"bad duration":   env(map[string]string{"IDLE_TIMEOUT": "soon"}),
	}
	for name, e := range cases {
		if _, err := Load(writeConfig(t, valid), e); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load(writeConfig(t, `{"unknown_key": 1}`), env(nil)); err == nil {
		t.Error("unknown key accepted")
	}
	_, err := Load("", env(nil))
	if err == nil || !strings.Contains(err.Error(), "public_url is required") {
		t.Errorf("empty config: %v, want required-field errors", err)
	}
}

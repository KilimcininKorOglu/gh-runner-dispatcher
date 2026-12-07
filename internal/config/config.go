// Package config loads the dispatcher settings from a JSON file. Every key can
// also be set by an environment variable of the same name in upper case, which
// wins over the file.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration written as a Go duration string ("10m").
type Duration time.Duration

// UnmarshalJSON parses a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Config holds every setting of the dispatcher.
type Config struct {
	// Listen is the address of the HTTP server; keep it on loopback behind the tunnel.
	Listen string `json:"listen"`
	// PublicURL is the https base URL GitHub reaches the server at.
	PublicURL string `json:"public_url"`
	// Owners lists the accounts whose repositories may start runners.
	Owners []string `json:"owners"`
	// MaxJobs caps the number of runner containers that run at the same time.
	MaxJobs int `json:"max_jobs"`
	// Images maps a runs-on label to the Docker image its jobs run in.
	Images map[string]string `json:"images"`
	// DockerArgs are extra arguments for docker run, such as resource limits.
	DockerArgs []string `json:"docker_args"`
	// StateDir holds the GitHub App credentials.
	StateDir string `json:"state_dir"`
	// JobsDir holds one directory per running job.
	JobsDir string `json:"jobs_dir"`
	// RunnerDist is the extracted actions runner that each job gets a copy of.
	RunnerDist string `json:"runner_dist"`
	// ToolCache is the shared tool store. Each job gets a hardlinked copy as
	// its own tool dir; versions a job installs move back here after it ends.
	ToolCache string `json:"tool_cache"`
	// ReconcileInterval is how often queued jobs are listed to catch lost webhooks.
	ReconcileInterval Duration `json:"reconcile_interval"`
	// IdleTimeout stops a runner that got no job within this time.
	IdleTimeout Duration `json:"idle_timeout"`
	// AppName is the name the GitHub App is registered with.
	AppName string `json:"app_name"`
	// SetupToken guards the one-time GitHub App registration page.
	SetupToken string `json:"setup_token"`
}

type envSetter func(c *Config, v string) error

var envSetters = map[string]envSetter{
	"LISTEN":             func(c *Config, v string) error { c.Listen = v; return nil },
	"PUBLIC_URL":         func(c *Config, v string) error { c.PublicURL = v; return nil },
	"OWNERS":             func(c *Config, v string) error { c.Owners = splitList(v, ","); return nil },
	"MAX_JOBS":           setMaxJobs,
	"IMAGES":             setImages,
	"DOCKER_ARGS":        func(c *Config, v string) error { c.DockerArgs = strings.Fields(v); return nil },
	"STATE_DIR":          func(c *Config, v string) error { c.StateDir = v; return nil },
	"JOBS_DIR":           func(c *Config, v string) error { c.JobsDir = v; return nil },
	"RUNNER_DIST":        func(c *Config, v string) error { c.RunnerDist = v; return nil },
	"TOOL_CACHE":         func(c *Config, v string) error { c.ToolCache = v; return nil },
	"RECONCILE_INTERVAL": func(c *Config, v string) error { return setDuration(&c.ReconcileInterval, v) },
	"IDLE_TIMEOUT":       func(c *Config, v string) error { return setDuration(&c.IdleTimeout, v) },
	"APP_NAME":           func(c *Config, v string) error { c.AppName = v; return nil },
	"SETUP_TOKEN":        func(c *Config, v string) error { c.SetupToken = v; return nil },
}

// Load reads path (skipped when empty), applies the environment and validates.
func Load(path string, getenv func(string) string) (Config, error) {
	c := Config{
		Listen:            "127.0.0.1:8090",
		MaxJobs:           2,
		ReconcileInterval: Duration(10 * time.Minute),
		IdleTimeout:       Duration(10 * time.Minute),
	}
	if path != "" {
		if err := readFile(path, &c); err != nil {
			return Config{}, err
		}
	}
	for name, set := range envSetters {
		v := getenv(name)
		if v == "" {
			continue
		}
		if err := set(&c, v); err != nil {
			return Config{}, fmt.Errorf("env %s: %w", name, err)
		}
	}
	return c, c.validate()
}

func readFile(path string, c *Config) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	return nil
}

func (c Config) validate() error {
	var errs []error
	required := map[string]string{
		"public_url": c.PublicURL, "state_dir": c.StateDir, "jobs_dir": c.JobsDir,
		"runner_dist": c.RunnerDist, "tool_cache": c.ToolCache, "app_name": c.AppName,
	}
	for k, v := range required {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", k))
		}
	}
	if !strings.HasPrefix(c.PublicURL, "https://") {
		errs = append(errs, errors.New("public_url must start with https://"))
	}
	if len(c.Owners) == 0 {
		errs = append(errs, errors.New("owners must list at least one account"))
	}
	if len(c.Images) == 0 {
		errs = append(errs, errors.New("images must map at least one label"))
	}
	if c.MaxJobs < 1 {
		errs = append(errs, errors.New("max_jobs must be at least 1"))
	}
	if len(c.SetupToken) < 16 {
		errs = append(errs, errors.New("setup_token must be at least 16 characters"))
	}
	return errors.Join(errs...)
}

func setMaxJobs(c *Config, v string) error {
	n, err := strconv.Atoi(v)
	if err != nil {
		return err
	}
	c.MaxJobs = n
	return nil
}

// setImages parses "label=image,label=image".
func setImages(c *Config, v string) error {
	m := map[string]string{}
	for _, pair := range splitList(v, ",") {
		label, image, ok := strings.Cut(pair, "=")
		if !ok || label == "" || image == "" {
			return fmt.Errorf("want label=image, got %q", pair)
		}
		m[label] = image
	}
	c.Images = m
	return nil
}

func setDuration(d *Duration, v string) error {
	p, err := time.ParseDuration(v)
	if err != nil {
		return err
	}
	*d = Duration(p)
	return nil
}

func splitList(v, sep string) []string {
	var out []string
	for _, s := range strings.Split(v, sep) {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

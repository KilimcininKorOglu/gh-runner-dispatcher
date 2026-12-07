package docker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeVersion lays out <root>/<tool>/<ver>/<arch>/bin/tool the way the
// actions tool-cache library does; complete adds the <arch>.complete marker it
// writes when an install finished.
func writeVersion(t *testing.T, root, tool, ver, content string, complete bool) {
	t.Helper()
	dir := filepath.Join(root, tool, ver, "x64", "bin")
	must(t, os.MkdirAll(dir, 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "tool"), []byte(content), 0o755))
	if complete {
		must(t, os.WriteFile(filepath.Join(root, tool, ver, "x64.complete"), nil, 0o644))
	}
}

func readTool(t *testing.T, root, tool, ver string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, tool, ver, "x64", "bin", "tool"))
	must(t, err)
	return string(b)
}

// A version a job finished installing moves into the shared store, so the
// next job finds it without downloading it again.
func TestPromoteMovesANewCompleteVersion(t *testing.T) {
	store, job := t.TempDir(), t.TempDir()
	writeVersion(t, job, "go", "1.27.4", "new", true)
	got, err := PromoteTools(job, store)
	must(t, err)
	if len(got) != 1 || got[0] != "go/1.27.4/x64" {
		t.Fatalf("promoted %v, want [go/1.27.4/x64]", got)
	}
	if readTool(t, store, "go", "1.27.4") != "new" {
		t.Fatal("store does not hold the promoted version")
	}
	if _, err := os.Stat(filepath.Join(store, "go", "1.27.4", "x64.complete")); err != nil {
		t.Fatalf("store lacks the completion marker: %v", err)
	}
}

// A half-written install (no marker) must never reach the store, or every
// later job would get a broken tool.
func TestPromoteSkipsAnIncompleteVersion(t *testing.T) {
	store, job := t.TempDir(), t.TempDir()
	writeVersion(t, job, "node", "24.1.0", "partial", false)
	got, err := PromoteTools(job, store)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("promoted %v, want nothing", got)
	}
	if _, err := os.Stat(filepath.Join(store, "node")); !os.IsNotExist(err) {
		t.Fatalf("incomplete version reached the store (err %v)", err)
	}
}

// A version the store already holds is left as it is; jobs running at the
// same time may be using it.
func TestPromoteKeepsTheStoredVersion(t *testing.T) {
	store, job := t.TempDir(), t.TempDir()
	writeVersion(t, store, "go", "1.27.4", "stored", true)
	writeVersion(t, job, "go", "1.27.4", "other", true)
	got, err := PromoteTools(job, store)
	must(t, err)
	if len(got) != 0 || readTool(t, store, "go", "1.27.4") != "stored" {
		t.Fatalf("promoted %v and store holds %q, want nothing and stored", got, readTool(t, store, "go", "1.27.4"))
	}
}

// envOf returns the -e values of a docker run argument list by name.
func envOf(args []string) map[string]string {
	env := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-e" {
			k, v, _ := strings.Cut(args[i+1], "=")
			env[k] = v
		}
	}
	return env
}

// The runner reads RUNNER_TOOL_CACHE, the setup-* actions read
// AGENT_TOOLSDIRECTORY and RUN_TOOL_CACHE, and the image sets the last two to
// its own dir. All three must name the job's private tool dir, or a setup
// action installs where the next job never looks. The JIT config is a
// credential and must reach docker only through its environment, never argv.
func TestStartPointsEveryToolVariableAtTheJobToolDir(t *testing.T) {
	var gotArgs, gotEnv []string
	l := &Launcher{Exec: func(_ context.Context, env []string, _ string, args ...string) ([]byte, error) {
		gotArgs, gotEnv = args, env
		return nil, nil
	}}
	must(t, l.Start(context.Background(), "ghr-3", "img", "/jobs/ghr-3", "secret-jit"))
	env := envOf(gotArgs)
	for _, k := range []string{"RUNNER_TOOL_CACHE", "AGENT_TOOLSDIRECTORY", "RUN_TOOL_CACHE"} {
		if env[k] != "/jobs/ghr-3/tools" {
			t.Errorf("%s=%q, want /jobs/ghr-3/tools", k, env[k])
		}
	}
	if strings.Contains(strings.Join(gotArgs, " "), "secret-jit") {
		t.Error("JIT config appears in the docker arguments")
	}
	if len(gotEnv) != 1 || gotEnv[0] != "ACTIONS_RUNNER_INPUT_JITCONFIG=secret-jit" {
		t.Errorf("docker CLI environment %v, want only the JIT config", gotEnv)
	}
}

// Each job starts with the store's versions as hardlinks in its own tool dir.
func TestPrepareSeedsTheJobToolDirFromTheStore(t *testing.T) {
	base := t.TempDir()
	_, current := makeDist(t, base)
	store := filepath.Join(base, "store")
	writeVersion(t, store, "go", "1.27.4", "stored", true)
	l := &Launcher{JobsDir: filepath.Join(base, "jobs"), RunnerDist: current, ToolCache: store}
	dir, err := l.Prepare("ghr-2")
	must(t, err)
	src, err := os.Stat(filepath.Join(store, "go", "1.27.4", "x64", "bin", "tool"))
	must(t, err)
	got, err := os.Stat(filepath.Join(dir, "tools", "go", "1.27.4", "x64", "bin", "tool"))
	if err != nil || !os.SameFile(src, got) {
		t.Fatalf("job tool dir is not seeded with hardlinks (err %v)", err)
	}
}

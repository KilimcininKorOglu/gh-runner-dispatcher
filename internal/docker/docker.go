// Package docker runs runner containers through the docker CLI.
//
// A job directory holds a hardlinked copy of the runner and the work folder. It
// is bind-mounted at the same path inside the container, because the runner
// hands its own paths to the Docker daemon for job containers and Docker
// actions, and the daemon resolves them on the host.
package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Label marks every container this package starts.
const Label = "gh-runner-dispatcher"

// Exec runs a command and returns its combined output.
type Exec func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)

// RealExec runs the command on the host.
func RealExec(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// Launcher starts runner containers.
type Launcher struct {
	JobsDir    string
	RunnerDist string
	ToolCache  string
	ExtraArgs  []string
	Exec       Exec
}

// Prepare creates <JobsDir>/<name> with a hardlinked runner, a tool dir seeded
// with hardlinks from the shared store and an empty work folder. Each job
// writes only into its own tool dir, so two jobs installing the same version
// at once never overwrite each other.
func (l *Launcher) Prepare(name string) (string, error) {
	dir := filepath.Join(l.JobsDir, name)
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o755); err != nil {
		return "", fmt.Errorf("create job dir: %w", err)
	}
	if err := LinkTree(l.RunnerDist, filepath.Join(dir, "runner")); err != nil {
		return "", errors.Join(fmt.Errorf("copy runner: %w", err), os.RemoveAll(dir))
	}
	if err := os.MkdirAll(l.ToolCache, 0o755); err != nil {
		return "", errors.Join(fmt.Errorf("create tool store: %w", err), os.RemoveAll(dir))
	}
	if err := LinkTree(l.ToolCache, filepath.Join(dir, "tools")); err != nil {
		return "", errors.Join(fmt.Errorf("seed tools: %w", err), os.RemoveAll(dir))
	}
	return dir, nil
}

// Collect moves the tool versions the job installed into the shared store.
func (l *Launcher) Collect(dir string) ([]string, error) {
	return PromoteTools(filepath.Join(dir, "tools"), l.ToolCache)
}

// LinkTree recreates the tree of src under dst with every regular file
// hardlinked. src may be a symlink (such as dist/current); it is resolved first,
// so dst is a real directory and a job never writes into the shared runner.
func LinkTree(src, dst string) error {
	root, err := filepath.EvalSymlinks(src)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", src, err)
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		return linkEntry(path, filepath.Join(dst, rel), d)
	})
}

func linkEntry(path, target string, d os.DirEntry) error {
	switch {
	case d.IsDir():
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Mkdir(target, info.Mode().Perm())
	case d.Type()&os.ModeSymlink != 0:
		dest, err := os.Readlink(path)
		if err != nil {
			return err
		}
		return os.Symlink(dest, target)
	default:
		return os.Link(path, target)
	}
}

// Start runs the runner of dir detached. The JIT config travels in the
// environment of the docker CLI, so it never appears in a process list.
func (l *Launcher) Start(ctx context.Context, name, image, dir, jitConfig string) error {
	tools := filepath.Join(dir, "tools")
	args := []string{
		"run", "-d", "--name", name, "--label", Label + "=1",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", dir + ":" + dir,
		// The runner and the setup-* actions read different names; the image
		// sets AGENT_TOOLSDIRECTORY and RUN_TOOL_CACHE to its own empty dir.
		"-e", "RUNNER_TOOL_CACHE=" + tools,
		"-e", "AGENT_TOOLSDIRECTORY=" + tools,
		"-e", "RUN_TOOL_CACHE=" + tools,
		"-e", "RUNNER_ALLOW_RUNASROOT=1",
		"-e", "ACTIONS_RUNNER_INPUT_JITCONFIG",
		"-w", filepath.Join(dir, "runner"),
	}
	args = append(args, l.ExtraArgs...)
	args = append(args, image, filepath.Join(dir, "runner", "run.sh"))
	env := []string{"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig}
	if out, err := l.Exec(ctx, env, "docker", args...); err != nil {
		return fmt.Errorf("docker run: %w: %s", err, out)
	}
	return nil
}

// Wait blocks until the container exits.
func (l *Launcher) Wait(ctx context.Context, name string) error {
	if out, err := l.Exec(ctx, nil, "docker", "wait", name); err != nil {
		return fmt.Errorf("docker wait: %w: %s", err, out)
	}
	return nil
}

// Stop asks the runner to exit and kills it after 30 seconds.
func (l *Launcher) Stop(ctx context.Context, name string) error {
	if out, err := l.Exec(ctx, nil, "docker", "stop", "-t", "30", name); err != nil {
		return fmt.Errorf("docker stop: %w: %s", err, out)
	}
	return nil
}

// Remove deletes the container (gone already is fine) and the job directory.
func (l *Launcher) Remove(ctx context.Context, name, dir string) error {
	out, err := l.Exec(ctx, nil, "docker", "rm", "-f", name)
	if err != nil && !strings.Contains(string(out), "No such container") {
		return fmt.Errorf("docker rm: %w: %s", err, out)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove job dir: %w", err)
	}
	return nil
}

// Existing lists the names of the containers this package started that still
// exist, running or not.
func (l *Launcher) Existing(ctx context.Context) ([]string, error) {
	out, err := l.Exec(ctx, nil, "docker", "ps", "-a", "--filter", "label="+Label, "--format", "{{.Names}}")
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w: %s", err, out)
	}
	return strings.Fields(string(out)), nil
}

// JobDir returns the directory of a container name.
func (l *Launcher) JobDir(name string) string { return filepath.Join(l.JobsDir, name) }

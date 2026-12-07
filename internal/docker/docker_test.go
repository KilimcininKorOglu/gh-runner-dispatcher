package docker

import (
	"os"
	"path/filepath"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// makeDist builds dist/2.0.0 with one file and one relative symlink, and a
// dist/current symlink to it, the layout the server uses.
func makeDist(t *testing.T, base string) (dist, current string) {
	t.Helper()
	dist = filepath.Join(base, "dist", "2.0.0")
	must(t, os.MkdirAll(filepath.Join(dist, "bin"), 0o755))
	must(t, os.WriteFile(filepath.Join(dist, "bin", "Runner.Listener"), []byte("x"), 0o755))
	must(t, os.Symlink("bin/Runner.Listener", filepath.Join(dist, "listener")))
	current = filepath.Join(base, "dist", "current")
	must(t, os.Symlink(dist, current))
	return dist, current
}

// The runner dist is reached through a "current" symlink. Each job must get
// its own directory of hardlinks, never the symlink itself, or every job
// would write its runner state into the shared dist.
func TestPrepareGivesEachJobARealDirectory(t *testing.T) {
	base := t.TempDir()
	dist, current := makeDist(t, base)
	l := &Launcher{JobsDir: filepath.Join(base, "jobs"), RunnerDist: current, ToolCache: filepath.Join(base, "store")}
	dir, err := l.Prepare("ghr-1")
	must(t, err)
	runner := filepath.Join(dir, "runner")
	st, err := os.Lstat(runner)
	if err != nil || !st.IsDir() {
		t.Fatalf("runner is %v (err %v), want a real directory", st.Mode(), err)
	}
	src, err := os.Stat(filepath.Join(dist, "bin", "Runner.Listener"))
	must(t, err)
	got, err := os.Stat(filepath.Join(runner, "bin", "Runner.Listener"))
	if err != nil || !os.SameFile(src, got) {
		t.Fatalf("file is not a hardlink of the dist (err %v)", err)
	}
	dest, err := os.Readlink(filepath.Join(runner, "listener"))
	if err != nil || dest != "bin/Runner.Listener" {
		t.Fatalf("symlink inside the dist became %q (err %v)", dest, err)
	}
	_, err = os.Stat(filepath.Join(dir, "work"))
	must(t, err)
}

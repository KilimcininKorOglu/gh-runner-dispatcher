package docker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/KilimcininKorOglu/gh-runner-dispatcher/internal/atomicfs"
)

// PromoteTools moves every tool version a job finished installing from the
// job's tool dir into the shared store. The actions tool-cache library lays a
// version out as <tool>/<version>/<arch> and writes <arch>.complete when the
// install finished; only such versions move, and only when the store does not
// hold them yet. It returns the promoted <tool>/<version>/<arch> paths.
func PromoteTools(jobTools, store string) ([]string, error) {
	markers, err := filepath.Glob(filepath.Join(jobTools, "*", "*", "*.complete"))
	if err != nil {
		return nil, err
	}
	var promoted []string
	for _, m := range markers {
		rel, err := filepath.Rel(jobTools, strings.TrimSuffix(m, ".complete"))
		if err != nil {
			return promoted, err
		}
		moved, err := promoteVersion(jobTools, store, rel)
		if err != nil {
			return promoted, fmt.Errorf("promote %s: %w", rel, err)
		}
		if moved {
			promoted = append(promoted, filepath.ToSlash(rel))
		}
	}
	return promoted, nil
}

// promoteVersion renames one version into the store and writes its marker
// last, so a job seeded in between sees no marker and installs its own copy.
// A rename onto a version the store already holds fails with ENOTEMPTY,
// which matches fs.ErrExist; that version is left as it is.
func promoteVersion(jobTools, store, rel string) (bool, error) {
	dst := filepath.Join(store, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	if err := os.Rename(filepath.Join(jobTools, rel), dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, atomicfs.WriteFile(dst+".complete", nil, 0o644)
}

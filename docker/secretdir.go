package docker

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// SecretDirsMinAge is how long a directory must exist before the sweep may call
// it orphaned: it covers the window between a container's create and the
// directory the broker writes for it.
const SecretDirsMinAge = 2 * time.Minute

// secretDirRe is the one name shape the sweep touches: a runner name,
// ci-<tier>-<jobID>-<hex6>. Anything else under the root is not ours.
var secretDirRe = regexp.MustCompile(`^ci-[a-z0-9-]+-[0-9]+-[0-9a-f]{6}$`)

// SweepSecretDirs removes the per-container secret directories under root whose
// container is gone. With AutoRemove the daemon deletes a finished container
// before the reaper ever sees it, and its directory (with a decoded key) would
// stay behind; this is the net under that.
//
// A directory is removed only if its name is a runner name, it is not in
// liveNames (every container of the broker's selector, stopped ones included),
// and it is older than minAge. Symlinks are never followed or removed, nothing
// outside root is touched, and files and other names are left alone.
func SweepSecretDirs(root string, liveNames []string, minAge time.Duration, now time.Time) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var removed []string
	var firstErr error
	for _, e := range entries {
		name := e.Name()
		if !secretDirRe.MatchString(name) || slices.Contains(liveNames, name) {
			continue
		}
		p := filepath.Join(root, name)
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			log.Printf("WARNING secret dir sweep: skipping symlink %s", p)
			continue
		}
		if !fi.IsDir() || now.Sub(fi.ModTime()) < minAge {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("cannot remove orphaned secret dir %s: %w", p, err)
			}
			continue
		}
		removed = append(removed, name)
	}
	return removed, firstErr
}

// SweepOrphans is SweepSecretDirs fed from the daemon: list returns every
// container of the broker's selector. If the list fails nothing is deleted,
// because "could not ask" is not "no container lives".
func SweepOrphans(ctx context.Context, root string, list func(context.Context) ([]Container, error), minAge time.Duration, now time.Time) ([]string, error) {
	cs, err := list(ctx)
	if err != nil {
		return nil, fmt.Errorf("secret dir sweep skipped, cannot list containers: %w", err)
	}
	names := make([]string, 0, len(cs))
	for _, c := range cs {
		names = append(names, c.Name)
	}
	return SweepSecretDirs(root, names, minAge, now)
}

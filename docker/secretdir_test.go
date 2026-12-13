package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var sweepNow = time.Unix(1_800_000_000, 0)

// mkDir creates root/name aged by age, with a file inside like a real one.
func mkDir(t *testing.T, root, name string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "KEY"), []byte("k"), 0o444); err != nil {
		t.Fatal(err)
	}
	ts := sweepNow.Add(-age)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	return p
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestSweepRemovesDirWithoutContainerAfterMinAge(t *testing.T) {
	root := t.TempDir()
	p := mkDir(t, root, "ci-akd-reaktor-7-abcdef", 10*time.Minute)
	removed, err := SweepSecretDirs(root, nil, SecretDirsMinAge, sweepNow)
	if err != nil || len(removed) != 1 || removed[0] != "ci-akd-reaktor-7-abcdef" || exists(p) {
		t.Errorf("removed=%v err=%v exists=%v", removed, err, exists(p))
	}
}

func TestSweepKeepsDirOfLiveContainer(t *testing.T) {
	root := t.TempDir()
	p := mkDir(t, root, "ci-akd-reaktor-7-abcdef", time.Hour)
	if removed, err := SweepSecretDirs(root, []string{"ci-akd-reaktor-7-abcdef"}, SecretDirsMinAge, sweepNow); err != nil || len(removed) != 0 || !exists(p) {
		t.Errorf("removed=%v err=%v exists=%v", removed, err, exists(p))
	}
}

func TestSweepKeepsFreshDir(t *testing.T) {
	root := t.TempDir()
	p := mkDir(t, root, "ci-akd-reaktor-7-abcdef", SecretDirsMinAge-time.Second)
	if removed, _ := SweepSecretDirs(root, nil, SecretDirsMinAge, sweepNow); len(removed) != 0 || !exists(p) {
		t.Errorf("a dir younger than minAge (create-to-write window) was removed: %v", removed)
	}
}

func TestSweepIgnoresOtherNamesAndFiles(t *testing.T) {
	root := t.TempDir()
	keep := []string{
		mkDir(t, root, "other", time.Hour),
		mkDir(t, root, "ci-x-1-ABCDEF", time.Hour),
		mkDir(t, root, "ci-x-1-abcde", time.Hour),
		mkDir(t, root, "ci-x-abc-abcdef", time.Hour),
		mkDir(t, root, ".hidden", time.Hour),
	}
	file := filepath.Join(root, "ci-akd-1-abcdef")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := sweepNow.Add(-time.Hour)
	_ = os.Chtimes(file, ts, ts)
	keep = append(keep, file)
	if removed, err := SweepSecretDirs(root, nil, SecretDirsMinAge, sweepNow); err != nil || len(removed) != 0 {
		t.Errorf("removed=%v err=%v", removed, err)
	}
	for _, p := range keep {
		if !exists(p) {
			t.Errorf("%s was removed", p)
		}
	}
}

func TestSweepDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "precious")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "ci-akd-7-abcdef")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if removed, err := SweepSecretDirs(root, nil, SecretDirsMinAge, sweepNow); err != nil || len(removed) != 0 {
		t.Errorf("removed=%v err=%v", removed, err)
	}
	if !exists(victim) || !exists(link) {
		t.Error("the sweep followed or removed a symlink")
	}
}

func TestSweepMissingRootIsNotAnError(t *testing.T) {
	if removed, err := SweepSecretDirs(filepath.Join(t.TempDir(), "none"), nil, SecretDirsMinAge, sweepNow); err != nil || removed != nil {
		t.Errorf("got (%v, %v)", removed, err)
	}
}

func TestSweepDoesNothingWhenLiveListFails(t *testing.T) {
	root := t.TempDir()
	p := mkDir(t, root, "ci-akd-reaktor-7-abcdef", time.Hour)
	removed, err := SweepOrphans(context.Background(), root,
		func(context.Context) ([]Container, error) { return nil, errors.New("daemon down") }, SecretDirsMinAge, sweepNow)
	if err == nil || len(removed) != 0 || !exists(p) {
		t.Errorf("removed=%v err=%v exists=%v: a failed list must delete nothing", removed, err, exists(p))
	}
	removed, err = SweepOrphans(context.Background(), root,
		func(context.Context) ([]Container, error) { return nil, nil }, SecretDirsMinAge, sweepNow)
	if err != nil || len(removed) != 1 {
		t.Errorf("positive control: removed=%v err=%v", removed, err)
	}
}

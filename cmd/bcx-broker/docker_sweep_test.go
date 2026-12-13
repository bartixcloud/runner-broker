package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func orphanDir(t *testing.T, root, name string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-age)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBrokerReconcileTickSweepsSecretDirs(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	captureLog(t)
	orphan := orphanDir(t, root, "ci-akd-reaktor-7-abcdef", 10*time.Minute)
	live := orphanDir(t, root, "ci-akd-reaktor-8-abcdef", 10*time.Minute)
	f.add("ci-akd-reaktor-8-abcdef", "akd-reaktor")
	// The tick is judged even when GitHub is unreachable: the sweep must not
	// depend on a working API.
	ghStub(t, func(ghCall) ([]byte, error) { return nil, &httpError{code: 500, body: "down"} })
	srv := &server{tokens: fakeTokens{token: "org"}, tiers: dockerTiers(t), secrets: map[string]string{}}
	srv.reconcileOnce(t.Context(), "org")
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Error("the orphaned dir survived the reconcile tick")
	}
	if _, err := os.Lstat(live); err != nil {
		t.Error("the dir of a live container was removed")
	}
}

func TestBrokerSweepDoesNothingWhenTheListFails(t *testing.T) {
	f := &fakeDockerAPI{listErr: errDaemonDown}
	root := useDocker(t, f)
	captureLog(t)
	orphan := orphanDir(t, root, "ci-akd-reaktor-7-abcdef", time.Hour)
	sweepOrphanedDirs()
	if _, err := os.Lstat(orphan); err != nil {
		t.Error("a dir was removed although the container list failed")
	}
}

func TestBrokerSweepWithoutDockerClientIsANoop(t *testing.T) {
	root := useDocker(t, nil)
	orphan := orphanDir(t, root, "ci-akd-reaktor-7-abcdef", time.Hour)
	sweepOrphanedDirs()
	if _, err := os.Lstat(orphan); err != nil {
		t.Error("no client must mean no sweep")
	}
}

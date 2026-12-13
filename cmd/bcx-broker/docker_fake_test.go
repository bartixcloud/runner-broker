package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bartixcloud/runner-broker/docker"
)

// fakeDockerAPI is a docker daemon in memory: it answers List by label, tracks
// every create/start/remove, and can fail on demand. It also records the highest
// number of containers that existed at once, for the concurrency ceiling tests.
type fakeDockerAPI struct {
	mu         sync.Mutex
	containers []docker.Container
	creates    []docker.CreateRequest
	starts     []string
	removes    []string
	pings      int

	listErr, createErr, startErr, pingErr error
	onCreate                              func(docker.CreateRequest) error // runs under mu
	peak                                  int
	nextID                                int

	// probe support: Wait returns exitCode (or waitErr), Logs returns logOut.
	exitCode int
	waitErr  error
	logErr   error
	logOut   []byte
	waited   []string
}

func (f *fakeDockerAPI) Wait(_ context.Context, id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waited = append(f.waited, id)
	return f.exitCode, f.waitErr
}

func (f *fakeDockerAPI) Logs(context.Context, string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logOut, f.logErr
}

func (f *fakeDockerAPI) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	return f.pingErr
}

func (f *fakeDockerAPI) Create(_ context.Context, r docker.CreateRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onCreate != nil {
		if err := f.onCreate(r); err != nil {
			return "", err
		}
	}
	if f.createErr != nil {
		return "", f.createErr
	}
	f.nextID++
	id := fmt.Sprintf("ctr%04d", f.nextID)
	f.creates = append(f.creates, r)
	f.containers = append(f.containers, docker.Container{ID: id, Name: r.Name, State: "created", Labels: r.Labels, Created: time.Now()})
	if len(f.containers) > f.peak {
		f.peak = len(f.containers)
	}
	return id, nil
}

func (f *fakeDockerAPI) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	f.starts = append(f.starts, id)
	for i := range f.containers {
		if f.containers[i].ID == id {
			f.containers[i].State = "running"
		}
	}
	return nil
}

func (f *fakeDockerAPI) List(_ context.Context, selectors ...string) ([]docker.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []docker.Container
	for _, c := range f.containers {
		match := true
		for _, s := range selectors {
			k, v, _ := strings.Cut(s, "=")
			if c.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeDockerAPI) Remove(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes = append(f.removes, id)
	kept := f.containers[:0:0]
	for _, c := range f.containers {
		if c.ID != id {
			kept = append(kept, c)
		}
	}
	f.containers = kept
	return nil
}

// add seeds a running container of tenant/tier with the broker's name shape.
func (f *fakeDockerAPI) add(name, tier string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers = append(f.containers, docker.Container{
		ID: "seed-" + name, Name: name, State: "running", Created: time.Now(),
		Labels: map[string]string{"bcx-managed": "ci", "bcx-tenant": tenant, "bcx-tier": tier},
	})
}

func (f *fakeDockerAPI) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.creates)
}

func (f *fakeDockerAPI) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.containers {
		out = append(out, c.Name)
	}
	return out
}

// useDocker installs f as the daemon and gives the test its own secrets root.
func useDocker(t *testing.T, f *fakeDockerAPI) string {
	t.Helper()
	freshState(t)
	swap(t, &tenant, "ekd-akd")
	swap(t, &targetKind, "org")
	swap(t, &target, "ekd-akd")
	swap(t, &tenantOwner, "ekd-akd")
	var api dockerOps
	if f != nil {
		api = f
	}
	swap(t, &dockerAPI, api)
	root := t.TempDir()
	swap(t, &secretsBase, root)
	return root
}

var errDaemonDown = errors.New("cannot connect to the docker daemon")

// dockerTiers loads the three profiles of the box (plan Task 9) from YAML, so the
// tests exercise the same parser as production.
func dockerTiers(t *testing.T) map[string]tier {
	t.Helper()
	tiers, err := loadTierYAML(t, dockerTiersDoc())
	if err != nil {
		t.Fatal(err)
	}
	return tiers
}

// dockerTiersDoc is the tiers.yml text behind dockerTiers.
func dockerTiersDoc() string {
	akd := akdTierFields()
	akd["runner_group"] = "Default"
	agent := map[string]string{
		"network": "runner-agent", "user": `"1001"`, "run_gate": "default-branch-manual", "register_at": "repo",
		"runner_group": "-", "mem": "4GiB", "admit_mem": "2GiB",
		"env": `["HTTPS_PROXY=http://runner-proxy:3128", "NO_PROXY=localhost"]`,
	}
	reaktor := map[string]string{
		"network": "runner-reaktor", "user": `"1001"`, "run_gate": "default-branch-manual", "register_at": "repo",
		"runner_group": "-", "mem": "1GiB", "admit_mem": "1GiB",
		"secrets":      "[REAKTOR_APP_KEY_B64]",
		"secret_files": `[{secret: REAKTOR_APP_KEY_B64, path: /run/secrets/akd-reaktor.pem, decode: base64}]`,
		"env":          `["HTTPS_PROXY=http://runner-proxy:3128", "REAKTOR_SCHLUESSEL_PFAD=/run/secrets/akd-reaktor.pem"]`,
	}
	return dockerTierYAML("akd", akd) +
		strings.TrimPrefix(dockerTierYAML("akd-agent", agent), "tiers:\n") +
		strings.TrimPrefix(dockerTierYAML("akd-reaktor", reaktor), "tiers:\n")
}

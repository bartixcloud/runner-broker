package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bartixcloud/runner-broker/docker"
)

const repoTestToken = "ghs_repo_token"

// fakeDockerDaemon filters List by label like the daemon and records removals.
type fakeDockerDaemon struct {
	containers []docker.Container
	selectors  [][]string
	removed    []string
	listErr    error
}

func (f *fakeDockerDaemon) List(_ context.Context, selectors ...string) ([]docker.Container, error) {
	f.selectors = append(f.selectors, selectors)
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

func (f *fakeDockerDaemon) Remove(_ context.Context, id string, _ bool) error {
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeDockerDaemon) removedIDs() []string { return f.removed }

func dockerContainer(f *fixture, id, name, tenant, tierName, state string, ageSeconds float64) docker.Container {
	return docker.Container{
		ID: id, Name: name, State: state,
		Created: f.now.Add(-time.Duration(ageSeconds * float64(time.Second))),
		Labels:  map[string]string{"bcx-managed": "ci", "bcx-tenant": tenant, "bcx-tier": tierName},
	}
}

const dockerTiersYAML = `
tiers:
  akd:
    backend: docker
    allowlist: ["*"]
    max_age: 6h
  akd-reaktor:
    backend: docker
    register_at: repo
    allowlist: ["alpha-org/reaktor"]
    max_age: 2h
`

// useDocker wires the fixture to a real tiers file and a fake daemon, with no
// incus project (a docker-only broker) and its own secret directory root.
func (f *fixture) useDocker(tiersYAML string, api *fakeDockerDaemon) string {
	f.t.Helper()
	dir := f.t.TempDir()
	p := filepath.Join(dir, "tiers.yml")
	if err := os.WriteFile(p, []byte(tiersYAML), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.env["BROKER_TIERS_FILE"] = p
	delete(f.env, "BROKER_INCUS_PROJECT")
	f.d.loadTiers = loadTiers
	f.d.newDockerClient = func(string) dockerOps { return api }
	f.d.mintRepoToken = func(int, string, string) (string, error) { return repoTestToken, nil }
	f.env["BROKER_REPO_INSTALLATION_ID"] = "9"
	f.env["BROKER_REPO_APP_ENV"] = "/etc/x/app-repo.env"
	f.env["BROKER_REPO_APP_KEY"] = "/etc/x/app-repo.pem"
	root := filepath.Join(dir, "run-secrets")
	if err := os.MkdirAll(root, 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.d.secretsDir = root
	return root
}

// runnersAt answers the runner list per path: the org's and the repo's.
func (f *fixture) runnersAt(org, repo string) {
	f.github = func(req *http.Request) *http.Response {
		if strings.HasPrefix(req.URL.Path, "/repos/") {
			return jsonResponse(repo, "")
		}
		return jsonResponse(org, "")
	}
}

func makeOrphanDir(t *testing.T, root, name string) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDockerContainerPastMaxAgeIsReapedEvenWhenBusy(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "alpha-org", "akd", "running", 7*3600)}
	f.runnersAt(`{"total_count":1,"runners":[{"name":"ci-akd-1-aaaaaa","busy":true}]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, f.logs.String())
	}
	if got := api.removedIDs(); len(got) != 1 || got[0] != "c1" {
		t.Errorf("removed = %v", got)
	}
	f.assertLogContains("rule=max-age")
}

func TestBusyContainerIsKept(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "alpha-org", "akd", "running", 3600)}
	f.runnersAt(`{"total_count":1,"runners":[{"name":"ci-akd-1-aaaaaa","busy":true}]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 || len(api.removedIDs()) != 0 {
		t.Errorf("exit %d removed %v\n%s", code, api.removedIDs(), f.logs.String())
	}
}

func TestDockerIdleContainerIsReapedAndTheZeroRunnerGuardSkipsIt(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "alpha-org", "akd", "running", 20*60)}
	f.runnersAt(`{"total_count":2,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 || len(api.removedIDs()) != 1 {
		t.Fatalf("positive control: exit %d removed %v\n%s", code, api.removedIDs(), f.logs.String())
	}
	api.removed = nil
	f.runnersAt(`{"total_count":0,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 || len(api.removedIDs()) != 0 {
		t.Errorf("zero runners reported: exit %d removed %v", code, api.removedIDs())
	}
	f.assertLogContains("skipping the docker idle rule")
}

func TestDockerExitedContainerIsReapedImmediately(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{
		dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "alpha-org", "akd", "exited", 5),
		dockerContainer(f, "c2", "ci-akd-2-bbbbbb", "alpha-org", "akd", "dead", 5),
		dockerContainer(f, "c3", "ci-akd-3-cccccc", "alpha-org", "akd", "created", 5),
	}
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, f.logs.String())
	}
	if got := api.removedIDs(); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Errorf("removed = %v, want the exited and the dead one only", got)
	}
}

func TestDockerListFailureSkipsDockerDeletesOnly(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{listErr: errors.New("daemon down")}
	root := f.useDocker(dockerTiersYAML+`
  build:
    image: x
    network: nat-ci
`, api)
	f.env["BROKER_INCUS_PROJECT"] = "juno"
	f.instances = []fakeInstance{idleInstance()}
	orphan := makeOrphanDir(t, root, "ci-akd-9-aaaaaa")
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 1 {
		t.Errorf("exit %d, want 1: a failed docker list must show in the unit state", code)
	}
	if len(f.deletes()) != 1 {
		t.Errorf("the incus part of the pass must still run: %v", f.deletes())
	}
	if len(api.removedIDs()) != 0 {
		t.Errorf("docker deletes with a failed list: %v", api.removedIDs())
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Error("a directory was swept although the container list failed")
	}
	f.assertLogContains("ERROR docker sweep failed")
}

func TestReapRemovesSecretDir(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	root := f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{
		dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "alpha-org", "akd", "exited", 60),
		dockerContainer(f, "c2", "ci-akd-2-bbbbbb", "alpha-org", "akd", "running", 60),
	}
	doomed := makeOrphanDir(t, root, "ci-akd-1-aaaaaa")
	kept := makeOrphanDir(t, root, "ci-akd-2-bbbbbb")
	orphan := makeOrphanDir(t, root, "ci-akd-3-cccccc") // its container was AutoRemoved
	f.runnersAt(`{"total_count":1,"runners":[{"name":"ci-akd-2-bbbbbb","busy":true}]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, f.logs.String())
	}
	for p, wantGone := range map[string]bool{doomed: true, orphan: true, kept: false} {
		_, err := os.Lstat(p)
		if gone := os.IsNotExist(err); gone != wantGone {
			t.Errorf("%s: gone=%v want %v", filepath.Base(p), gone, wantGone)
		}
	}
}

func TestReaperWithoutIncusTierDoesNotNeedIncusProject(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, f.logs.String())
	}
	if len(f.incusCalls) != 0 {
		t.Errorf("incus was called without a project: %v", f.incusCalls)
	}
}

func TestReaperStillRequiresIncusProjectWithIncusTier(t *testing.T) {
	f := newFixture(t)
	f.useDocker(dockerTiersYAML+"  build:\n    image: x\n", &fakeDockerDaemon{})
	if code := f.run(); code != 1 {
		t.Errorf("exit %d", code)
	}
	f.assertLogContains("BROKER_INCUS_PROJECT is required")
	if len(f.incusCalls) != 0 {
		t.Errorf("incus called: %v", f.incusCalls)
	}
}

func TestDockerTierOfAnotherOwnerDoesNotTouchTheDaemon(t *testing.T) {
	f := newFixture(t)
	f.useDocker(`
tiers:
  other:
    backend: docker
    allowlist: ["someone-else/x"]
`, nil)
	f.d.newDockerClient = func(string) dockerOps { t.Error("the daemon must not be touched"); return nil }
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 0 {
		t.Errorf("exit %d\n%s", code, f.logs.String())
	}
}

func TestReaperChecksBusyAtRepoPathWithRepoToken(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	api.containers = []docker.Container{dockerContainer(f, "c1", "ci-akd-reaktor-5-aaaaaa", "alpha-org", "akd-reaktor", "running", 30*60)}
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":1,"runners":[{"name":"ci-akd-reaktor-5-aaaaaa","busy":true}]}`)
	if code := f.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, f.logs.String())
	}
	if len(api.removedIDs()) != 0 {
		t.Errorf("a runner that is busy at its repo was reaped: %v", api.removedIDs())
	}
	sawRepo := false
	for _, req := range f.requests {
		auth := req.Header.Get("Authorization")
		if strings.HasPrefix(req.URL.Path, "/repos/alpha-org/reaktor/actions/runners") {
			sawRepo = true
			if auth != "Bearer "+repoTestToken {
				t.Errorf("repo request used %q", auth)
			}
		} else if auth != "Bearer "+testToken {
			t.Errorf("%s used %q, want the org token", req.URL.Path, auth)
		}
	}
	if !sawRepo {
		t.Error("the repo runners were never asked")
	}
}

func TestReaperSkipsRepoTierDeletesOnTokenFailureOnly(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	f.d.mintRepoToken = func(int, string, string) (string, error) { return "", errors.New("key expired") }
	api.containers = []docker.Container{
		dockerContainer(f, "c-akd", "ci-akd-1-aaaaaa", "alpha-org", "akd", "exited", 60),
		dockerContainer(f, "c-reaktor", "ci-akd-reaktor-5-bbbbbb", "alpha-org", "akd-reaktor", "exited", 60),
	}
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 1 {
		t.Errorf("exit %d, want 1: the failure must be visible", code)
	}
	if got := api.removedIDs(); len(got) != 1 || got[0] != "c-akd" {
		t.Errorf("removed = %v, want only the org-registered tier's container", got)
	}
	f.assertLogContains("repo App check failed")
	if strings.Contains(f.logs.String(), "key expired") && strings.Contains(f.logs.String(), repoTestToken) {
		t.Error("token leaked")
	}
}

func TestReaperRepoTierNeedsItsEnv(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	delete(f.env, "BROKER_REPO_INSTALLATION_ID")
	api.containers = []docker.Container{dockerContainer(f, "c1", "ci-akd-reaktor-5-aaaaaa", "alpha-org", "akd-reaktor", "exited", 60)}
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 1 || len(api.removedIDs()) != 0 {
		t.Errorf("exit %d removed %v", code, api.removedIDs())
	}
}

func TestDockerListReplyOutsideScopeAbortsDockerPass(t *testing.T) {
	f := newFixture(t)
	api := &fakeDockerDaemon{}
	f.useDocker(dockerTiersYAML, api)
	foreign := dockerContainer(f, "c1", "ci-akd-1-aaaaaa", "other-tenant", "akd", "exited", 60)
	foreign.Labels["bcx-tenant"] = "other-tenant"
	// A daemon that ignored the selector and returned another tenant's container.
	f.d.newDockerClient = func(string) dockerOps { return unfilteredDocker{[]docker.Container{foreign}, api} }
	f.runnersAt(`{"total_count":1,"runners":[]}`, `{"total_count":0,"runners":[]}`)
	if code := f.run(); code != 1 || len(api.removedIDs()) != 0 {
		t.Errorf("exit %d removed %v", code, api.removedIDs())
	}
}

type unfilteredDocker struct {
	all []docker.Container
	rec *fakeDockerDaemon
}

func (u unfilteredDocker) List(context.Context, ...string) ([]docker.Container, error) {
	return u.all, nil
}
func (u unfilteredDocker) Remove(ctx context.Context, id string, force bool) error {
	return u.rec.Remove(ctx, id, force)
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bartixcloud/runner-broker/docker"
)

const (
	// secretsRoot mirrors cmd/bcx-broker secretsRoot: one directory per container.
	secretsRoot = "/run/bcx-broker/secrets"

	dockerExited = "exited"
	dockerDead   = "dead"
)

// runnerNameRe mirrors cmd/bcx-broker runnerNameRe: only a name of this shape
// may become a path under secretsRoot.
var runnerNameRe = regexp.MustCompile(`^ci-[a-z0-9-]+-[0-9]+-[0-9a-f]{6}$`)

// dockerOps is the slice of the Docker client the reaper uses. Production is
// *docker.Client; tests swap a fake and never open a socket.
type dockerOps interface {
	List(context.Context, ...string) ([]docker.Container, error)
	Remove(context.Context, string, bool) error
}

// dockerSelector mirrors cmd/bcx-broker dockerSelector: managed by us, this
// tenant, and optionally one tier.
func dockerSelector(tenant, tierName string) []string {
	sel := []string{"bcx-managed=ci", "bcx-tenant=" + tenant}
	if tierName != "" {
		sel = append(sel, "bcx-tier="+tierName)
	}
	return sel
}

// dockerPass is what one sweep learned from the daemon: the containers to judge,
// the repo paths whose runners the busy check needs the second App for, and the
// client that will delete them.
type dockerPass struct {
	instances []instance
	tiers     []string
	repoPaths []string
	api       dockerOps
}

// dockerSweep lists, per usable docker tier, the containers of this tenant. No
// usable docker tier means no client and no daemon call, so a host without
// docker behaves exactly as before. Every reply entry is re-checked against the
// tenant/tier labels and the runner-name shape, as the hcloud list is: a reply
// that ignored the selector must not steer a delete.
func (d deps) dockerSweep(env map[string]string, tiers map[string]tier) (dockerPass, error) {
	var usable []string
	for name, t := range tiers {
		if t.Backend == backendDocker && tierIsUsable(t, env["BROKER_TARGET"]) {
			usable = append(usable, name)
		}
	}
	if len(usable) == 0 {
		return dockerPass{}, nil
	}
	slices.Sort(usable)
	if d.newDockerClient == nil {
		return dockerPass{}, errors.New("docker support is not wired into the reaper")
	}
	tenant := env["BROKER_TENANT"]
	if tenant == "" {
		return dockerPass{}, errors.New("BROKER_TENANT is required to list docker containers")
	}
	socket := env["BROKER_DOCKER_SOCKET"]
	if socket == "" {
		socket = docker.DefaultSocket
	}
	pass := dockerPass{tiers: usable, api: d.newDockerClient(socket)}
	for _, name := range usable {
		t := tiers[name]
		if t.RepoRegistered {
			if len(t.Allowlist) != 1 {
				return dockerPass{}, fmt.Errorf("docker tier %q registers at a repo and needs exactly one allowlist entry", name)
			}
			owner, repo, ok := strings.Cut(t.Allowlist[0], "/")
			if !ok || !ownerRE.MatchString(owner) || repo == "." || repo == ".." || !repoRE.MatchString(repo) {
				return dockerPass{}, fmt.Errorf("docker tier %q: allowlist entry %q is not owner/repo", name, t.Allowlist[0])
			}
			if p := "/repos/" + t.Allowlist[0]; !slices.Contains(pass.repoPaths, p) {
				pass.repoPaths = append(pass.repoPaths, p)
			}
		}
		cs, err := pass.api.List(context.Background(), dockerSelector(tenant, name)...)
		if err != nil {
			return dockerPass{}, fmt.Errorf("docker list tier %q: %w", name, err)
		}
		for _, c := range cs {
			if c.ID == "" || !runnerNameRe.MatchString(c.Name) {
				return dockerPass{}, fmt.Errorf("docker list tier %q returned container %q that is not a runner", name, c.Name)
			}
			if c.Labels["bcx-managed"] != "ci" || c.Labels["bcx-tenant"] != tenant || c.Labels["bcx-tier"] != name {
				return dockerPass{}, fmt.Errorf("docker list tier %q returned container %q outside the tenant/tier scope", name, c.Name)
			}
			if c.Created.IsZero() {
				return dockerPass{}, fmt.Errorf("docker list tier %q returned container %q without a creation time", name, c.Name)
			}
			pass.instances = append(pass.instances, instance{
				Backend: backendDocker, Tier: name, CID: c.ID, Name: c.Name,
				CreatedAt: unixSeconds(c.Created), Status: c.State, MaxAge: t.MaxAge, RepoTier: t.RepoRegistered,
			})
		}
	}
	return pass, nil
}

// removeDocker deletes one container and its secret directory. The name was
// validated when the pass listed it, and is checked again before it becomes a path.
func (d deps) removeDocker(api dockerOps, c reapCandidate) error {
	if err := api.Remove(context.Background(), c.CID, true); err != nil {
		return err
	}
	if !runnerNameRe.MatchString(c.Name) {
		return fmt.Errorf("refusing to remove the secret dir of %q: not a runner name", c.Name)
	}
	return os.RemoveAll(filepath.Join(d.secretsRoot(), c.Name))
}

func (d deps) secretsRoot() string {
	if d.secretsDir != "" {
		return d.secretsDir
	}
	return secretsRoot
}

// repoRunners reads, with the second App's token, the busy runners and the total
// at every repo path a repo-registered tier uses. Any failure is an error for
// the caller to turn into "skip those tiers", never into an empty answer.
func (d deps) repoRunners(env map[string]string, paths []string) (busy map[string]struct{}, total int, err error) {
	if d.mintRepoToken == nil {
		return nil, 0, errors.New("repo App token support is not wired into the reaper")
	}
	id, err := parseRepoInstallationID(env["BROKER_REPO_INSTALLATION_ID"])
	if err != nil {
		return nil, 0, err
	}
	appEnv, key := env["BROKER_REPO_APP_ENV"], env["BROKER_REPO_APP_KEY"]
	if !filepath.IsAbs(appEnv) || !filepath.IsAbs(key) {
		return nil, 0, errors.New("BROKER_REPO_APP_ENV and BROKER_REPO_APP_KEY must be absolute paths")
	}
	token, err := d.mintRepoToken(id, appEnv, key)
	if err != nil {
		return nil, 0, fmt.Errorf("repo App token: %w", err)
	}
	busy = make(map[string]struct{})
	for _, p := range paths {
		names, err := d.busyRunnerNames(p, token)
		if err != nil {
			return nil, 0, err
		}
		for n := range names {
			busy[n] = struct{}{}
		}
		c, err := d.runnerTotal(p, token)
		if err != nil {
			return nil, 0, err
		}
		total += c
	}
	return busy, total, nil
}

func parseRepoInstallationID(s string) (int, error) {
	id, err := parseInstallationID(s)
	if err != nil {
		return 0, errors.New("BROKER_REPO_INSTALLATION_ID is not a positive integer")
	}
	return id, nil
}

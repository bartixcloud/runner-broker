package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Final review, finding 2: the denylist missed the broker's own config, the incus
// socket directory, the daemon's data and the user homes, and a static mount could
// reach another job's key directory through the key-root exception.
func TestDockerTierRejectsMoreHostPathsWithoutTrusted(t *testing.T) {
	for _, src := range []string{
		"/etc/bcx-broker", "/etc/bcx-broker/ekd-akd.env", "/var/lib/incus", "/var/lib/incus/unix.socket",
		"/var/lib/docker", "/var/lib", "/root", "/root/.ssh", "/home", "/home/deploy", "/boot", "/etc/ssh",
		secretsRoot + "/ci-akd-agent-1-abcdef", "/run/bcx-broker/ekd-akd.sock",
	} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + src + `:/m:ro"]`}), "mount")
	}
}

func TestDockerTierRejectsDefaultNetworkWithoutTrusted(t *testing.T) {
	for _, n := range []string{"default", "Default", "container:abc"} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"network": n}), "network")
	}
}

func TestDockerTierRejectsMountSourceThatCannotBeResolved(t *testing.T) {
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil { // ELOOP: EvalSymlinks fails, not "does not exist"
		t.Fatal(err)
	}
	wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + loop + `:/m:ro"]`}), "mount")
}

// Final review, finding 3: an idle JIT runner takes any queued job with its labels,
// so an org-level runner holding a key could be handed another repo's job. A tier
// with keys must be bound to one repo at registration.
func TestDockerTierWithSecretsMustRegisterAtRepo(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{
		"secrets": "[KEY_X]", "run_gate": "default-branch-manual", "register_at": "org", "runner_group": "Default",
		"secret_files": `[{secret: KEY_X, path: /run/secrets/k, decode: base64}]`,
	}), "register_at: repo")
}

// Final review, finding 1: a docker tier of another owner must not make a broker
// without a docker client fail its listing (startup and every reconcile pass).
func TestRunningRunnersAllSkipsDockerTierOfAnotherOwner(t *testing.T) {
	useDocker(t, nil) // no docker client, tenant owner ekd-akd
	tiers := dockerTiers(t)
	for name, tr := range tiers {
		tr.Allowlist = []string{"jonesh-de/app"}
		tiers[name] = tr
	}
	got, err := runningRunnersAll(tiers)
	if err != nil || len(got) != 0 {
		t.Fatalf("runningRunnersAll = %v, %v; want no error and nothing listed", got, err)
	}
}

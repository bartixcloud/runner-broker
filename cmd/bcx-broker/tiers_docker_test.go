package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// dockerTierYAML renders one docker tier: an untrusted, org-registered profile
// by default. Fields override; the value "-" omits a key.
func dockerTierYAML(name string, fields map[string]string) string {
	defaults := map[string]string{
		"backend": "docker", "image": "runner-img:1", "network": "runner-agent", "user": `"1001"`,
		"mem": "4GiB", "admit_mem": "2GiB", "max_runners": "1", "allowlist": `["ekd-akd/reaktor"]`,
		"secrets": "[]", "runner_group": "Default",
	}
	for k, v := range fields {
		defaults[k] = v
	}
	var keys []string
	for k := range defaults {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString("tiers:\n  " + name + ":\n")
	for _, k := range keys {
		if defaults[k] != "-" {
			b.WriteString("    " + k + ": " + defaults[k] + "\n")
		}
	}
	return b.String()
}

// akdTierFields is the trusted profile the box runs today (plan Task 9).
func akdTierFields() map[string]string {
	return map[string]string{
		"trusted": "true", "user": `"0"`, "network": "bridge", "mem": "6GiB", "mem_limit": "false", "admit_mem": "1GiB",
		"max_runners": "4", "allowlist": `["*"]`, "max_age": "6h",
		"mounts": `["/var/run/docker.sock:/var/run/docker.sock", "/opt/nuklaut:/opt/nuklaut", "/etc/nuklaut:/etc/nuklaut:ro"]`,
	}
}

func wantTierError(t *testing.T, content, substr string) {
	t.Helper()
	_, err := loadTierYAML(t, content)
	if err == nil {
		t.Fatalf("tier accepted, want error containing %q\n%s", substr, content)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error = %v, want it to contain %q", err, substr)
	}
}

func TestDockerTierMinimalValid(t *testing.T) {
	tiers, err := loadTierYAML(t, dockerTierYAML("akd-agent", nil))
	if err != nil {
		t.Fatal(err)
	}
	got := tiers["akd-agent"]
	if got.Backend != backendDocker || got.Backend.String() != "docker" {
		t.Errorf("backend = %v", got.Backend)
	}
	if got.User != "1001" || got.Trusted || !got.MemLimit || got.PidsLimit != 1024 || got.MaxAge != 2*time.Hour {
		t.Errorf("defaults wrong: %+v", got)
	}
	if got.MemBytes != 4<<30 || got.AdmitMem != 2<<30 {
		t.Errorf("mem=%d admit=%d", got.MemBytes, got.AdmitMem)
	}
	if got.RegisterAt != registerOrg || got.RunGate != gateNone || got.RunnerGroup != "Default" {
		t.Errorf("registration defaults wrong: %+v", got)
	}
}

func TestDockerTierRejectsSocketMountWithoutTrusted(t *testing.T) {
	for _, m := range []string{
		"/var/run/docker.sock:/var/run/docker.sock:ro",
		"/run/docker.sock:/s:ro",
		"/opt/nuklaut:/opt/nuklaut:ro",
		"/etc/nuklaut:/etc/nuklaut:ro",
	} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + m + `"]`}), "mount")
	}
}

func TestDockerTierRejectsRootUserWithoutTrusted(t *testing.T) {
	for _, u := range []string{`"0"`, `0`, `"00"`, `root`, `"1001:1001"`, `"-1"`, `""`} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"user": u}), "user")
	}
}

func TestDockerTierRejectsMountsEscapingViaDotDot(t *testing.T) {
	for _, src := range []string{
		"/run/bcx-broker/secrets/../../var/run/docker.sock",
		"/etc/nuklaut/",
		"//var//run//docker.sock",
		"/run/bcx-broker/secrets/../..",
		"/run/bcx-broker/secrets",
		"/",
		"/var",
		"/etc",
		"/opt",
		"/proc/1/root",
		"/sys",
		"/dev/mem",
		"/var/run",
		"/run",
		"relative/path",
	} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + src + `:/m:ro"]`}), "mount")
	}
}

func TestDockerTierRejectsSymlinkedMountSource(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var -> /private/var
	if err != nil {
		t.Fatal(err)
	}
	prot := filepath.Join(dir, "prot")
	if err := os.Mkdir(prot, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "innocent")
	if err := os.Symlink(prot, link); err != nil {
		t.Fatal(err)
	}
	old := protectedMountRoots
	protectedMountRoots = append(append([]string{}, old...), prot)
	t.Cleanup(func() { protectedMountRoots = old })
	wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + link + `:/m:ro"]`}), "mount")
}

func TestDockerTierRejectsWritableMountWithoutTrusted(t *testing.T) {
	dir := t.TempDir()
	wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + dir + `:/m"]`}), "read-only")
	wantTierError(t, dockerTierYAML("x", map[string]string{"mounts": `["` + dir + `:/m:rw"]`}), "read-only")
	if _, err := loadTierYAML(t, dockerTierYAML("x", map[string]string{"mounts": `["` + dir + `:/m:ro"]`})); err != nil {
		t.Errorf("a read-only harmless mount must pass: %v", err)
	}
}

func TestMountAllowedNeverAllowsKeyRootBelowRoot(t *testing.T) {
	if err := mountAllowed(secretsRoot+"/ci-x-1-abcdef", false); err == nil {
		t.Error("a configured mount must not reach a per-container key directory")
	}
	if err := mountAllowed("/run/bcx-broker/secrets", false); err == nil {
		t.Error("the secrets root itself exposes every container's secrets")
	}
	if err := mountAllowed("/var/run/docker.sock", true); err != nil {
		t.Errorf("trusted tier may mount the socket: %v", err)
	}
	if err := mountAllowed("relative", true); err == nil {
		t.Error("a relative source is never valid")
	}
}

func TestDockerTierRejectsHostAndEdgeNetwork(t *testing.T) {
	for _, n := range []string{"host", "bridge", "edge", "container:abc", "Host", "EDGE"} {
		wantTierError(t, dockerTierYAML("x", map[string]string{"network": n}), "network")
	}
}

func TestTrustedTierWithStarAllowlistIsValid(t *testing.T) {
	tiers, err := loadTierYAML(t, dockerTierYAML("akd", akdTierFields()))
	if err != nil {
		t.Fatal(err)
	}
	a := tiers["akd"]
	if !a.Trusted || a.MemLimit || a.User != "0" || a.MaxAge != 6*time.Hour || len(a.Mounts) != 3 || a.Allowlist[0] != "*" {
		t.Errorf("akd = %+v", a)
	}
}

func TestTrustedTierRejectsSecretsSecretFilesRepoRegistrationAndGate(t *testing.T) {
	cases := map[string]map[string]string{
		"secrets":      {"secrets": "[SOME_SECRET]"},
		"secret_files": {"secret_files": `[{secret: SOME_SECRET, path: /run/secrets/x}]`},
		"register_at":  {"register_at": "repo", "allowlist": `["ekd-akd/reaktor"]`, "runner_group": "-", "run_gate": "default-branch-manual"},
		"run_gate":     {"run_gate": "default-branch-manual", "allowlist": `["ekd-akd/reaktor"]`},
	}
	for name, over := range cases {
		f := akdTierFields()
		for k, v := range over {
			f[k] = v
		}
		_, err := loadTierYAML(t, dockerTierYAML("akd", f))
		if err == nil || !strings.Contains(err.Error(), "trusted") {
			t.Errorf("%s: trusted tier accepted (err=%v)", name, err)
		}
	}
}

func TestStarAllowlistOnlyInTrustedTier(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"allowlist": `["*"]`}), `"*"`)
	wantTierError(t, dockerTierYAML("x", map[string]string{"allowlist": `["ekd-akd/*"]`}), "owner/repo")
	wantTierError(t, dockerTierYAML("x", map[string]string{"allowlist": `["ekd-akd"]`}), "owner/repo")
}

func TestTierWithSecretsOrRepoRegistrationNeedsRunGate(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"secrets": "[SOME_SECRET]"}), "run_gate")
	wantTierError(t, dockerTierYAML("x", map[string]string{"register_at": "repo", "runner_group": "-"}), "run_gate")
	ok := map[string]string{"register_at": "repo", "runner_group": "-", "run_gate": "default-branch-manual", "secrets": "[SOME_SECRET]"}
	tiers, err := loadTierYAML(t, dockerTierYAML("x", ok))
	if err != nil {
		t.Fatal(err)
	}
	if got := tiers["x"]; got.RegisterAt != registerRepo || got.RunGate != gateDefaultBranchManual {
		t.Errorf("parsed %+v", got)
	}
}

func TestRepoRegisteredTierRejectsRunnerGroupKeyAtLoad(t *testing.T) {
	f := map[string]string{"register_at": "repo", "run_gate": "default-branch-manual", "runner_group": "Default"}
	wantTierError(t, dockerTierYAML("x", f), "runner_group")
}

func TestOrgRegisteredDockerTierNeedsRunnerGroup(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"runner_group": "-"}), "runner_group")
}

func TestAgentTierNeedsExactlyOneRepo(t *testing.T) {
	two := map[string]string{"run_gate": "default-branch-manual", "allowlist": `["ekd-akd/reaktor", "ekd-akd/other"]`}
	wantTierError(t, dockerTierYAML("x", two), "exactly one")
	reg := map[string]string{"register_at": "repo", "runner_group": "-", "run_gate": "default-branch-manual", "allowlist": `["ekd-akd/reaktor", "ekd-akd/other"]`}
	wantTierError(t, dockerTierYAML("x", reg), "exactly one")
}

func TestSecretFilePathMustBeUnderRunSecrets(t *testing.T) {
	base := map[string]string{"register_at": "repo", "runner_group": "-", "secrets": "[SOME_SECRET]", "run_gate": "default-branch-manual"}
	for _, p := range []string{"/etc/passwd", "/run/secrets/../../etc/passwd", "/run/secrets", "/run/secrets/", "relative", "/run/secretsx/a"} {
		f := map[string]string{"secret_files": `[{secret: SOME_SECRET, path: "` + p + `"}]`}
		for k, v := range base {
			f[k] = v
		}
		wantTierError(t, dockerTierYAML("x", f), "path")
	}
}

func TestSecretFileNeedsDeclaredSecret(t *testing.T) {
	f := map[string]string{
		"register_at": "repo", "runner_group": "-", "secrets": "[SOME_SECRET]", "run_gate": "default-branch-manual",
		"secret_files": `[{secret: OTHER_SECRET, path: /run/secrets/o}]`,
	}
	wantTierError(t, dockerTierYAML("x", f), "OTHER_SECRET")
	f["secret_files"] = `[{secret: SOME_SECRET, path: /run/secrets/a}, {secret: SOME_SECRET, path: /run/secrets/b}]`
	wantTierError(t, dockerTierYAML("x", f), "more than once")
	f["secret_files"] = `[{secret: SOME_SECRET, path: /run/secrets/a, decode: rot13}]`
	wantTierError(t, dockerTierYAML("x", f), "decode")
	f["secret_files"] = `[{secret: SOME_SECRET, path: /run/secrets/a, mode: "0777"}]`
	wantTierError(t, dockerTierYAML("x", f), "mode")
}

func TestSecretFileParsesDecodeAndPath(t *testing.T) {
	f := map[string]string{
		"register_at": "repo", "runner_group": "-", "secrets": "[SOME_SECRET]", "run_gate": "default-branch-manual",
		"secret_files": `[{secret: SOME_SECRET, path: /run/secrets/akd-reaktor.pem, decode: base64}]`,
	}
	tiers, err := loadTierYAML(t, dockerTierYAML("x", f))
	if err != nil {
		t.Fatal(err)
	}
	sf := tiers["x"].SecretFiles
	if len(sf) != 1 || sf[0].Secret != "SOME_SECRET" || sf[0].Path != "/run/secrets/akd-reaktor.pem" || sf[0].Decode != decodeBase64 {
		t.Errorf("secret_files = %+v", sf)
	}
}

func TestSecretFilePathsMustNotCollide(t *testing.T) {
	f := map[string]string{
		"secrets": "[AAA_SECRET, BBB_SECRET]", "run_gate": "default-branch-manual",
		"secret_files": `[{secret: AAA_SECRET, path: /run/secrets/BBB_SECRET}]`,
	}
	wantTierError(t, dockerTierYAML("x", f), "collide")
}

func TestSecretNamesAreShellSafeUpperCase(t *testing.T) {
	for _, n := range []string{"lower", "A", "AB", "1ABC", "A-B-C", "A B C"} {
		f := map[string]string{"secrets": `["` + n + `"]`, "run_gate": "default-branch-manual"}
		wantTierError(t, dockerTierYAML("x", f), "secrets")
	}
}

func TestAdmitMemAboveMemRejected(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"mem": "1GiB", "admit_mem": "2GiB"}), "admit_mem")
	wantTierError(t, dockerTierYAML("x", map[string]string{"admit_mem": "lots"}), "admit_mem")
}

func TestDockerTierRejectsIncusKeys(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"server_type": "cpx42"}), "server_type")
	wantTierError(t, dockerTierYAML("x", map[string]string{"disk": "30GiB"}), "disk")
	tiers, err := loadTierYAML(t, dockerTierYAML("x", map[string]string{"cpu": `"1.5"`}))
	if err != nil {
		t.Fatalf("cpu is optional-allowed: %v", err)
	}
	if tiers["x"].CPUNano != 1_500_000_000 {
		t.Errorf("CPUNano = %d", tiers["x"].CPUNano)
	}
}

func TestIncusTierRejectsDockerKeys(t *testing.T) {
	wantTierError(t, tierYAML("build", map[string]string{"user": `"0"`}), "user")
	wantTierError(t, tierYAML("build", map[string]string{"admit_mem": "1GiB"}), "admit_mem")
}

func TestDockerTierEnvIsValidatedAndNeverNamesJIT(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"env": `["no equals sign"]`}), "env")
	wantTierError(t, dockerTierYAML("x", map[string]string{"env": `["ACTIONS_RUNNER_INPUT_JITCONFIG=x"]`}), "ACTIONS_RUNNER_INPUT_JITCONFIG")
	f := map[string]string{"register_at": "repo", "runner_group": "-", "secrets": "[SOME_SECRET]", "run_gate": "default-branch-manual", "env": `["SOME_SECRET=leak"]`}
	wantTierError(t, dockerTierYAML("x", f), "SOME_SECRET")
	if _, err := loadTierYAML(t, dockerTierYAML("x", map[string]string{"env": `["HTTPS_PROXY=http://p:3128"]`})); err != nil {
		t.Errorf("plain env must pass: %v", err)
	}
}

func TestDockerTierMaxAgeAndPidsLimitAreValidated(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"max_age": "0s"}), "max_age")
	wantTierError(t, dockerTierYAML("x", map[string]string{"pids_limit": "0"}), "pids_limit")
	wantTierError(t, dockerTierYAML("x", map[string]string{"pids_limit": "1.5"}), "pids_limit")
	wantTierError(t, dockerTierYAML("x", map[string]string{"trusted": "yes please"}), "trusted")
	wantTierError(t, dockerTierYAML("x", map[string]string{"mem_limit": "1"}), "mem_limit")
}

func TestDockerTierUnknownEnumValuesFailStart(t *testing.T) {
	wantTierError(t, dockerTierYAML("x", map[string]string{"register_at": "everywhere"}), "register_at")
	wantTierError(t, dockerTierYAML("x", map[string]string{"run_gate": "sometimes"}), "run_gate")
}

func TestEnumStringsAreClosed(t *testing.T) {
	if decodeNone.String() != "none" || decodeBase64.String() != "base64" ||
		registerOrg.String() != "org" || registerRepo.String() != "repo" ||
		gateNone.String() != "none" || gateDefaultBranchManual.String() != "default-branch-manual" {
		t.Error("enum String() drifted from the tiers.yml spelling")
	}
}

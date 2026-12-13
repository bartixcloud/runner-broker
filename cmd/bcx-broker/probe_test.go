package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// probeFixture is a complete broker environment for the probe subcommand: tiers
// file, env, fake daemon, own secrets root.
type probeFixture struct {
	f      *fakeDockerAPI
	env    map[string]string
	root   string
	script string
}

func newProbeFixture(t *testing.T) *probeFixture {
	t.Helper()
	// cfg.apply() writes process globals; give them back after the test.
	for _, p := range []*string{&tenant, &targetKind, &target, &tenantOwner, &incusProject, &tiersFile, &socketPath, &diskPool, &ageKey, &secretsAge} {
		swap(t, p, *p)
	}
	swap(t, &installationID, installationID)
	swap(t, &runnerGroupDefault, runnerGroupDefault)
	swap(t, &memFloorBytes, memFloorBytes)
	swap(t, &diskFloorBytes, diskFloorBytes)
	swap(t, &maxTotalRunners, maxTotalRunners)
	swap(t, &repos, repos)

	f := &fakeDockerAPI{logOut: []byte("probe output\n")}
	root := useDocker(t, f)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	swap(t, &newDockerClient, func(string) dockerOps { return f })
	captureLog(t)

	dir := t.TempDir()
	tiersPath := filepath.Join(dir, "tiers.yml")
	if err := os.WriteFile(tiersPath, []byte(dockerTiersDoc()), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "probe.sh")
	if err := os.WriteFile(script, []byte("echo hello\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"BROKER_TENANT": "ekd-akd", "BROKER_TARGET": "ekd-akd", "BROKER_INSTALLATION_ID": "42",
		"BROKER_SOCKET": "/run/bcx-broker/ekd-akd.sock", "BROKER_TIERS_FILE": tiersPath,
		"BROKER_MAX_TOTAL": "4", "BROKER_MEM_FLOOR": "1MiB", "BROKER_SECRETS_FROM_ENV": "1",
		"BROKER_REPO_INSTALLATION_ID": "9", "BROKER_REPO_APP_ENV": "/etc/x/app-repo.env", "BROKER_REPO_APP_KEY": "/etc/x/app-repo.pem",
		"REAKTOR_APP_KEY_B64": base64.StdEncoding.EncodeToString([]byte("-----BEGIN PRIVATE KEY-----\nPROBEKEY\n")),
	}
	return &probeFixture{f: f, env: env, root: root, script: script}
}

func (p *probeFixture) run(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = probeMain(args, lookupOf(p.env), &out, &errb)
	return code, out.String(), errb.String()
}

func TestProbeUsesTheSameCreateRequestAsAJob(t *testing.T) {
	p := newProbeFixture(t)
	code, out, errOut := p.run("--tier", "akd-agent", "--script", p.script, "--env", "PROBE_X=1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "probe output") {
		t.Errorf("stdout = %q", out)
	}
	if p.f.createCount() != 1 {
		t.Fatalf("creates = %d", p.f.createCount())
	}
	got := p.f.creates[0]

	spec := dockerSpec(dockerTiers(t), "akd-agent", 0, nil)
	spec.Name, spec.JIT = got.Name, ""
	want := buildCreateRequest(spec, filepath.Join(p.root, got.Name))
	want.Env = slices.DeleteFunc(want.Env, func(e string) bool { return strings.HasPrefix(e, jitEnvName+"=") })
	want.Env = append(want.Env, "PROBE_X=1")
	want.Entrypoint = []string{"/bin/sh", "-c"}
	want.Cmd = []string{"echo hello\nexit 0\n"}
	want.Labels["bcx-probe"] = "1"
	want.HostConfig.AutoRemove = false // the probe reads the exit code and the output before removing it itself
	if !reflect.DeepEqual(got, want) {
		t.Errorf("probe differs from a job beyond the documented fields:\n got  %+v\n want %+v", got, want)
	}
	if got.Labels["bcx-managed"] != "ci" || got.Labels["bcx-tier"] != "akd-agent" {
		t.Errorf("labels %v: a probe must count like a job", got.Labels)
	}
	for _, e := range got.Env {
		if strings.HasPrefix(e, jitEnvName) {
			t.Error("a probe has no registration")
		}
	}
}

func TestProbeKeepsTheKeyMountOfTheReaktorProfile(t *testing.T) {
	p := newProbeFixture(t)
	if code, _, errOut := p.run("--tier", "akd-reaktor", "--script", p.script); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	got := p.f.creates[0]
	if len(got.HostConfig.Binds) != 1 || !strings.HasSuffix(got.HostConfig.Binds[0], ":/run/secrets/akd-reaktor.pem:ro") {
		t.Errorf("binds = %v", got.HostConfig.Binds)
	}
	if !slices.Contains(got.Env, "REAKTOR_SCHLUESSEL_PFAD=/run/secrets/akd-reaktor.pem") {
		t.Errorf("env = %v", got.Env)
	}
}

func TestProbeRefusesUnknownTier(t *testing.T) {
	p := newProbeFixture(t)
	for _, tier := range []string{"nope", "", "build"} {
		if code, _, _ := p.run("--tier", tier, "--script", p.script); code != 2 {
			t.Errorf("tier %q: exit %d, want 2", tier, code)
		}
	}
	if p.f.createCount() != 0 {
		t.Error("a container was created for a refused tier")
	}
}

func TestProbeUsageErrorsExitTwo(t *testing.T) {
	p := newProbeFixture(t)
	cases := [][]string{
		{},
		{"--tier", "akd-agent"},
		{"--tier", "akd-agent", "--script", "/no/such/file"},
		{"--tier", "akd-agent", "--script", p.script, "--env", "novalue"},
		{"--tier", "akd-agent", "--script", p.script, "--env", jitEnvName + "=x"},
		{"--tier", "akd-agent", "--script", p.script, "--bogus"},
	}
	for _, args := range cases {
		if code, _, _ := p.run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if p.f.createCount() != 0 {
		t.Error("a container was created for bad usage")
	}
}

func TestProbeCountsAgainstTotalCap(t *testing.T) {
	p := newProbeFixture(t)
	for i := 1; i <= 3; i++ {
		p.f.add("ci-akd-"+string(rune('0'+i))+"-aaaaa"+string(rune('0'+i)), "akd")
	}
	if code, _, errOut := p.run("--tier", "akd-agent", "--script", p.script); code != 0 {
		t.Fatalf("the fourth slot of the box must be usable: exit %d %s", code, errOut)
	}
	p.f.add("ci-akd-9-bbbbb9", "akd") // the probe is gone; a fourth job now holds the box at 4
	p.f.add("ci-akd-8-bbbbb8", "akd")
	before := p.f.createCount()
	if code, _, _ := p.run("--tier", "akd-agent", "--script", p.script); code != 3 || p.f.createCount() != before {
		t.Errorf("a full box must refuse the probe with exit 3 (got %d)", code)
	}
}

func TestProbePropagatesExitCode(t *testing.T) {
	p := newProbeFixture(t)
	p.f.exitCode = 7
	if code, out, _ := p.run("--tier", "akd-agent", "--script", p.script); code != 7 || !strings.Contains(out, "probe output") {
		t.Errorf("exit %d stdout %q", code, out)
	}
}

func TestProbeAlwaysRemovesContainer(t *testing.T) {
	cases := map[string]func(p *probeFixture){
		"success":    func(p *probeFixture) {},
		"nonzero":    func(p *probeFixture) { p.f.exitCode = 1 },
		"wait error": func(p *probeFixture) { p.f.waitErr = errDaemonDown },
		"logs error": func(p *probeFixture) { p.f.logErr = errDaemonDown },
		"start fail": func(p *probeFixture) { p.f.startErr = errDaemonDown },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			p := newProbeFixture(t)
			setup(p)
			p.run("--tier", "akd-reaktor", "--script", p.script)
			if p.f.createCount() != 1 {
				t.Fatalf("creates = %d", p.f.createCount())
			}
			if len(p.f.removes) != 1 || len(p.f.names()) != 0 {
				t.Errorf("container left behind: removes=%v left=%v", p.f.removes, p.f.names())
			}
			if entries, _ := os.ReadDir(p.root); len(entries) != 0 {
				t.Errorf("key directory left behind: %v", entries)
			}
		})
	}
}

func TestProbeNeverPrintsTheKey(t *testing.T) {
	p := newProbeFixture(t)
	p.f.waitErr = errDaemonDown
	_, out, errOut := p.run("--tier", "akd-reaktor", "--script", p.script)
	for _, s := range []string{out, errOut} {
		if strings.Contains(s, "PROBEKEY") || strings.Contains(s, p.env["REAKTOR_APP_KEY_B64"]) {
			t.Errorf("the key reached the output: %q", s)
		}
	}
}

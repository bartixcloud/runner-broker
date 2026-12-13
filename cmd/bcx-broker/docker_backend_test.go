package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func dockerSpec(tiers map[string]tier, tierName string, jobID int, secrets map[string]string) launchSpec {
	return launchSpec{
		Name: fmt.Sprintf("ci-%s-%d-abcdef", tierName, jobID), Tier: tierName, JobID: jobID,
		Config: tiers[tierName], JIT: "JITVALUE", Secrets: secrets,
	}
}

func TestBuildCreateRequestAgentProfile(t *testing.T) {
	useDocker(t, nil)
	req := buildCreateRequest(dockerSpec(dockerTiers(t), "akd-agent", 7, nil), "/unused")
	hc := req.HostConfig
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
		t.Errorf("CapDrop=%v SecurityOpt=%v", hc.CapDrop, hc.SecurityOpt)
	}
	if req.User != "1001" || hc.NetworkMode != "runner-agent" || !hc.AutoRemove || hc.Privileged || hc.PidsLimit != 1024 {
		t.Errorf("request = %+v", req)
	}
	for _, b := range hc.Binds {
		if strings.Contains(b, "docker.sock") || strings.Contains(b, "nuklaut") {
			t.Errorf("agent profile binds %q", b)
		}
	}
	if !slices.Contains(req.Env, "HTTPS_PROXY=http://runner-proxy:3128") || !slices.Contains(req.Env, "ACTIONS_RUNNER_INPUT_JITCONFIG=JITVALUE") {
		t.Errorf("env = %v", req.Env)
	}
	if hc.Memory != 4<<30 || hc.Tmpfs["/tmp"] != "rw,nosuid,size=1g" {
		t.Errorf("memory=%d tmpfs=%v", hc.Memory, hc.Tmpfs)
	}
	want := map[string]string{"bcx-managed": "ci", "bcx-tenant": "ekd-akd", "bcx-tier": "akd-agent", "bcx-job": "7"}
	for k, v := range want {
		if req.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, req.Labels[k], v)
		}
	}
	if req.Name != "ci-akd-agent-7-abcdef" {
		t.Errorf("name = %q", req.Name)
	}
}

func TestBuildCreateRequestReaktorProfileMountsSecretsReadOnlyFromPerContainerDir(t *testing.T) {
	useDocker(t, nil)
	spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": "x"})
	req := buildCreateRequest(spec, "/run/bcx-broker/secrets/"+spec.Name)
	want := "/run/bcx-broker/secrets/" + spec.Name + "/REAKTOR_APP_KEY_B64:/run/secrets/akd-reaktor.pem:ro"
	if !slices.Equal(req.HostConfig.Binds, []string{want}) {
		t.Errorf("binds = %v, want [%s]", req.HostConfig.Binds, want)
	}
	if !slices.Contains(req.Env, "REAKTOR_SCHLUESSEL_PFAD=/run/secrets/akd-reaktor.pem") {
		t.Errorf("env = %v", req.Env)
	}
}

func TestBuildCreateRequestAkdProfileKeepsSocketAndRoot(t *testing.T) {
	useDocker(t, nil)
	req := buildCreateRequest(dockerSpec(dockerTiers(t), "akd", 1, nil), "/unused")
	wantBinds := []string{"/var/run/docker.sock:/var/run/docker.sock", "/opt/nuklaut:/opt/nuklaut", "/etc/nuklaut:/etc/nuklaut:ro"}
	hc := req.HostConfig
	if !slices.Equal(hc.Binds, wantBinds) {
		t.Errorf("binds = %v", hc.Binds)
	}
	if (req.User != "" && req.User != "0") || len(hc.CapDrop) != 0 || hc.Privileged || !hc.AutoRemove {
		t.Errorf("akd must run as today (root, caps kept, never privileged): %+v", req)
	}
	if hc.Memory != 0 || hc.NetworkMode != "bridge" || len(hc.SecurityOpt) != 0 || hc.Tmpfs != nil {
		t.Errorf("akd must not gain limits it does not have today: %+v", hc)
	}
}

func TestSecretsAreFilesNotEnv(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	pem := "-----BEGIN PRIVATE KEY-----\nSUPERSECRETPEM\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(pem))
	spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": b64})
	if err := (dockerBackend{}).Launch(spec); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(f.creates[0])
	for _, leak := range []string{b64, "SUPERSECRETPEM"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the create request carries the secret value: %s", raw)
		}
	}
	got, err := os.ReadFile(filepath.Join(root, spec.Name, "REAKTOR_APP_KEY_B64"))
	if err != nil || string(got) != pem {
		t.Errorf("secret file = %q, %v", got, err)
	}
}

func TestSecretFileIsDecodedBase64AtDeclaredPath(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	b64 := base64.StdEncoding.EncodeToString([]byte("PEMTEXT\n")) + "\n" // a trailing newline from `base64` must not break it
	spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": b64})
	if err := (dockerBackend{}).Launch(spec); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, spec.Name)
	wantBind := filepath.Join(dir, "REAKTOR_APP_KEY_B64") + ":/run/secrets/akd-reaktor.pem:ro"
	if binds := f.creates[0].HostConfig.Binds; !slices.Equal(binds, []string{wantBind}) {
		t.Errorf("binds = %v", binds)
	}
	fi, err := os.Stat(filepath.Join(dir, "REAKTOR_APP_KEY_B64"))
	if err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("file mode = %v, %v; want 0444", fi.Mode().Perm(), err)
	}
	di, err := os.Stat(dir)
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, %v; want 0700", di.Mode().Perm(), err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "REAKTOR_APP_KEY_B64")); string(got) != "PEMTEXT\n" {
		t.Errorf("decoded content = %q", got)
	}
}

func TestRawSecretWithoutSecretFilesGoesToRunSecretsName(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	tr, err := loadTierYAML(t, dockerTierYAML("akd-agent", map[string]string{
		"register_at": "repo", "runner_group": "-", "run_gate": "default-branch-manual", "secrets": "[OLLAMA_API_KEY]"}))
	if err != nil {
		t.Fatal(err)
	}
	spec := dockerSpec(tr, "akd-agent", 3, map[string]string{"OLLAMA_API_KEY": "rawvalue"})
	if err := (dockerBackend{}).Launch(spec); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, spec.Name, "OLLAMA_API_KEY") + ":/run/secrets/OLLAMA_API_KEY:ro"
	if binds := f.creates[0].HostConfig.Binds; !slices.Equal(binds, []string{want}) {
		t.Errorf("binds = %v", binds)
	}
	if got, _ := os.ReadFile(filepath.Join(root, spec.Name, "OLLAMA_API_KEY")); string(got) != "rawvalue" {
		t.Errorf("raw secret = %q", got)
	}
}

func TestSecretDirIsRemovedWhenStartFails(t *testing.T) {
	f := &fakeDockerAPI{startErr: errors.New("start refused")}
	root := useDocker(t, f)
	spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": base64.StdEncoding.EncodeToString([]byte("k"))})
	err := (dockerBackend{}).Launch(spec)
	if !errors.Is(err, errLaunchAbandoned) {
		t.Fatalf("err = %v, want errLaunchAbandoned", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, spec.Name)); !os.IsNotExist(statErr) {
		t.Errorf("secret dir survived a failed start: %v", statErr)
	}
	if len(f.removes) != 1 || len(f.names()) != 0 {
		t.Errorf("the created container was not removed: removes=%v left=%v", f.removes, f.names())
	}
}

func TestInvalidBase64SecretCreatesNoContainer(t *testing.T) {
	for name, val := range map[string]string{"invalid": "!!not base64!!", "empty": "", "blank": " \n"} {
		t.Run(name, func(t *testing.T) {
			f := &fakeDockerAPI{}
			root := useDocker(t, f)
			spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": val})
			err := (dockerBackend{}).Launch(spec)
			if err == nil || errors.Is(err, errLaunchAbandoned) {
				t.Fatalf("err = %v, want a hard error (a bad key never becomes a retry loop)", err)
			}
			if strings.Contains(err.Error(), val) && val != "" && val != " \n" {
				t.Errorf("the error carries the value: %v", err)
			}
			if f.createCount() != 0 {
				t.Error("a container was created for an undecodable secret")
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 {
				t.Errorf("secret dir left behind: %v", entries)
			}
		})
	}
}

func TestAdmitRefusesWhenDockerListFails(t *testing.T) {
	f := &fakeDockerAPI{listErr: errDaemonDown}
	useDocker(t, f)
	logs := captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	if (dockerBackend{}).Admit("akd-agent", dockerTiers(t)["akd-agent"], 0) {
		t.Error("not being able to count must not admit")
	}
	if !strings.Contains(logs.String(), "ERROR") {
		t.Errorf("no ERROR logged: %q", logs.String())
	}
}

func TestAdmitRefusesWhenNoClient(t *testing.T) {
	useDocker(t, nil)
	captureLog(t)
	if (dockerBackend{}).Admit("akd-agent", dockerTiers(t)["akd-agent"], 0) {
		t.Error("no docker client must refuse")
	}
}

func TestAdmitRefusesAtMaxRunnersOfTier(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	cfg := dockerTiers(t)["akd-agent"] // max_runners 1
	if !(dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Fatal("positive control: an empty tier admits")
	}
	if (dockerBackend{}).Admit("akd-agent", cfg, 1) {
		t.Error("an in-process reservation counts against the tier")
	}
	f.add("ci-akd-agent-1-aaaaaa", "akd-agent")
	if (dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("a running container counts against the tier")
	}
	f.add("ci-akd-2-bbbbbb", "akd")
	if (dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("still refused")
	}
}

func TestAdmitRefusesWhenBelowMemFloorPlusAdmitMem(t *testing.T) {
	useDocker(t, &fakeDockerAPI{})
	logs := captureLog(t)
	swap(t, &memFloorBytes, uint64(1<<30))
	cfg := dockerTiers(t)["akd-agent"] // admit_mem 2GiB
	swap(t, &availableBytes, func() (uint64, error) { return 3<<30 - 1, nil })
	if (dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("one byte under floor+admit_mem must refuse")
	}
	if !strings.Contains(logs.String(), "ADMISSION REFUSED") {
		t.Errorf("log = %q", logs.String())
	}
	swap(t, &availableBytes, func() (uint64, error) { return 3 << 30, nil })
	if !(dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("exactly floor+admit_mem admits")
	}
	swap(t, &availableBytes, func() (uint64, error) { return 0, errors.New("no meminfo") })
	if (dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("an unreadable MemAvailable must refuse")
	}
	swap(t, &memFloorBytes, ^uint64(0))
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	if (dockerBackend{}).Admit("akd-agent", cfg, 0) {
		t.Error("a huge floor must not wrap around and admit")
	}
}

// Four akd jobs on a 15 GiB box: mem is only the ceiling (6 GiB, no cgroup
// limit), the admission rule uses admit_mem, so the fourth still starts.
func TestAdmitStartsFourAkdOnFifteenGiB(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &memFloorBytes, uint64(1<<30))
	swap(t, &availableBytes, func() (uint64, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return uint64(15<<30) - uint64(len(f.containers))*(2<<30), nil // each running job eats 2 GiB
	})
	akd := dockerTiers(t)["akd"]
	if akd.MemLimit || akd.MemBytes != 6<<30 || akd.AdmitMem != 1<<30 {
		t.Fatalf("akd = %+v", akd)
	}
	for i := 1; i <= 4; i++ {
		if !(dockerBackend{}).Admit("akd", akd, 0) {
			t.Fatalf("akd job %d was refused", i)
		}
		f.add(fmt.Sprintf("ci-akd-%d-aaaaa%d", i, i), "akd")
	}
	if (dockerBackend{}).Admit("akd", akd, 0) {
		t.Error("the fifth must wait: max_runners is 4")
	}
}

func TestLaunchDaemonDownIsAbandonedNotSuccess(t *testing.T) {
	f := &fakeDockerAPI{createErr: errDaemonDown}
	root := useDocker(t, f)
	logs := captureLog(t)
	spec := dockerSpec(dockerTiers(t), "akd-reaktor", 9, map[string]string{"REAKTOR_APP_KEY_B64": base64.StdEncoding.EncodeToString([]byte("k"))})
	if err := (dockerBackend{}).Launch(spec); !errors.Is(err, errLaunchAbandoned) {
		t.Errorf("err = %v, want errLaunchAbandoned", err)
	}
	if !strings.Contains(logs.String(), "ERROR") || strings.Contains(logs.String(), "JITVALUE") {
		t.Errorf("log = %q", logs.String())
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("a secret reached the disk although no container exists: %v", entries)
	}
}

func TestLaunchWithoutClientIsAnErrorNotSilent(t *testing.T) {
	useDocker(t, nil)
	if err := (dockerBackend{}).Launch(dockerSpec(dockerTiers(t), "akd", 1, nil)); err == nil || errors.Is(err, errLaunchAbandoned) {
		t.Errorf("err = %v, want a configuration error", err)
	}
}

func TestLaunchCreatesThenStartsAndNothingElse(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	spec := dockerSpec(dockerTiers(t), "akd-agent", 5, nil)
	if err := (dockerBackend{}).Launch(spec); err != nil {
		t.Fatal(err)
	}
	if f.createCount() != 1 || len(f.starts) != 1 || len(f.removes) != 0 {
		t.Errorf("creates=%d starts=%d removes=%d", f.createCount(), len(f.starts), len(f.removes))
	}
}

func TestDeleteOnlyRemovesExactName(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	f.add("ci-akd-1-aaaaaa", "akd")
	f.add("ci-akd-1-aaaaab", "akd")
	foreign := f.containers[0]
	foreign.Name, foreign.ID = "ci-akd-2-cccccc", "foreign"
	foreign.Labels = map[string]string{"bcx-managed": "ci", "bcx-tenant": "someone-else", "bcx-tier": "akd"}
	f.containers = append(f.containers, foreign)
	if err := os.MkdirAll(filepath.Join(root, "ci-akd-1-aaaaaa"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "ci-akd-1-aaaaab"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := (dockerBackend{}).Delete("ci-akd-1-aaaaaa"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.removes, []string{"seed-ci-akd-1-aaaaaa"}) {
		t.Errorf("removes = %v, want exactly the named container", f.removes)
	}
	if _, err := os.Stat(filepath.Join(root, "ci-akd-1-aaaaaa")); !os.IsNotExist(err) {
		t.Error("its secret dir must go with it")
	}
	if _, err := os.Stat(filepath.Join(root, "ci-akd-1-aaaaab")); err != nil {
		t.Error("the sibling's secret dir was touched")
	}
	if err := (dockerBackend{}).Delete("ci-akd-9-ffffff"); err != nil || len(f.removes) != 1 {
		t.Errorf("unknown name must be a no-op, got %v removes=%v", err, f.removes)
	}
	if err := (dockerBackend{}).Delete("ci-akd-2-cccccc"); err != nil || len(f.removes) != 1 {
		t.Errorf("another tenant's container must not be found: %v removes=%v", err, f.removes)
	}
	for _, bad := range []string{"", "../etc", "ci-../../x-1-aaaaaa", "not-a-runner"} {
		if err := (dockerBackend{}).Delete(bad); err == nil {
			t.Errorf("Delete(%q) accepted a name that is not a runner name", bad)
		}
	}
}

func TestRunningListErrorIsAnErrorNeverEmpty(t *testing.T) {
	f := &fakeDockerAPI{listErr: errDaemonDown}
	useDocker(t, f)
	if names, err := (dockerBackend{}).Running(""); err == nil || names != nil {
		t.Errorf("got (%v, %v): not being able to ask is not 'none running'", names, err)
	}
	f.listErr = nil
	f.add("ci-akd-1-aaaaaa", "akd")
	f.add("ci-akd-agent-2-bbbbbb", "akd-agent")
	if names, err := (dockerBackend{}).Running("akd"); err != nil || !slices.Equal(names, []string{"ci-akd-1-aaaaaa"}) {
		t.Errorf("Running(akd) = (%v, %v)", names, err)
	}
	if names, _ := (dockerBackend{}).Running(""); len(names) != 2 {
		t.Errorf("Running(\"\") = %v", names)
	}
}

func TestBackendOfDockerIsWired(t *testing.T) {
	if _, ok := backendOf(backendDocker).(dockerBackend); !ok {
		t.Errorf("backendOf(docker) = %T", backendOf(backendDocker))
	}
}

func TestStartProvesTheDaemonWhenADockerTierIsUsable(t *testing.T) {
	f := &fakeDockerAPI{}
	swap(t, &newDockerClient, func(socket string) dockerOps {
		if socket != "/var/run/docker.sock" {
			t.Errorf("socket = %q", socket)
		}
		return f
	})
	cfg, err := loadConfig(lookupOf(orgEnv()))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Target = "ekd-akd"
	c, err := loadDockerClient(cfg, dockerTiers(t))
	if err != nil || c == nil || f.pings != 1 {
		t.Errorf("got (%v, %v) pings=%d", c, err, f.pings)
	}
	f.pingErr = errDaemonDown
	if _, err := loadDockerClient(cfg, dockerTiers(t)); err == nil || !strings.Contains(err.Error(), "/var/run/docker.sock") {
		t.Errorf("an unreachable daemon must stop the start, got %v", err)
	}
}

func TestNoDockerClientWithoutAUsableDockerTier(t *testing.T) {
	swap(t, &newDockerClient, func(string) dockerOps { t.Error("the daemon must not be touched"); return nil })
	cfg, _ := loadConfig(lookupOf(orgEnv())) // tenant alpha-org: ekd-akd/reaktor tiers are not its own
	other, err := loadTierYAML(t, dockerTierYAML("akd-agent", nil))
	if err != nil {
		t.Fatal(err)
	}
	if c, err := loadDockerClient(cfg, other); c != nil || err != nil {
		t.Errorf("got (%v, %v)", c, err)
	}
	if c, err := loadDockerClient(cfg, map[string]tier{"build": tiersFixture["build"]}); c != nil || err != nil {
		t.Errorf("got (%v, %v)", c, err)
	}
}

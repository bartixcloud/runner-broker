package main

import (
	"strings"
	"testing"
)

func dockerSpawnGH(t *testing.T) *[]ghCall {
	t.Helper()
	return ghStub(t, func(c ghCall) ([]byte, error) {
		switch {
		case c.method == "GET" && strings.Contains(c.path, "/actions/runs/"):
			return gateRunJSON("workflow_dispatch", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil
		case c.method == "GET" && c.path == "/repos/ekd-akd/reaktor":
			return []byte(`{"default_branch":"main"}`), nil
		}
		if strings.HasSuffix(c.path, "/runner-groups") {
			return groupsReply(t, "Default", 1), nil
		}
		return []byte(`{"runner":{"id":321},"encoded_jit_config":"JIT"}`), nil
	})
}

func TestSpawnDockerLaunchesThroughTheSeam(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := dockerSpawnGH(t)
	name, err := spawn("tok", 7, "akd", dockerTiers(t), map[string]string{}, "ekd-akd/infra")
	if err != nil || !strings.HasPrefix(name, "ci-akd-7-") {
		t.Fatalf("got (%q, %v)", name, err)
	}
	if f.createCount() != 1 || f.creates[0].Name != name {
		t.Errorf("creates = %+v", f.creates)
	}
	for _, p := range ghPaths(*calls) {
		if strings.HasPrefix(p, "DELETE ") {
			t.Errorf("a successful launch must keep its registration: %v", ghPaths(*calls))
		}
	}
}

func TestSpawnDockerWithdrawsTheJitRegistrationWhenTheLaunchIsAbandoned(t *testing.T) {
	f := &fakeDockerAPI{createErr: errDaemonDown}
	useDocker(t, f)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := dockerSpawnGH(t)
	name, err := spawn("tok", 7, "akd", dockerTiers(t), map[string]string{}, "ekd-akd/infra")
	if err != nil || name != "" {
		t.Fatalf("got (%q, %v), want an abandoned launch (the reconciler retries)", name, err)
	}
	paths := ghPaths(*calls)
	if paths[len(paths)-1] != "DELETE /orgs/ekd-akd/actions/runners/321" {
		t.Errorf("registration not withdrawn: %v", paths)
	}
}

func TestSpawnDockerWithdrawsTheJitRegistrationOnAHardError(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	tiers, err := loadTierYAML(t, dockerTierYAML("akd-x", map[string]string{
		"register_at": "repo", "runner_group": "-", "run_gate": "default-branch-manual", "allowlist": `["ekd-akd/infra"]`, "secrets": "[SOME_SECRET]",
		"secret_files": `[{secret: SOME_SECRET, path: /run/secrets/x.pem, decode: base64}]`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	calls := dockerSpawnGH(t)
	if _, err := spawn("tok", 7, "akd-x", tiers, map[string]string{"SOME_SECRET": "!!bad!!"}, "ekd-akd/infra"); err == nil {
		t.Fatal("want the decode error")
	}
	paths := ghPaths(*calls)
	if len(paths) == 0 || paths[len(paths)-1] != "DELETE /repos/ekd-akd/infra/actions/runners/321" {
		t.Errorf("gh calls = %v", paths)
	}
	if f.createCount() != 0 {
		t.Error("no container for a bad secret")
	}
}

// Review focus 4: a job of a foreign repo, or of another repo of the owner, that
// asks for a gated profile never gets a container.
func TestSpawnForeignRepoWithAgentLabelCreatesNoContainer(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	tiers := dockerTiers(t)
	cases := []struct {
		repo       string
		wantBody   string
		wantCancel bool
	}{
		{"evil-org/reaktor", `{"status":"denied (wrong owner)"}`, false},
		{"ekd-akd/other", `{"status":"denied (not entitled)"}`, true},
	}
	for _, c := range cases {
		for _, label := range []string{"akd-agent", "akd-reaktor"} {
			calls := ghStub(t, func(ghCall) ([]byte, error) { return []byte(`{}`), nil })
			srv := &server{tokens: fakeTokens{token: "tok"}, tiers: tiers, secrets: map[string]string{}}
			code, body := postJob(t, srv, jobEvent("queued", 5, 6, c.repo, "self-hosted", "ekd-akd", label))
			srv.wg.Wait()
			if code != 202 || body != c.wantBody {
				t.Errorf("%s/%s: got (%d, %s)", c.repo, label, code, body)
			}
			cancelled := false
			for _, p := range ghPaths(*calls) {
				cancelled = cancelled || strings.HasPrefix(p, "POST /repos/"+c.repo+"/actions/runs/6/cancel")
			}
			if cancelled != c.wantCancel {
				t.Errorf("%s/%s: cancelled=%v want %v (%v)", c.repo, label, cancelled, c.wantCancel, ghPaths(*calls))
			}
		}
	}
	if f.createCount() != 0 {
		t.Errorf("a container was created for a denied job: %+v", f.creates)
	}
}

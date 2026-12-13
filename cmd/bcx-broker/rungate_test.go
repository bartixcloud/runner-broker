package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// gateReply is what GitHub returns for GET /repos/R/actions/runs/N.
func gateRunJSON(event, branch, headRepo, repo string) []byte {
	return []byte(`{"event":"` + event + `","head_branch":"` + branch + `","head_repository":{"full_name":"` + headRepo +
		`"},"repository":{"full_name":"` + repo + `"}}`)
}

// gateStub answers the gate's two reads, the mint, the group lookup and cancel.
func gateStub(t *testing.T, run []byte, runErr error) *[]ghCall {
	t.Helper()
	return ghStub(t, func(c ghCall) ([]byte, error) {
		switch {
		case c.method == "GET" && strings.Contains(c.path, "/actions/runs/"):
			return run, runErr
		case c.method == "GET" && c.path == "/repos/ekd-akd/reaktor":
			return []byte(`{"default_branch":"main"}`), nil
		case strings.HasSuffix(c.path, "/runner-groups"):
			return groupsReply(t, "Default", 1), nil
		case c.method == "POST" && strings.HasSuffix(c.path, "/cancel"):
			return []byte(`{}`), nil
		}
		return []byte(`{"runner":{"id":321},"encoded_jit_config":"JIT"}`), nil
	})
}

func reaktorTier(t *testing.T) tier {
	t.Helper()
	swap(t, &tenantOwner, "ekd-akd")
	return dockerTiers(t)["akd-reaktor"]
}

func TestRunGateAdmitsDispatchOnDefaultBranch(t *testing.T) {
	gateStub(t, gateRunJSON("workflow_dispatch", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
	if v, why := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateAdmit {
		t.Errorf("got (%v, %q)", v, why)
	}
}

func TestRunGateAdmitsSchedule(t *testing.T) {
	gateStub(t, gateRunJSON("schedule", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
	if v, why := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateAdmit {
		t.Errorf("got (%v, %q)", v, why)
	}
}

func TestRunGateRejectsOtherEvents(t *testing.T) {
	tr := reaktorTier(t)
	for _, ev := range []string{"pull_request", "pull_request_target", "push", "workflow_run", "issue_comment", "repository_dispatch", "", "WORKFLOW_DISPATCH"} {
		gateStub(t, gateRunJSON(ev, "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
		v, why := runGate("tok", tr, "ekd-akd/reaktor", 6)
		want := gateReject
		if ev == "" {
			want = gateUnknown // a reply without an event is incomplete, not hostile
		}
		if v != want {
			t.Errorf("event %q: got (%v, %q), want %v", ev, v, why, want)
		}
	}
}

func TestRunGateRejectsDispatchOnOtherBranch(t *testing.T) {
	gateStub(t, gateRunJSON("workflow_dispatch", "feature/x", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
	if v, _ := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateReject {
		t.Errorf("verdict = %v", v)
	}
}

func TestRunGateRejectsForkHead(t *testing.T) {
	gateStub(t, gateRunJSON("workflow_dispatch", "main", "evil/reaktor", "ekd-akd/reaktor"), nil)
	if v, _ := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateReject {
		t.Errorf("verdict = %v", v)
	}
}

func TestRunGateRejectsRunOfAnotherRepo(t *testing.T) {
	gateStub(t, gateRunJSON("workflow_dispatch", "main", "ekd-akd/other", "ekd-akd/other"), nil)
	if v, _ := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateReject {
		t.Errorf("verdict = %v", v)
	}
}

func TestRunGateAPIErrorIsUnknownNotRejectAndNotCancel(t *testing.T) {
	gateStub(t, nil, errors.New("HTTP 502"))
	if v, _ := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 6); v != gateUnknown {
		t.Errorf("verdict = %v, want unknown", v)
	}
	// The same through the spawn path: nothing started, nothing cancelled.
	f := &fakeDockerAPI{}
	useDocker(t, f)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := gateStub(t, nil, errors.New("HTTP 502"))
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: dockerTiers(t), secrets: map[string]string{}}
	srv.safeSpawnRun(7, 6, "akd-reaktor", "ekd-akd/reaktor")
	for _, c := range *calls {
		if strings.HasSuffix(c.path, "/cancel") || c.method == "POST" {
			t.Errorf("an API error must neither cancel nor mint: %v", ghPaths(*calls))
		}
	}
	if f.createCount() != 0 {
		t.Error("a container started without a verdict")
	}
}

func TestRunGateMissingFieldsIsUnknown(t *testing.T) {
	tr := reaktorTier(t)
	for _, body := range []string{`{}`, `{"event":"workflow_dispatch"}`, `{"event":"workflow_dispatch","head_branch":"main"}`,
		`{"event":"workflow_dispatch","head_branch":"main","head_repository":{"full_name":"ekd-akd/reaktor"}}`, `not json`} {
		gateStub(t, []byte(body), nil)
		if v, why := runGate("tok", tr, "ekd-akd/reaktor", 6); v != gateUnknown {
			t.Errorf("%s: got (%v, %q)", body, v, why)
		}
	}
	// A repo reply without default_branch is just as incomplete.
	ghStub(t, func(c ghCall) ([]byte, error) {
		if strings.Contains(c.path, "/actions/runs/") {
			return gateRunJSON("workflow_dispatch", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil
		}
		return []byte(`{}`), nil
	})
	if v, _ := runGate("tok", tr, "ekd-akd/reaktor", 6); v != gateUnknown {
		t.Errorf("no default_branch: verdict = %v", v)
	}
}

func TestRunGateNeedsARunID(t *testing.T) {
	calls := gateStub(t, gateRunJSON("workflow_dispatch", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
	if v, _ := runGate("tok", reaktorTier(t), "ekd-akd/reaktor", 0); v != gateUnknown || len(*calls) != 0 {
		t.Errorf("verdict=%v calls=%v", v, ghPaths(*calls))
	}
}

func TestRejectedRunIsCancelledAndNoSecretFileWritten(t *testing.T) {
	f := &fakeDockerAPI{}
	root := useDocker(t, f)
	logs := captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := gateStub(t, gateRunJSON("pull_request", "refs/pull/1/merge", "evil/reaktor", "ekd-akd/reaktor"), nil)
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: dockerTiers(t),
		secrets: map[string]string{"REAKTOR_APP_KEY_B64": "a2V5"}}
	srv.safeSpawnRun(7, 6, "akd-reaktor", "ekd-akd/reaktor")

	if f.createCount() != 0 {
		t.Error("a container was created for a rejected run")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("a secret file was written for a rejected run: %v", entries)
	}
	cancelled := false
	for _, c := range *calls {
		cancelled = cancelled || (c.method == "POST" && c.path == "/repos/ekd-akd/reaktor/actions/runs/6/cancel" && c.token == "org")
		if c.method == "POST" && strings.HasSuffix(c.path, "/generate-jitconfig") {
			t.Error("a registration was minted for a rejected run")
		}
	}
	if !cancelled {
		t.Errorf("run not cancelled with the broker token: %v", ghPaths(*calls))
	}
	if !strings.Contains(logs.String(), "WARNING DENY job 7") || !strings.Contains(logs.String(), "run gate") {
		t.Errorf("log = %q", logs.String())
	}
}

func TestAdmittedRunStartsOneContainerAndMintsWithTheRepoToken(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &runnerGroupDefault, 1)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := gateStub(t, gateRunJSON("workflow_dispatch", "main", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil)
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: dockerTiers(t),
		secrets: map[string]string{"REAKTOR_APP_KEY_B64": "a2V5"}}
	srv.safeSpawnRun(7, 6, "akd-reaktor", "ekd-akd/reaktor")
	if f.createCount() != 1 {
		t.Fatalf("creates = %d, calls = %v", f.createCount(), ghPaths(*calls))
	}
	for _, c := range *calls {
		isMint := c.method == "POST" && strings.HasSuffix(c.path, "/generate-jitconfig")
		if isMint && c.token != "repo" {
			t.Errorf("mint used %q", c.token)
		}
		if !isMint && c.token != "org" {
			t.Errorf("%s %s used %q, want the org token", c.method, c.path, c.token)
		}
	}
}

func TestGateAppliesToReconcilerPath(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	swap(t, &runnerGroupDefault, 1)
	calls := ghStub(t, func(c ghCall) ([]byte, error) {
		switch {
		case strings.HasPrefix(c.path, "/orgs/ekd-akd/repos"):
			return []byte(`[{"full_name":"ekd-akd/reaktor"}]`), nil
		case strings.HasPrefix(c.path, "/repos/ekd-akd/reaktor/actions/runs?status=queued"):
			return []byte(`{"workflow_runs":[{"id":6}]}`), nil
		case c.path == "/repos/ekd-akd/reaktor/actions/runs/6/jobs?per_page=100":
			return []byte(`{"jobs":[{"id":7,"status":"queued","labels":["self-hosted","ekd-akd","akd-reaktor"]}]}`), nil
		case strings.Contains(c.path, "/actions/runs/6") && c.method == "GET":
			return gateRunJSON("pull_request", "x", "ekd-akd/reaktor", "ekd-akd/reaktor"), nil
		case strings.Contains(c.path, "/actions/runners"):
			return []byte(`{"runners":[]}`), nil
		}
		return []byte(`{}`), nil
	})
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: dockerTiers(t), secrets: map[string]string{}}
	srv.reconcileOnce(t.Context(), "org")
	srv.wg.Wait()
	cancelled := false
	for _, c := range *calls {
		cancelled = cancelled || (c.method == "POST" && strings.HasSuffix(c.path, "/runs/6/cancel"))
	}
	if !cancelled || f.createCount() != 0 {
		t.Errorf("cancelled=%v creates=%d calls=%v", cancelled, f.createCount(), ghPaths(*calls))
	}
}

func TestNoGateTierSkipsApiCalls(t *testing.T) {
	f := &fakeDockerAPI{}
	useDocker(t, f)
	captureLog(t)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	calls := gateStub(t, nil, errors.New("must not be asked"))
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: dockerTiers(t), secrets: map[string]string{}}
	srv.safeSpawnRun(8, 6, "akd", "ekd-akd/infra")
	for _, p := range ghPaths(*calls) {
		if strings.Contains(p, "/actions/runs/") || p == "GET /repos/ekd-akd/infra" {
			t.Errorf("an ungated tier read the run: %v", ghPaths(*calls))
		}
	}
	if f.createCount() != 1 {
		t.Errorf("creates = %d", f.createCount())
	}
}

func TestCancelForbiddenLogsMissingPermissionHint(t *testing.T) {
	logs := captureLog(t)
	ghStub(t, func(ghCall) ([]byte, error) {
		return nil, &httpError{code: 403, body: "Resource not accessible by integration"}
	})
	cancelJob("tok", "ekd-akd/reaktor", 6)
	if !strings.Contains(logs.String(), "Actions: write") || !strings.Contains(logs.String(), "ERROR") {
		t.Errorf("log = %q", logs.String())
	}
	logs.Reset()
	ghStub(t, func(ghCall) ([]byte, error) { return nil, &httpError{code: 500, body: "boom"} })
	cancelJob("tok", "ekd-akd/reaktor", 6)
	if strings.Contains(logs.String(), "Actions: write") {
		t.Errorf("a 500 must not claim a permission problem: %q", logs.String())
	}
}

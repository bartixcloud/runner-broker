package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// repoEnv prepares a tenant ekd-akd with a fake daemon and an admitting host.
func repoEnv(t *testing.T) (*fakeDockerAPI, map[string]tier) {
	t.Helper()
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &runnerGroupDefault, 1)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	captureLog(t)
	return f, dockerTiers(t)
}

func mintCalls(calls []ghCall) []ghCall {
	var out []ghCall
	for _, c := range calls {
		if c.method == "POST" && strings.HasSuffix(c.path, "/generate-jitconfig") {
			out = append(out, c)
		}
	}
	return out
}

func TestRepoRegisteredTierPostsToRepoPathWithRepoToken(t *testing.T) {
	f, tiers := repoEnv(t)
	calls := dockerSpawnGH(t)
	srv := &server{tokens: fakeTokens{token: "org-tok"}, repoTokens: fakeTokens{token: "repo-tok"}, tiers: tiers, secrets: map[string]string{}}
	srv.safeSpawnRun(7, 6, "akd-agent", "ekd-akd/reaktor")

	posts := mintCalls(*calls)
	if len(posts) != 1 || posts[0].path != "/repos/ekd-akd/reaktor/actions/runners/generate-jitconfig" || posts[0].token != "repo-tok" {
		t.Fatalf("mint calls = %+v", posts)
	}
	var body jitBody
	if err := json.Unmarshal(posts[0].body, &body); err != nil {
		t.Fatal(err)
	}
	if body.RunnerGroupID != 1 || strings.Join(body.Labels, ",") != "self-hosted,ekd-akd,akd-agent" {
		t.Errorf("body = %+v", body)
	}
	for _, c := range *calls {
		if isGroupList(c.path) {
			t.Error("a repo tier must not look up a runner group")
		}
		// The org token may read the run for the gate; it must never register or delete.
		if c.token == "org-tok" && (c.method == "POST" || c.method == "DELETE") {
			t.Errorf("the org token touched a repo registration: %v", c)
		}
	}
	if f.createCount() != 1 {
		t.Errorf("creates = %d", f.createCount())
	}
}

func TestOrgTierStillUsesOrgTokenAndGroupLookup(t *testing.T) {
	f, tiers := repoEnv(t)
	calls := dockerSpawnGH(t)
	srv := &server{tokens: fakeTokens{token: "org-tok"}, repoTokens: fakeTokens{token: "repo-tok"}, tiers: tiers, secrets: map[string]string{}}
	srv.safeSpawn(8, "akd", "ekd-akd/infra")
	paths := ghPaths(*calls)
	// The first list is the group's workflow restriction (preflight), the second
	// the group id for the mint.
	if len(paths) != 3 || paths[0] != "GET /orgs/ekd-akd/actions/runner-groups?per_page=100&page=1" || paths[1] != "GET /orgs/ekd-akd/actions/runner-groups?per_page=100&page=1" || paths[2] != "POST /orgs/ekd-akd/actions/runners/generate-jitconfig" {
		t.Errorf("gh calls = %v", paths)
	}
	for _, c := range *calls {
		if c.token != "org-tok" {
			t.Errorf("org tier used %q", c.token)
		}
	}
	if f.createCount() != 1 {
		t.Errorf("creates = %d", f.createCount())
	}
}

func TestRepoTierWithoutRepoTokenFailsClosed(t *testing.T) {
	f, tiers := repoEnv(t)
	calls := dockerSpawnGH(t)
	srv := &server{tokens: fakeTokens{token: "org-tok"}, tiers: tiers, secrets: map[string]string{}}
	srv.safeSpawnRun(7, 6, "akd-agent", "ekd-akd/reaktor")
	if len(*calls) != 0 || f.createCount() != 0 {
		t.Errorf("a repo tier started without its token: gh=%v creates=%d", ghPaths(*calls), f.createCount())
	}
	if _, err := srv.tokenFor(tiers["akd-agent"]); err == nil {
		t.Error("tokenFor must fail, not fall back to the org token")
	}
}

func TestTargetPathForRejectsRepoOutsideAllowlist(t *testing.T) {
	_, tiers := repoEnv(t)
	agent := tiers["akd-agent"]
	if p, err := targetPathFor(agent, "ekd-akd/reaktor"); err != nil || p != "/repos/ekd-akd/reaktor" {
		t.Errorf("got (%q, %v)", p, err)
	}
	for _, repo := range []string{"ekd-akd/other", "evil/reaktor", "ekd-akd/reaktor/x", "", "ekd-akd/Reaktor"} {
		if p, err := targetPathFor(agent, repo); err == nil {
			t.Errorf("targetPathFor(%q) = %q, want an error", repo, p)
		}
	}
	if p, err := targetPathFor(tiers["akd"], "ekd-akd/infra"); err != nil || p != "/orgs/ekd-akd" {
		t.Errorf("org tier: got (%q, %v)", p, err)
	}
}

func TestRepoRegisteredTierNeedsSingleRepoAllowlistInTargetOwner(t *testing.T) {
	_, tiers := repoEnv(t)
	cfg := Config{Target: "ekd-akd", RepoInstallationID: 5}
	if err := checkRepoTiers(cfg, tiers); err != nil {
		t.Fatalf("positive control: %v", err)
	}
	foreign := tiers["akd-agent"]
	foreign.Allowlist = []string{"someone-else/reaktor"}
	tiers["akd-agent"] = foreign
	if err := checkRepoTiers(cfg, tiers); err == nil || !strings.Contains(err.Error(), "someone-else/reaktor") {
		t.Errorf("err = %v", err)
	}
}

func TestRepoEnvRequiredExactlyWhenARepoTierExists(t *testing.T) {
	_, tiers := repoEnv(t)
	if err := checkRepoTiers(Config{Target: "ekd-akd"}, tiers); err == nil || !strings.Contains(err.Error(), "BROKER_REPO_INSTALLATION_ID") {
		t.Errorf("repo tier without the second App: err = %v", err)
	}
	onlyOrg := map[string]tier{"akd": tiers["akd"]}
	if err := checkRepoTiers(Config{Target: "ekd-akd", RepoInstallationID: 5}, onlyOrg); err == nil || !strings.Contains(err.Error(), "must not be set") {
		t.Errorf("second App without a repo tier: err = %v", err)
	}
	if err := checkRepoTiers(Config{Target: "ekd-akd"}, onlyOrg); err != nil {
		t.Errorf("neither: %v", err)
	}
}

func TestRepoEnvIsAllOrNothingInLoadConfig(t *testing.T) {
	full := with(orgEnv(), "BROKER_REPO_INSTALLATION_ID", "9", "BROKER_REPO_APP_ENV", "/etc/x/app-repo.env", "BROKER_REPO_APP_KEY", "/etc/x/app-repo.pem")
	cfg, err := loadConfig(lookupOf(full))
	if err != nil || cfg.RepoInstallationID != 9 || cfg.RepoAppEnv != "/etc/x/app-repo.env" || cfg.RepoAppKey != "/etc/x/app-repo.pem" {
		t.Fatalf("got (%+v, %v)", cfg, err)
	}
	for _, drop := range []string{"BROKER_REPO_INSTALLATION_ID", "BROKER_REPO_APP_ENV", "BROKER_REPO_APP_KEY"} {
		if _, err := loadConfig(lookupOf(without(full, drop))); err == nil || !strings.Contains(err.Error(), drop) {
			t.Errorf("without %s: err = %v", drop, err)
		}
	}
	if _, err := loadConfig(lookupOf(with(full, "BROKER_REPO_APP_KEY", "relative.pem"))); err == nil {
		t.Error("a relative key path must fail")
	}
	if _, err := loadConfig(lookupOf(with(full, "BROKER_REPO_INSTALLATION_ID", "0"))); err == nil {
		t.Error("installation id 0 must fail")
	}
}

func TestStartFailsWhenRepoAppCannotMintToken(t *testing.T) {
	_, tiers := repoEnv(t)
	cfg := Config{Target: "ekd-akd", RepoInstallationID: 5, RepoAppEnv: "/e", RepoAppKey: "/k"}
	swap(t, &repoAppIDFunc, func(string) (string, error) { return "", errors.New("no app id in file") })
	if _, err := makeRepoTokens(cfg, tiers); err == nil || !strings.Contains(err.Error(), "installation 5") {
		t.Errorf("bad app id: err = %v", err)
	}
	swap(t, &repoAppIDFunc, func(string) (string, error) { return "77", nil })
	swap(t, &newRepoTokens, func(string, int, string) tokenSource { return fakeTokens{err: errors.New("401")} })
	if _, err := makeRepoTokens(cfg, tiers); err == nil {
		t.Error("a token that cannot be minted must stop the start")
	}
}

func TestStartFailsWhenRepoAppLacksRightsOnTheRepo(t *testing.T) {
	_, tiers := repoEnv(t)
	cfg := Config{Target: "ekd-akd", RepoInstallationID: 5, RepoAppEnv: "/e", RepoAppKey: "/k"}
	swap(t, &repoAppIDFunc, func(string) (string, error) { return "77", nil })
	swap(t, &newRepoTokens, func(string, int, string) tokenSource { return fakeTokens{token: "repo-tok"} })
	calls := ghStub(t, func(ghCall) ([]byte, error) { return nil, &httpError{code: 403, body: "no"} })
	if _, err := makeRepoTokens(cfg, tiers); err == nil || !strings.Contains(err.Error(), "ekd-akd/reaktor") {
		t.Errorf("err = %v", err)
	}
	if got := ghPaths(*calls); len(got) != 1 || got[0] != "GET /repos/ekd-akd/reaktor/actions/runners?per_page=1" || (*calls)[0].token != "repo-tok" {
		t.Errorf("proof calls = %v", got)
	}
	ghStub(t, func(ghCall) ([]byte, error) { return []byte(`{"runners":[]}`), nil })
	if _, err := makeRepoTokens(cfg, tiers); err != nil {
		t.Errorf("positive control: %v", err)
	}
}

func TestDeleteRunnerAfterFailedLaunchUsesRepoPathAndToken(t *testing.T) {
	f, tiers := repoEnv(t)
	f.createErr = errDaemonDown
	calls := dockerSpawnGH(t)
	srv := &server{tokens: fakeTokens{token: "org-tok"}, repoTokens: fakeTokens{token: "repo-tok"}, tiers: tiers, secrets: map[string]string{}}
	srv.safeSpawnRun(7, 6, "akd-agent", "ekd-akd/reaktor")
	last := (*calls)[len(*calls)-1]
	if last.method != "DELETE" || last.path != "/repos/ekd-akd/reaktor/actions/runners/321" || last.token != "repo-tok" {
		t.Errorf("last call = %+v", last)
	}
}

// The reconciler counts idle runners per tier; repo runners are invisible in the
// org listing, so their busy state must come from the repo listing and token.
func TestBusyAllReadsRepoRunnersWithTheRepoToken(t *testing.T) {
	_, tiers := repoEnv(t)
	calls := ghStub(t, func(c ghCall) ([]byte, error) {
		if strings.HasPrefix(c.path, "/repos/ekd-akd/reaktor/") {
			return []byte(`{"runners":[{"name":"ci-akd-agent-7-aaaaaa","busy":true}]}`), nil
		}
		return []byte(`{"runners":[{"name":"ci-akd-1-bbbbbb","busy":true}]}`), nil
	})
	srv := &server{tokens: fakeTokens{token: "org-tok"}, repoTokens: fakeTokens{token: "repo-tok"}, tiers: tiers}
	busy, err := srv.busyAll("org-tok")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := busy["ci-akd-agent-7-aaaaaa"]; !ok || len(busy) != 2 {
		t.Errorf("busy = %v", busy)
	}
	for _, c := range *calls {
		wantTok := "org-tok"
		if strings.HasPrefix(c.path, "/repos/") {
			wantTok = "repo-tok"
		}
		if c.token != wantTok {
			t.Errorf("%s used %q", c.path, c.token)
		}
	}
}

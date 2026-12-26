package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The 2026-12-25/26 incident, replayed: a queued job that GitHub never hands to
// the runners the broker mints. Each runner idles until the reaper deletes it
// (vms becomes empty again), and the count-based reconciler then sees a queued
// job with no runner and spawns the next one.

// wrapGH layers extra answers over the gh stub already installed: extra returns
// (body, true) for the calls it knows, everything else goes to the old stub.
func wrapGH(t *testing.T, extra func(c ghCall) ([]byte, bool)) *[]ghCall {
	t.Helper()
	base := gh
	return ghStub(t, func(c ghCall) ([]byte, error) {
		if b, ok := extra(c); ok {
			return b, nil
		}
		return base(c.method, c.path, c.token, c.body)
	})
}

func countMints(calls []ghCall) int {
	n := 0
	for _, c := range calls {
		if c.method == "POST" && strings.HasSuffix(c.path, "/generate-jitconfig") {
			n++
		}
	}
	return n
}

// fakeClock is the ledger's time seam.
type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 25, 20, 35, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// unused is a record of n runners launched for job and never seen working.
func unused(job, n int, last time.Time) spawnRecord {
	r := spawnRecord{Last: last, Tier: "build"}
	for i := 0; i < n; i++ {
		r.Runners = append(r.Runners, fmt.Sprintf("ci-build-%d-aaaaa%d", job, i))
	}
	return r
}

func warnings(logs string, substr string) int {
	n := 0
	for _, l := range lines(logs) {
		if strings.HasPrefix(l, "WARNING") && strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// the generic bound: the spawn ledger
// ---------------------------------------------------------------------------

func TestReconcileDoesNotRespawnForeverForAJobNoRunnerTakes(t *testing.T) {
	logs := captureLog(t)
	var vms []string
	rec := countEnv(t, fixed(7), func() []string { return vms }, func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now

	for pass := 1; pass <= 12; pass++ {
		reconcilePass(t, srv)
		vms = nil                       // the reaper deleted the idle runner...
		clock.Advance(11 * time.Minute) // ...after hcloud's 10 minute idle rule
	}
	if n := len(rec.withVerb("launch")); n != maxSpawnsPerJob {
		t.Fatalf("launches = %d after 12 passes for one never-assigned job, want exactly %d", n, maxSpawnsPerJob)
	}
	if n := warnings(logs.String(), "REFUSE job 7"); n < 1 {
		t.Errorf("no WARNING names the refused job: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "none was ever seen working (limit 3)") {
		t.Errorf("the refusal does not say why: %q", logs.String())
	}
}

func TestSpawnLedgerBacksOffBetweenLaunchesOfOneJob(t *testing.T) {
	var vms []string
	rec := countEnv(t, fixed(7), func() []string { return vms }, func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now
	launches := func() int { return len(rec.withVerb("launch")) }

	reconcilePass(t, srv)
	vms = nil
	reconcilePass(t, srv) // same instant: the first runner is not even a minute old
	if launches() != 1 {
		t.Fatalf("launches = %d right after the first, want 1", launches())
	}
	clock.Advance(spawnBackoffBase)
	reconcilePass(t, srv)
	if launches() != 2 {
		t.Fatalf("launches = %d after one backoff base, want 2", launches())
	}
	vms = nil
	clock.Advance(spawnBackoffBase) // the second wait is twice as long
	reconcilePass(t, srv)
	if launches() != 2 {
		t.Fatalf("launches = %d after only one base since the second, want still 2", launches())
	}
	clock.Advance(spawnBackoffBase)
	reconcilePass(t, srv)
	if launches() != 3 {
		t.Fatalf("launches = %d after the doubled wait, want 3", launches())
	}
}

// A refused reservation (tier at max_runners) creates no runner and must not use
// up one of the job's attempts: a job waiting for a free slot is not a loop.
func TestSpawnLedgerDoesNotCountARefusedReservation(t *testing.T) {
	rec := spawnEnv(t, nil)
	srv := &server{tokens: fakeTokens{token: "tok"}, tiers: singleSlotTiers(), secrets: map[string]string{}}
	launchLock.Lock()
	reserved["build"] = 1 // the only slot is taken
	launchLock.Unlock()

	for i := 0; i < 5; i++ {
		srv.safeSpawnRun(7, 100, "build", "alpha-org/app")
	}
	if n := len(rec.withVerb("launch")); n != 0 {
		t.Fatalf("launches = %d with the tier full, want 0", n)
	}
	if st, spawns, _ := srv.spawns.check(7); st != spawnAllowed || spawns != 0 {
		t.Errorf("ledger after 5 refused reservations = (%s, %d), want (allowed, 0)", st, spawns)
	}
}

func TestSpawnLedgerDoesNotCountAFailedMint(t *testing.T) {
	spawnEnv(t, nil)
	ghStub(t, func(c ghCall) ([]byte, error) {
		if isGroupList(c.path) {
			return groupsReply(t, "build-ephemeral", 42), nil
		}
		return nil, errors.New("jitconfig failed")
	})
	srv := newServer(fakeTokens{token: "tok"})
	srv.safeSpawnRun(7, 100, "build", "alpha-org/app")
	if st, spawns, _ := srv.spawns.check(7); st != spawnAllowed || spawns != 0 {
		t.Errorf("ledger after a failed mint = (%s, %d), want (allowed, 0)", st, spawns)
	}
}

// A blocked job is not demand. Job 1 is covered by the one idle runner; job 2
// already used up its attempts. Counted as demand, job 2 would make the
// reconciler think one runner is missing and launch another.
func TestReconcileDoesNotCountAnExhaustedJobAsDemand(t *testing.T) {
	rec := countEnv(t, fixed(1, 2), fixed("ci-build-9-aaaaaa"), func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	srv.spawns.jobs = map[int]spawnRecord{2: unused(2, maxSpawnsPerJob, time.Now())}
	reconcilePass(t, srv)
	if n := len(rec.withVerb("launch")); n != 0 {
		t.Fatalf("launches = %d, want 0: the idle runner covers job 1 and job 2 is blocked", n)
	}
}

// The webhook path is bound too: a redelivered or late queued event for an
// exhausted job must not start a runner.
func TestSafeSpawnRunRefusesAnExhaustedJob(t *testing.T) {
	logs := captureLog(t)
	rec := spawnEnv(t, nil)
	srv := newServer(fakeTokens{token: "tok"})
	srv.spawns.jobs = map[int]spawnRecord{7: unused(7, maxSpawnsPerJob, time.Now().Add(-time.Hour))}
	srv.safeSpawnRun(7, 100, "build", "alpha-org/app")
	if n := len(rec.withVerb("launch")); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	if warnings(logs.String(), "REFUSE job 7") != 1 {
		t.Errorf("want one WARNING for job 7, got %q", logs.String())
	}
}

// One WARNING per job and reason, not one every 30 s for a day.
func TestRefusalsAreLoggedOncePerWindow(t *testing.T) {
	logs := captureLog(t)
	countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now
	srv.spawns.jobs = map[int]spawnRecord{7: unused(7, maxSpawnsPerJob, clock.Now())}
	for i := 0; i < 10; i++ {
		reconcilePass(t, srv)
		clock.Advance(30 * time.Second)
	}
	if n := warnings(logs.String(), "REFUSE job 7"); n != 1 {
		t.Fatalf("WARNING lines in 5 minutes = %d, want 1", n)
	}
	clock.Advance(warnEvery)
	reconcilePass(t, srv)
	if n := warnings(logs.String(), "REFUSE job 7"); n != 2 {
		t.Errorf("WARNING lines after the window = %d, want 2", n)
	}
}

// One failed listing must not forget what was spawned: pruning is by age only.
func TestAPartialListingDoesNotResetTheLedger(t *testing.T) {
	var vms []string
	rec := countEnv(t, fixed(7), func() []string { return vms }, func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now
	for i := 0; i < maxSpawnsPerJob; i++ {
		reconcilePass(t, srv)
		vms = nil
		clock.Advance(11 * time.Minute)
	}
	healthy := gh
	ghStub(t, func(c ghCall) ([]byte, error) { // GitHub fails to list the queued runs
		if queuedRunsRe.MatchString(c.path) {
			return nil, errors.New("502 bad gateway")
		}
		return healthy(c.method, c.path, c.token, c.body)
	})
	reconcilePass(t, srv)
	swap(t, &gh, healthy)
	clock.Advance(11 * time.Minute)
	reconcilePass(t, srv)
	if n := len(rec.withVerb("launch")); n != maxSpawnsPerJob {
		t.Fatalf("launches = %d, want %d: a listing that failed once must not reset the count", n, maxSpawnsPerJob)
	}
}

func TestSpawnLedgerSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "alpha-org.spawns.json")
	clock := newFakeClock()
	var first spawnLedger
	first.now = clock.Now
	if err := first.open(path); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxSpawnsPerJob; i++ {
		tk, err := first.begin(7, "e2e")
		if err != nil {
			t.Fatalf("launch %d: %v", i+1, err)
		}
		tk.Confirm(fmt.Sprintf("ci-e2e-7-aaaaa%d", i))
		clock.Advance(time.Hour)
	}
	if _, err := first.begin(7, "e2e"); !errors.Is(err, errSpawnRefused) {
		t.Fatalf("a fourth launch: err = %v, want errSpawnRefused", err)
	}

	var second spawnLedger // the restarted broker
	second.now = clock.Now
	if err := second.open(path); err != nil {
		t.Fatal(err)
	}
	if st, spawns, _ := second.check(7); st != spawnExhausted || spawns != maxSpawnsPerJob {
		t.Errorf("after restart = (%s, %d), want (exhausted, %d)", st, spawns, maxSpawnsPerJob)
	}
	second.credit("ci-e2e-7-aaaaa1") // a credit survives the restart too
	if st, spawns, _ := second.check(7); st != spawnAllowed || spawns != maxSpawnsPerJob-1 {
		t.Errorf("after crediting one runner = (%s, %d), want (allowed, %d)", st, spawns, maxSpawnsPerJob-1)
	}
	if st, _, _ := second.check(8); st != spawnAllowed {
		t.Errorf("an unrelated job after restart = %s, want allowed", st)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("ledger file: %v, %v; want mode 0600", fi, err)
	}
}

func TestSpawnLedgerPrunesOnlyByAge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.json")
	clock := newFakeClock()
	var l spawnLedger
	l.now = clock.Now
	if err := l.open(path); err != nil {
		t.Fatal(err)
	}
	if _, err := l.begin(7, "e2e"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(ledgerRetention - time.Hour)
	var young spawnLedger
	young.now = clock.Now
	if err := young.open(path); err != nil {
		t.Fatal(err)
	}
	if _, spawns, _ := young.check(7); spawns != 1 {
		t.Errorf("a record inside the retention = %d spawns, want 1", spawns)
	}
	clock.Advance(2 * time.Hour)
	var old spawnLedger
	old.now = clock.Now
	if err := old.open(path); err != nil {
		t.Fatal(err)
	}
	if st, spawns, _ := old.check(7); st != spawnAllowed || spawns != 0 {
		t.Errorf("a record older than the retention = (%s, %d), want it gone", st, spawns)
	}
}

func TestSpawnLedgerOpenFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	notDir := write("afile", "")
	for name, path := range map[string]string{
		"corrupt":                 write("corrupt.json", "{not json"),
		"foreign version":         write("foreign.json", `{"version":99,"jobs":{}}`),
		"record without a launch": write("zero.json", `{"version":1,"jobs":{"7":{"spawns":0,"last":"2026-12-25T20:00:00Z"}}}`),
		"directory is a file":     filepath.Join(notDir, "l.json"),
	} {
		var l spawnLedger
		if err := l.open(path); err == nil {
			t.Errorf("%s: open succeeded", name)
		}
	}
}

// A launch the ledger cannot record is refused: an unbounded spawn is worse than
// a late one.
func TestSpawnLedgerRefusesALaunchItCannotRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	var l spawnLedger
	if err := l.open(filepath.Join(dir, "l.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := l.begin(7, "e2e"); err == nil || errors.Is(err, errSpawnRefused) {
		t.Fatalf("err = %v, want a write error", err)
	}
	if st, spawns, _ := l.check(7); st != spawnAllowed || spawns != 0 {
		t.Errorf("a record that could not be written must not stay: (%s, %d)", st, spawns)
	}
}

func TestSpawnLedgerUndoTakesTheRecordBack(t *testing.T) {
	var l spawnLedger
	tk, err := l.begin(7, "e2e")
	if err != nil {
		t.Fatal(err)
	}
	if _, spawns, _ := l.check(7); spawns != 1 {
		t.Fatalf("spawns = %d, want 1", spawns)
	}
	tk.Undo()
	if _, spawns, _ := l.check(7); spawns != 0 {
		t.Errorf("spawns after undo = %d, want 0", spawns)
	}
}

func TestRunFailsWhenTheSpawnLedgerIsUnusable(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, env map[string]string)
		want  string
	}{
		{"corrupt file", func(t *testing.T, env map[string]string) {
			if err := os.WriteFile(filepath.Join(env["BROKER_STATE_DIR"], "alpha-org.spawns.json"), []byte("garbage"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "spawn ledger"},
		{"state dir is a file", func(t *testing.T, env map[string]string) {
			f := filepath.Join(t.TempDir(), "afile")
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			env["BROKER_STATE_DIR"] = f
		}, "spawn ledger"},
		{"relative state dir", func(t *testing.T, env map[string]string) { env["BROKER_STATE_DIR"] = "state" }, "BROKER_STATE_DIR"},
	} {
		t.Run(c.name, func(t *testing.T) {
			captureLog(t)
			lookup, sock := runEnv(t, buildOnlyTiers())
			env := map[string]string{}
			for _, k := range brokerEnvNames {
				if v, ok := lookup(k); ok {
					env[k] = v
				}
			}
			c.setup(t, env)
			err := run(t.Context(), lookupOf(env))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
			if _, statErr := os.Lstat(sock); !os.IsNotExist(statErr) {
				t.Error("a broker that failed startup must not leave a socket")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// the precise bound: a runner group that never assigns the run
// ---------------------------------------------------------------------------

// restrictedGroup is GET /orgs/{org}/actions/runner-groups with one group that
// admits only the named workflows.
func restrictedGroup(t *testing.T, workflows ...string) []byte {
	t.Helper()
	return mustJSON(t, map[string]any{"runner_groups": []any{map[string]any{
		"id": 42, "name": "build-ephemeral",
		"restricted_to_workflows": true, "selected_workflows": workflows,
	}}})
}

// runDoc is GET /repos/{repo}/actions/runs/{id}. The real shape was read from
// kolbeapp-de/lernstanderfassung: path carries no @ref and referenced_workflows
// is empty. That a workflow_run run keeps the triggering run's branch in
// head_branch is not verified here (the runs read all had branch main); the gate
// does not depend on it, because it judges that event at the default branch.
type runDoc struct {
	event, branch, path string
	pullRequest         int
	referenced          []string
}

func (d runDoc) json(t *testing.T) []byte {
	t.Helper()
	m := map[string]any{
		"id": 100, "event": d.event, "head_branch": d.branch, "head_sha": strings.Repeat("a", 40), "path": d.path,
		"repository":           map[string]any{"full_name": "alpha-org/app"},
		"pull_requests":        []any{},
		"referenced_workflows": []any{},
	}
	if d.pullRequest > 0 {
		m["pull_requests"] = []any{map[string]any{"number": d.pullRequest}}
	}
	if len(d.referenced) > 0 {
		var refs []any
		for _, p := range d.referenced {
			refs = append(refs, map[string]any{"path": p})
		}
		m["referenced_workflows"] = refs
	}
	return mustJSON(t, m)
}

const mainBuild = "alpha-org/app/.github/workflows/build.yml@refs/heads/main"

// groupCase runs one reconcile pass against a group and one run, and returns the
// launch count, the mint count and the log.
func groupCase(t *testing.T, group []byte, run runDoc) (launches, mints int, logs string) {
	t.Helper()
	buf := captureLog(t)
	rec := countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
	calls := wrapGH(t, func(c ghCall) ([]byte, bool) {
		switch groupListPath(c.path) {
		case "/orgs/alpha-org/actions/runner-groups":
			return group, true
		case "/repos/alpha-org/app/actions/runs/100":
			return run.json(t), true
		case "/repos/alpha-org/app":
			return []byte(`{"default_branch":"main"}`), true
		}
		return nil, false
	})
	reconcilePass(t, newServer(fakeTokens{token: "tok"}))
	return len(rec.withVerb("launch")), countMints(*calls), buf.String()
}

func TestGroupGateRefusesARunOnARefTheGroupDoesNotAdmit(t *testing.T) {
	launches, mints, logs := groupCase(t, restrictedGroup(t, mainBuild),
		runDoc{event: "workflow_dispatch", branch: "feature", path: ".github/workflows/build.yml"})
	if launches != 0 || mints != 0 {
		t.Fatalf("launches = %d, mints = %d, want 0/0: the group never assigns a run of refs/heads/feature", launches, mints)
	}
	if warnings(logs, "REFUSE job 7") != 1 || !strings.Contains(logs, "no runner of this tier will be assigned it") ||
		!strings.Contains(logs, "refs/heads/feature") {
		t.Errorf("want one WARNING naming job 7 and the ref, got %q", logs)
	}
}

func TestGroupGateAdmitsTheRunTheGroupNames(t *testing.T) {
	for name, c := range map[string]struct {
		group []byte
		run   runDoc
	}{
		"dispatch on main": {restrictedGroup(t, mainBuild), runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}},
		"path with @ref":   {restrictedGroup(t, mainBuild), runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml@refs/heads/main"}},
		"short ref entry":  {restrictedGroup(t, "alpha-org/app/.github/workflows/build.yml@main"), runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}},
		// The incident group: e2e.yml runs from the default branch for a workflow_run
		// event even when the run it follows was on a feature branch.
		"workflow_run follows the default branch": {restrictedGroup(t, mainBuild), runDoc{event: "workflow_run", branch: "feature", path: ".github/workflows/build.yml"}},
		"schedule":               {restrictedGroup(t, mainBuild), runDoc{event: "schedule", branch: "main", path: ".github/workflows/build.yml"}},
		"push of a tag":          {restrictedGroup(t, "alpha-org/app/.github/workflows/build.yml@refs/tags/v1.2.3"), runDoc{event: "push", branch: "v1.2.3", path: ".github/workflows/build.yml"}},
		"pull request merge ref": {restrictedGroup(t, "alpha-org/app/.github/workflows/build.yml@refs/pull/12/merge"), runDoc{event: "pull_request", branch: "x", path: ".github/workflows/build.yml", pullRequest: 12}},
		"reusable workflow the group names": {restrictedGroup(t, "alpha-org/shared/.github/workflows/build.yml@refs/heads/main"),
			runDoc{event: "workflow_dispatch", branch: "feature", path: ".github/workflows/caller.yml", referenced: []string{"alpha-org/shared/.github/workflows/build.yml@refs/heads/main"}}},
		"one unparseable entry beside a match": {restrictedGroup(t, "garbage", mainBuild), runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}},
	} {
		t.Run(name, func(t *testing.T) {
			launches, _, logs := groupCase(t, c.group, c.run)
			if launches != 1 {
				t.Errorf("launches = %d, want 1; log %q", launches, logs)
			}
		})
	}
}

// Anything the broker cannot establish is "do not spawn", loudly.
func TestGroupGateFailsClosedWhenItCannotTell(t *testing.T) {
	plain := runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}
	for name, c := range map[string]struct {
		group []byte
		run   runDoc
		want  string
	}{
		"event without a known ref":      {restrictedGroup(t, mainBuild), runDoc{event: "issue_comment", branch: "main", path: ".github/workflows/build.yml"}, `event "issue_comment" has no known workflow ref`},
		"pull request without a number":  {restrictedGroup(t, mainBuild), runDoc{event: "pull_request", branch: "x", path: ".github/workflows/build.yml"}, "exactly one pull request"},
		"unparseable entry and no match": {restrictedGroup(t, "garbage"), plain, "cannot parse"},
		"group reply lacks the field": {mustJSON(t, map[string]any{"runner_groups": []any{map[string]any{"id": 42, "name": "build-ephemeral"}}}),
			plain, "lacks restricted_to_workflows"},
	} {
		t.Run(name, func(t *testing.T) {
			launches, mints, logs := groupCase(t, c.group, c.run)
			if launches != 0 || mints != 0 {
				t.Fatalf("launches = %d, mints = %d, want 0/0", launches, mints)
			}
			if warnings(logs, "REFUSE job 7") != 1 || !strings.Contains(logs, c.want) {
				t.Errorf("want one WARNING containing %q, got %q", c.want, logs)
			}
		})
	}
}

func TestGroupGateFailsClosedWhenGitHubCannotBeRead(t *testing.T) {
	for name, fail := range map[string]string{
		"group list": "/orgs/alpha-org/actions/runner-groups",
		"run":        "/repos/alpha-org/app/actions/runs/100",
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			rec := countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
			healthy := gh
			ghStub(t, func(c ghCall) ([]byte, error) {
				switch groupListPath(c.path) {
				case fail:
					return nil, errors.New("502 bad gateway")
				case "/orgs/alpha-org/actions/runner-groups":
					return restrictedGroup(t, mainBuild), nil
				}
				return healthy(c.method, c.path, c.token, c.body)
			})
			reconcilePass(t, newServer(fakeTokens{token: "tok"}))
			if n := len(rec.withVerb("launch")); n != 0 {
				t.Fatalf("launches = %d, want 0", n)
			}
			if warnings(logs.String(), "REFUSE job 7") != 1 || !strings.Contains(logs.String(), "502") {
				t.Errorf("want one WARNING with the cause, got %q", logs.String())
			}
		})
	}
}

// Two jobs of the admitted run: both still get their runner.
func TestAdmittedJobsOfARestrictedGroupAreStillServed(t *testing.T) {
	rec := countEnv(t, fixed(7, 8), fixed[string](), func() []ghRunner { return nil })
	wrapGH(t, func(c ghCall) ([]byte, bool) {
		switch groupListPath(c.path) {
		case "/orgs/alpha-org/actions/runner-groups":
			return restrictedGroup(t, mainBuild), true
		case "/repos/alpha-org/app/actions/runs/100":
			return runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}.json(t), true
		}
		return nil, false
	})
	reconcilePass(t, newServer(fakeTokens{token: "tok"}))
	if n := len(rec.withVerb("launch")); n != 2 {
		t.Fatalf("launches = %d, want 2", n)
	}
}

func TestUnrestrictedGroupNeedsNoRunLookup(t *testing.T) {
	spawnEnv(t, nil)
	calls := ghStub(t, func(c ghCall) ([]byte, error) {
		if isGroupList(c.path) {
			return groupsReply(t, "build-ephemeral", 42), nil
		}
		return []byte(`{"encoded_jit_config":"JIT"}`), nil
	})
	newServer(fakeTokens{token: "tok"}).safeSpawnRun(7, 0, "build", "alpha-org/app") // no run id: fine without a restriction
	for _, c := range *calls {
		if strings.Contains(c.path, "/actions/runs/") {
			t.Errorf("an unrestricted group must not read the run: %v", c)
		}
	}
	if countMints(*calls) != 1 {
		t.Errorf("mints = %d, want 1", countMints(*calls))
	}
}

// A refused job is not malicious and its run may hold other jobs: the broker
// only reads, it never cancels.
func TestGroupRefusalIsNotACancel(t *testing.T) {
	spawnEnv(t, nil)
	calls := wrapGH(t, func(c ghCall) ([]byte, bool) {
		switch groupListPath(c.path) {
		case "/orgs/alpha-org/actions/runner-groups":
			return restrictedGroup(t, mainBuild), true
		case "/repos/alpha-org/app/actions/runs/100":
			return runDoc{event: "workflow_dispatch", branch: "feature", path: ".github/workflows/build.yml"}.json(t), true
		}
		return nil, false
	})
	newServer(fakeTokens{token: "tok"}).safeSpawnRun(7, 100, "build", "alpha-org/app")
	if len(*calls) == 0 {
		t.Fatal("no GitHub call recorded")
	}
	for _, c := range *calls {
		if c.method != "GET" {
			t.Errorf("a refused job must cost only reads, got %s %s", c.method, c.path)
		}
	}
}

// ---------------------------------------------------------------------------
// runners that were used are not wasted
// ---------------------------------------------------------------------------

// GitHub hands an idle runner any queued job of its labels, so with a queue
// deeper than the free slots a job can have several runners launched "for" it
// that all serve other jobs. Those are credited back once seen working; the
// job must never be locked out for it.
func TestUsedRunnersAreCreditedBackSoAJobNeverLocksItselfOut(t *testing.T) {
	logs := captureLog(t)
	var vms []string
	var runners []ghRunner
	rec := countEnv(t, fixed(7), func() []string { return vms }, func() []ghRunner { return runners })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now

	const cycles = maxSpawnsPerJob + 2
	for i := 0; i < cycles; i++ {
		clock.Advance(5 * time.Minute) // past any backoff
		vms, runners = nil, nil
		reconcilePass(t, srv)
		launch := rec.withVerb("launch")
		if len(launch) == 0 {
			t.Fatalf("cycle %d: nothing launched for a queued job with no runner", i+1)
		}
		name := launch[len(launch)-1].argv[5]
		// The runner took another job: it is listed and busy, then it is gone.
		vms, runners = []string{name}, []ghRunner{{name, "online", true}}
		reconcilePass(t, srv)
	}
	if n := len(rec.withVerb("launch")); n <= maxSpawnsPerJob {
		t.Errorf("launches = %d over %d cycles, want more than the cap of %d: used runners must not count", n, cycles, maxSpawnsPerJob)
	}
	if strings.Contains(logs.String(), "REFUSE") {
		t.Errorf("a job whose runners all worked was refused: %q", logs.String())
	}
}

func TestAWebhookThatShowsARunnerWorkingCreditsIt(t *testing.T) {
	srv, _ := completedEnv(t)
	srv.spawns.jobs = map[int]spawnRecord{7: unused(7, 2, time.Now())}
	for _, action := range []string{"in_progress", "completed"} {
		ev := completedEvent("ci-build-7-aaaaa0", "alpha-org/app")
		ev["action"] = action
		postJob(t, srv, ev)
		srv.wg.Wait()
		// One runner credited by the first event; the second names it again (idempotent).
		if _, spawns, _ := srv.spawns.check(7); spawns != 1 {
			t.Errorf("after %s: spawns = %d, want 1", action, spawns)
		}
	}
}

// A job that has just had a runner launched (still booting, or backing off) is
// ordinary demand, not a refusal: it must not hide another job's need behind it
// and must not produce a WARNING.
func TestABackingOffJobIsDemandAndNotAWarning(t *testing.T) {
	logs := captureLog(t)
	clock := newFakeClock()
	rec := countEnv(t, fixed(1, 2), fixed("ci-build-1-aaaaa0"), func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	srv.spawns.now = clock.Now
	srv.spawns.jobs = map[int]spawnRecord{1: {Runners: []string{"ci-build-1-aaaaa0"}, Last: clock.Now(), Tier: "build"}}

	reconcilePass(t, srv)
	launch := rec.withVerb("launch")
	if len(launch) != 1 || !strings.Contains(launch[0].argv[5], "ci-build-2-") {
		t.Fatalf("launches = %v, want exactly one, for job 2: job 1's booting runner covers job 1", launch)
	}
	if strings.Contains(logs.String(), "WARNING") {
		t.Errorf("a healthy booting job produced a warning: %q", logs.String())
	}
}

func TestAHealthyBootingJobProducesNoWarningAcrossPasses(t *testing.T) {
	logs := captureLog(t)
	var vms []string
	rec := countEnv(t, fixed(7), func() []string { return vms }, func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	clock := newFakeClock()
	srv.spawns.now = clock.Now
	reconcilePass(t, srv)
	vms = []string{rec.withVerb("launch")[0].argv[5]} // booting
	clock.Advance(30 * time.Second)
	reconcilePass(t, srv)
	vms = nil // gone before the backoff is over: still no warning, and no second launch
	clock.Advance(30 * time.Second)
	reconcilePass(t, srv)
	if n := len(rec.withVerb("launch")); n != 1 {
		t.Errorf("launches = %d, want 1", n)
	}
	if strings.Contains(logs.String(), "WARNING") {
		t.Errorf("unexpected warning: %q", logs.String())
	}
}

// ---------------------------------------------------------------------------
// paging of the runner-group list
// ---------------------------------------------------------------------------

// pagedGroups serves the runner-group list in pages of 100, the group of tier
// "build" on the page given. A request without page parameters gets page 1, as
// GitHub would answer it.
func pagedGroups(t *testing.T, onPage int, workflows ...string) func(c ghCall) ([]byte, bool) {
	t.Helper()
	return func(c ghCall) ([]byte, bool) {
		if groupListPath(c.path) != "/orgs/alpha-org/actions/runner-groups" {
			return nil, false
		}
		page := 1
		if _, q, ok := strings.Cut(c.path, "?"); ok {
			if _, err := fmt.Sscanf(q, "per_page=100&page=%d", &page); err != nil {
				t.Errorf("runner-group list asked with an unexpected query %q", q)
			}
		}
		groups := []any{}
		if page == onPage {
			groups = append(groups, map[string]any{"id": 42, "name": "build-ephemeral", "restricted_to_workflows": true, "selected_workflows": workflows})
		}
		for len(groups) < 100 && page < onPage {
			groups = append(groups, map[string]any{"id": 1000 + len(groups), "name": fmt.Sprintf("filler-%d-%d", page, len(groups)), "restricted_to_workflows": false})
		}
		return mustJSON(t, map[string]any{"runner_groups": groups}), true
	}
}

// More than 30 groups, and ours is not on the first page: the gate must read on,
// not conclude "not found" and shut the tier down for every job.
func TestGroupGateFindsAGroupOnALaterPage(t *testing.T) {
	logs := captureLog(t)
	rec := countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
	wrapGH(t, func(c ghCall) ([]byte, bool) {
		if b, ok := pagedGroups(t, 2, mainBuild)(c); ok {
			return b, true
		}
		if c.path == "/repos/alpha-org/app/actions/runs/100" {
			return runDoc{event: "workflow_dispatch", branch: "main", path: ".github/workflows/build.yml"}.json(t), true
		}
		return nil, false
	})
	reconcilePass(t, newServer(fakeTokens{token: "tok"}))
	if n := len(rec.withVerb("launch")); n != 1 {
		t.Fatalf("launches = %d, want 1; log %q", n, logs.String())
	}
}

// A listing that never ends is not read forever: the gate gives up, loudly.
func TestGroupGateGivesUpOnAnEndlessGroupList(t *testing.T) {
	logs := captureLog(t)
	rec := countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
	wrapGH(t, pagedGroups(t, maxGroupPages+5, mainBuild))
	reconcilePass(t, newServer(fakeTokens{token: "tok"}))
	if n := len(rec.withVerb("launch")); n != 0 {
		t.Fatalf("launches = %d, want 0", n)
	}
	if !strings.Contains(logs.String(), "more than") {
		t.Errorf("want a WARNING that says the list was too long, got %q", logs.String())
	}
}

// A transient GitHub error blocks this pass and nothing else: the ledger holds
// no record of it, and the next healthy pass launches.
func TestATransientGitHubErrorOnlyBlocksThatPass(t *testing.T) {
	rec := countEnv(t, fixed(7), fixed[string](), func() []ghRunner { return nil })
	srv := newServer(fakeTokens{token: "tok"})
	failing := true
	healthy := gh
	ghStub(t, func(c ghCall) ([]byte, error) {
		if failing && isGroupList(c.path) {
			return nil, errors.New("502 bad gateway")
		}
		return healthy(c.method, c.path, c.token, c.body)
	})
	reconcilePass(t, srv)
	if n := len(rec.withVerb("launch")); n != 0 {
		t.Fatalf("launches during the outage = %d, want 0", n)
	}
	if st, spawns, _ := srv.spawns.check(7); st != spawnAllowed || spawns != 0 {
		t.Errorf("ledger after the outage = (%s, %d), want (allowed, 0)", st, spawns)
	}
	failing = false
	reconcilePass(t, srv)
	if n := len(rec.withVerb("launch")); n != 1 {
		t.Errorf("launches after recovery = %d, want 1", n)
	}
}

package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bartixcloud/runner-broker/docker"
)

func capEnv(t *testing.T, limit int) (*fakeDockerAPI, map[string]tier) {
	t.Helper()
	f := &fakeDockerAPI{}
	useDocker(t, f)
	swap(t, &maxTotalRunners, limit)
	swap(t, &runnerGroupDefault, 1)
	swap(t, &availableBytes, func() (uint64, error) { return 64 << 30, nil })
	captureLog(t)
	return f, dockerTiers(t)
}

func TestTotalCapRefusesFifthAcrossProfiles(t *testing.T) {
	f, tiers := capEnv(t, 4)
	f.add("ci-akd-1-aaaaa1", "akd")
	f.add("ci-akd-2-aaaaa2", "akd")
	f.add("ci-akd-reaktor-3-aaaaa3", "akd-reaktor")
	if !tryReserve("akd", tiers) {
		t.Fatal("positive control: the fourth runner of the box must be admitted")
	}
	releaseReservation("akd")
	f.add("ci-akd-agent-4-aaaaa4", "akd-agent")
	logs := captureLog(t)
	if tryReserve("akd", tiers) {
		t.Error("a fifth runner across profiles was admitted")
	}
	if !strings.Contains(logs.String(), "ADMISSION REFUSED total") {
		t.Errorf("log = %q", logs.String())
	}
}

func TestTotalCapCountsInProcessReservations(t *testing.T) {
	f, tiers := capEnv(t, 4)
	f.add("ci-akd-1-aaaaa1", "akd")
	f.add("ci-akd-2-aaaaa2", "akd")
	swap(t, &reserved, map[string]int{"akd": 1, "akd-agent": 1})
	if tryReserve("akd", tiers) {
		t.Error("two running + two reserved = 4: the next must wait")
	}
}

func TestTotalCapRefusesWhenListingFails(t *testing.T) {
	f, tiers := capEnv(t, 4)
	f.listErr = errDaemonDown
	logs := captureLog(t)
	if tryReserve("akd", tiers) {
		t.Error("not being able to count must refuse")
	}
	if !strings.Contains(logs.String(), "ERROR") {
		t.Errorf("log = %q", logs.String())
	}
}

func TestTotalCapZeroDisablesCheck(t *testing.T) {
	f, tiers := capEnv(t, 0)
	for i := 0; i < 3; i++ {
		f.add(fmt.Sprintf("ci-akd-%d-aaaaa%d", i+1, i), "akd")
	}
	f.add("ci-akd-agent-9-bbbbbb", "akd-agent")
	f.add("ci-akd-reaktor-9-cccccc", "akd-reaktor")
	if !tryReserve("akd", tiers) {
		t.Error("with no ceiling only the tier max applies (akd has 3 of 4)")
	}
}

func TestTotalCapNeverExceededUnderConcurrency(t *testing.T) {
	f, tiers := capEnv(t, 4)
	dockerSpawnGH(t)
	const jobs = 20
	pending := make([]int, 0, jobs)
	for i := 1; i <= jobs; i++ {
		pending = append(pending, i)
	}
	created := map[int]bool{}
	for round := 0; len(pending) > 0 && round < 20; round++ {
		var wg sync.WaitGroup
		var mu sync.Mutex
		var still []int
		for _, id := range pending {
			wg.Add(1)
			go func() {
				defer wg.Done()
				name, err := spawn("tok", id, "akd", tiers, map[string]string{}, "ekd-akd/infra")
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil:
					t.Errorf("job %d: %v", id, err)
				case name == "":
					still = append(still, id) // refused: waits for a free slot
				default:
					created[id] = true
				}
			}()
		}
		wg.Wait()
		f.mu.Lock()
		if f.peak > 4 {
			t.Errorf("round %d: %d containers existed at once, ceiling is 4", round, f.peak)
		}
		f.containers = nil // the jobs finish and their containers go away
		f.mu.Unlock()
		pending = still
	}
	if len(created) != jobs {
		t.Errorf("only %d of %d jobs ever started", len(created), jobs)
	}
}

func TestSameJobIdSpawnsOnce(t *testing.T) {
	f, tiers := capEnv(t, 4)
	dockerSpawnGH(t)
	hold := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	f.onCreate = func(docker.CreateRequest) error {
		once.Do(func() { close(entered) })
		<-hold
		return nil
	}
	srv := &server{tokens: fakeTokens{token: "org"}, repoTokens: fakeTokens{token: "repo"}, tiers: tiers, secrets: map[string]string{}}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); srv.safeSpawnRun(7, 6, "akd", "ekd-akd/infra") }()
	<-entered // the first launch is in flight and holds the claim
	srv.safeSpawnRun(7, 6, "akd", "ekd-akd/infra")
	close(hold)
	wg.Wait()
	if f.createCount() != 1 {
		t.Errorf("creates = %d, want one container per job id", f.createCount())
	}
}

func TestFourAkdStartWhenReaktorAndAgentIdle(t *testing.T) {
	f, tiers := capEnv(t, 4)
	dockerSpawnGH(t)
	for i := 1; i <= 4; i++ {
		if name, err := spawn("tok", i, "akd", tiers, map[string]string{}, "ekd-akd/infra"); err != nil || name == "" {
			t.Fatalf("akd job %d: (%q, %v)", i, name, err)
		}
	}
	if name, _ := spawn("tok", 5, "akd", tiers, map[string]string{}, "ekd-akd/infra"); name != "" {
		t.Error("the fifth must wait")
	}
	if f.createCount() != 4 {
		t.Errorf("creates = %d", f.createCount())
	}
}

func TestPerTierMaxHoldsBelowTotalCap(t *testing.T) {
	f, tiers := capEnv(t, 4)
	dockerSpawnGH(t)
	keys := map[string]string{"REAKTOR_APP_KEY_B64": "a2V5"}
	if name, err := spawn("tok", 1, "akd-reaktor", tiers, keys, "ekd-akd/reaktor"); err != nil || name == "" {
		t.Fatalf("first reaktor job: (%q, %v)", name, err)
	}
	if name, err := spawn("tok", 2, "akd-reaktor", tiers, keys, "ekd-akd/reaktor"); err != nil || name != "" {
		t.Errorf("second reaktor job: (%q, %v), want it to wait (max_runners 1)", name, err)
	}
	if f.createCount() != 1 {
		t.Errorf("creates = %d", f.createCount())
	}
}

func TestWaitingReaktorJobStartsAfterAkdSlotFrees(t *testing.T) {
	f, tiers := capEnv(t, 4)
	calls := dockerSpawnGH(t)
	for i := 1; i <= 4; i++ {
		f.add(fmt.Sprintf("ci-akd-%d-aaaaa%d", i, i), "akd")
	}
	keys := map[string]string{"REAKTOR_APP_KEY_B64": "a2V5"}
	if name, err := spawn("tok", 9, "akd-reaktor", tiers, keys, "ekd-akd/reaktor"); err != nil || name != "" {
		t.Fatalf("(%q, %v): a full box makes the job wait, it is neither an error nor a deny", name, err)
	}
	for _, p := range ghPaths(*calls) {
		if strings.HasSuffix(p, "/cancel") || strings.HasPrefix(p, "POST ") {
			t.Errorf("waiting must not mint or cancel: %v", ghPaths(*calls))
		}
	}
	f.mu.Lock()
	f.containers = f.containers[1:] // an akd job finished
	f.mu.Unlock()
	if name, err := spawn("tok", 9, "akd-reaktor", tiers, keys, "ekd-akd/reaktor"); err != nil || name == "" {
		t.Errorf("after a slot freed: (%q, %v)", name, err)
	}
}

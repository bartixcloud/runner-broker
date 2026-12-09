package main

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

const diskTierYAML = `tiers:
  build:
    image: runner-base
    network: nat-ci
    runner_group: build-ephemeral
    cpu: "2"
    mem: 4GiB
    disk: 30GiB
    max_runners: 4
    allowlist: ["*"]
    secrets: []
`

func TestLoadTiersReadsAnOptionalDisk(t *testing.T) {
	tiers, err := loadTierYAML(t, diskTierYAML)
	if err != nil {
		t.Fatal(err)
	}
	if got := tiers["build"].Disk; got != "30GiB" {
		t.Errorf("disk = %q, want 30GiB", got)
	}
	// Without the key the tier keeps the pool's default volume size.
	tiers, err = loadTierYAML(t, strings.Replace(diskTierYAML, "    disk: 30GiB\n", "", 1))
	if err != nil || tiers["build"].Disk != "" {
		t.Errorf("tier without disk: (%q, %v)", tiers["build"].Disk, err)
	}
}

func TestLoadTiersRefusesABadDisk(t *testing.T) {
	for _, bad := range []string{"lots", "0", "30XiB", `""`, "[30GiB]"} {
		if _, err := loadTierYAML(t, strings.Replace(diskTierYAML, "30GiB", bad, 1)); err == nil {
			t.Errorf("disk %s should be refused", bad)
		}
	}
}

func TestLaunchPutsTheDiskOnTheInstancesOwnRootDevice(t *testing.T) {
	rec := spawnEnv(t, nil)
	tiers := map[string]tier{"build": tiersFixture["build"]}
	cfg := tiers["build"]
	cfg.Disk = "30GiB"
	tiers["build"] = cfg
	name, err := spawn("tok", 7, "build", tiers, map[string]string{}, "alpha-org/app")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"incus", "--project", "alpha-org", "launch", "runner-base", name, "--ephemeral",
		"--network", "nat-ci", "-c", "limits.cpu=2", "-c", "limits.memory=4GiB", "-d", "root,size=30GiB"}
	if got := rec.withVerb("launch"); len(got) != 1 || !reflect.DeepEqual(got[0].argv, want) {
		t.Errorf("launch argv = %v, want %v", got, want)
	}
}

func diskTier(disk string) tier {
	cfg := tiersFixture["build"]
	cfg.Disk = disk
	return cfg
}

func TestPoolHasRoomKeepsTheFloorAfterTheRunnersDisk(t *testing.T) {
	swap(t, &diskFloorBytes, 25<<30)
	// 30GiB disk + 25GiB floor = 55GiB needed.
	swap(t, &poolFreeBytes, func() (uint64, error) { return 56 << 30, nil })
	if !poolHasRoom("build", diskTier("30GiB")) {
		t.Error("56GiB free must admit a 30GiB runner above a 25GiB floor")
	}
	swap(t, &poolFreeBytes, func() (uint64, error) { return 54 << 30, nil })
	if poolHasRoom("build", diskTier("30GiB")) {
		t.Error("54GiB free must refuse")
	}
}

func TestPoolHasRoomChecksTheFloorEvenWithoutADiskSize(t *testing.T) {
	swap(t, &diskFloorBytes, 25<<30)
	swap(t, &poolFreeBytes, func() (uint64, error) { return 20 << 30, nil })
	if poolHasRoom("build", diskTier("")) {
		t.Error("a pool below the floor must refuse every runner")
	}
	swap(t, &poolFreeBytes, func() (uint64, error) { return 26 << 30, nil })
	if !poolHasRoom("build", diskTier("")) {
		t.Error("a pool above the floor admits a runner without a disk size")
	}
}

func TestPoolHasRoomRefusesWhenThePoolCannotBeMeasured(t *testing.T) {
	swap(t, &poolFreeBytes, func() (uint64, error) { return 0, &testErr{"incus down"} })
	if poolHasRoom("build", diskTier("")) {
		t.Error("an unmeasurable pool must refuse, not admit")
	}
}

func TestPoolHasRoomDoesNotWrapAroundOnAHugeFloor(t *testing.T) {
	swap(t, &diskFloorBytes, math.MaxUint64)
	swap(t, &poolFreeBytes, func() (uint64, error) { return 1 << 60, nil })
	if poolHasRoom("build", diskTier("30GiB")) {
		t.Error("a floor above the free space must refuse")
	}
}

func TestTryReserveRefusesOnAFullPoolAndKeepsTheSlot(t *testing.T) {
	freshState(t)
	logs := captureLog(t)
	swap(t, &runningRunners, func(string) ([]string, error) { return nil, nil })
	swap(t, &availableBytes, func() (uint64, error) { return 1 << 60, nil })
	swap(t, &diskFloorBytes, 25<<30)
	swap(t, &poolFreeBytes, func() (uint64, error) { return 10 << 30, nil })
	if tryReserve("build", tiersFixture) {
		t.Error("a full pool must refuse")
	}
	if !strings.Contains(logs.String(), "WARNING ADMISSION REFUSED tier=build") || reserved["build"] != 0 {
		t.Errorf("refusal not logged or slot consumed: %q reserved=%d", logs.String(), reserved["build"])
	}
}

func TestIncusPoolFreeReadsTotalMinusUsed(t *testing.T) {
	incusStub(t, func(c incusCall) (string, string, int) {
		// The project flag is part of every call; `incus query` would refuse it on the real host.
		want := []string{"incus", "--project", incusProject, "storage", "show", "default", "--resources"}
		if !reflect.DeepEqual(c.argv, want) {
			t.Errorf("argv = %v, want %v", c.argv, want)
		}
		return "space:\n  used: 108099379200\n  total: 295279001600\n", "", 0
	})
	got, err := incusPoolFree("default")
	if err != nil || got != 295279001600-108099379200 {
		t.Errorf("got (%d, %v)", got, err)
	}
}

func TestIncusPoolFreeRefusesDoubtfulAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"not yaml":     "space: [",
		"empty":        "{}",
		"used > total": "space:\n  total: 10\n  used: 11\n",
	} {
		incusStub(t, func(incusCall) (string, string, int) { return body, "", 0 })
		if _, err := incusPoolFree("default"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	incusStub(t, func(incusCall) (string, string, int) { return "", "boom", 1 })
	if _, err := incusPoolFree("default"); err == nil {
		t.Error("a failing incus must be an error")
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// runInfo is what the gate reads of a workflow run.
type runInfo struct {
	Event      string
	HeadBranch string
	HeadRepo   string
	Repo       string
}

// gateVerdict is the closed set of run-gate outcomes.
type gateVerdict int

const (
	gateAdmit   gateVerdict = iota // start the runner
	gateReject                     // not an allowed run: cancel it
	gateUnknown                    // GitHub could not tell us: neither start nor cancel, retry later
)

func (v gateVerdict) String() string {
	switch v {
	case gateAdmit:
		return "admit"
	case gateReject:
		return "reject"
	case gateUnknown:
		return "unknown"
	default:
		return "invalid"
	}
}

// runReply is the part of GET /repos/{repo}/actions/runs/{id} the gate reads.
// Pointers tell a missing object from an empty one: absent is "unknown", never
// a value the gate could mistake for a match.
type runReply struct {
	Event      string `json:"event"`
	HeadBranch string `json:"head_branch"`
	HeadRepo   *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// fetchRun reads one run. An error or an incomplete reply is an error: the
// caller must treat it as "do not know".
func fetchRun(token, repoFullName string, runID int) (runInfo, error) {
	raw, err := gh("GET", fmt.Sprintf("/repos/%s/actions/runs/%d", repoFullName, runID), token, nil)
	if err != nil {
		return runInfo{}, err
	}
	var r runReply
	if err := json.Unmarshal(raw, &r); err != nil {
		return runInfo{}, fmt.Errorf("run reply is not the expected JSON: %w", err)
	}
	if r.Event == "" || r.HeadBranch == "" || r.HeadRepo == nil || r.HeadRepo.FullName == "" || r.Repository == nil || r.Repository.FullName == "" {
		return runInfo{}, fmt.Errorf("run %d reply lacks event, head_branch, head_repository or repository", runID)
	}
	return runInfo{Event: r.Event, HeadBranch: r.HeadBranch, HeadRepo: r.HeadRepo.FullName, Repo: r.Repository.FullName}, nil
}

// defaultBranch reads the repo's default branch; an empty one is an error.
func defaultBranch(token, repoFullName string) (string, error) {
	raw, err := gh("GET", "/repos/"+repoFullName, token, nil)
	if err != nil {
		return "", err
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("repo reply is not the expected JSON: %w", err)
	}
	if r.DefaultBranch == "" {
		return "", fmt.Errorf("repo reply of %s has no default_branch", repoFullName)
	}
	return r.DefaultBranch, nil
}

// runGate decides whether the run behind a queued job may get a runner of tier
// t. It is the broker's own boundary, because the free plan has no branch
// protection, rulesets or runner groups: an allowlist names a repo, not a run,
// and any collaborator could otherwise start a workflow that asks for this
// profile (and its key). gateDefaultBranchManual admits exactly the runs a
// maintainer or the schedule starts on the default branch of the repo itself:
// event workflow_dispatch or schedule, head branch = default branch, head repo =
// the repo (no fork). Everything else is a reject; a failed or incomplete
// lookup is unknown.
func runGate(token string, t tier, repoFullName string, runID int) (gateVerdict, string) {
	switch t.RunGate {
	case gateNone:
		return gateAdmit, ""
	case gateDefaultBranchManual:
		if runID < 1 {
			return gateUnknown, "no run id"
		}
		if !repoNameRe.MatchString(repoFullName) {
			return gateUnknown, "not an owner/repo name"
		}
		run, err := fetchRun(token, repoFullName, runID)
		if err != nil {
			return gateUnknown, err.Error()
		}
		if run.Event != "workflow_dispatch" && run.Event != "schedule" {
			return gateReject, fmt.Sprintf("event %q is not workflow_dispatch or schedule", run.Event)
		}
		if run.Repo != repoFullName || run.HeadRepo != repoFullName {
			return gateReject, fmt.Sprintf("run of %q from head repo %q is not a run of %q itself", run.Repo, run.HeadRepo, repoFullName)
		}
		def, err := defaultBranch(token, repoFullName)
		if err != nil {
			return gateUnknown, err.Error()
		}
		if run.HeadBranch != def {
			return gateReject, fmt.Sprintf("branch %q is not the default branch %q", run.HeadBranch, def)
		}
		return gateAdmit, ""
	default:
		panic(fmt.Sprintf("unknown run gate %d", t.RunGate))
	}
}

// gateReason shortens an attacker-influenced reason for the journal.
func gateReason(s string) string { return truncate(strings.ReplaceAll(s, "\n", " "), 200) }

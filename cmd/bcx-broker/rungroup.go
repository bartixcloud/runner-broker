package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// A runner group can be restricted to named workflows
// ("owner/repo/.github/workflows/e2e.yml@refs/heads/main"). GitHub then never
// assigns a job of any other workflow, or of the same workflow at another ref,
// to a runner of that group, and says nothing: the job stays queued and the
// runner minted for it idles until the reaper deletes it. groupGate asks the
// same question GitHub will, before the broker spends a runner on the answer.

// groupInfo is what the gate reads of one runner group.
type groupInfo struct {
	Restricted bool
	Workflows  []string
}

// runnerGroupEntry is one group of GET /orgs/{org}/actions/runner-groups as the
// broker reads it. restricted_to_workflows is a pointer: a reply that lacks it
// is unknown, never a group without a restriction.
type runnerGroupEntry struct {
	Name                  string   `json:"name"`
	ID                    int      `json:"id"`
	RestrictedToWorkflows *bool    `json:"restricted_to_workflows"`
	SelectedWorkflows     []string `json:"selected_workflows"`
}

// groupListReply is the list endpoint's envelope.
type groupListReply struct {
	RunnerGroups []runnerGroupEntry `json:"runner_groups"`
}

// maxGroupPages bounds the group walk, for the same reason as maxRunnerPages: a
// partial list would turn "the group is on a later page" into "no such group".
const maxGroupPages = 10

// findRunnerGroup reads the org's runner groups, a page of listPage at a time
// (GitHub's default of 30 would hide the groups behind the first page), until it
// finds the one called name. An org with more groups than maxGroupPages pages is
// an error, not a guess.
func findRunnerGroup(token, name string) (runnerGroupEntry, error) {
	for page := 1; page <= maxGroupPages; page++ {
		raw, err := gh("GET", fmt.Sprintf("/orgs/%s/actions/runner-groups?per_page=%d&page=%d", target, listPage, page), token, nil)
		if err != nil {
			return runnerGroupEntry{}, err
		}
		var reply groupListReply
		if err := json.Unmarshal(raw, &reply); err != nil {
			return runnerGroupEntry{}, fmt.Errorf("runner-groups reply is not the expected JSON: %w", err)
		}
		for _, g := range reply.RunnerGroups {
			if g.Name == name {
				return g, nil
			}
		}
		if len(reply.RunnerGroups) < listPage {
			return runnerGroupEntry{}, fmt.Errorf("runner group %q not found in org %s", name, target)
		}
	}
	return runnerGroupEntry{}, fmt.Errorf("org %s has more than %d runner groups: refusing a partial list", target, listPage*maxGroupPages)
}

// groupRunReply is the part of GET /repos/{repo}/actions/runs/{id} the gate
// reads: what decides which workflow file at which ref GitHub judges.
type groupRunReply struct {
	Event      string `json:"event"`
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	Path       string `json:"path"`
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
	ReferencedWorkflows []struct {
		Path string `json:"path"`
	} `json:"referenced_workflows"`
}

var fullSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// groupGate caches what one reconcile pass (or one spawn) reads, so a pass over
// many queued jobs asks GitHub about each group, run and repo once. It is not
// safe for concurrent use: a pass is sequential and a spawn makes its own.
type groupGate struct {
	groups   map[string]groupInfo
	runs     map[string]groupRunReply
	defaults map[string]string
}

func newGroupGate() *groupGate {
	return &groupGate{groups: map[string]groupInfo{}, runs: map[string]groupRunReply{}, defaults: map[string]string{}}
}

// group reads the restriction of the org runner group called name.
func (g *groupGate) group(token, name string) (groupInfo, error) {
	if info, ok := g.groups[name]; ok {
		return info, nil
	}
	rg, err := findRunnerGroup(token, name)
	if err != nil {
		return groupInfo{}, fmt.Errorf("cannot read runner group %q: %w", name, err)
	}
	if rg.RestrictedToWorkflows == nil {
		return groupInfo{}, fmt.Errorf("runner group %q reply lacks restricted_to_workflows", name)
	}
	info := groupInfo{Restricted: *rg.RestrictedToWorkflows, Workflows: rg.SelectedWorkflows}
	g.groups[name] = info
	return info, nil
}

func (g *groupGate) run(token, repo string, runID int) (groupRunReply, error) {
	key := fmt.Sprintf("%s#%d", repo, runID)
	if r, ok := g.runs[key]; ok {
		return r, nil
	}
	raw, err := gh("GET", fmt.Sprintf("/repos/%s/actions/runs/%d", repo, runID), token, nil)
	if err != nil {
		return groupRunReply{}, fmt.Errorf("cannot read run %d of %s: %w", runID, repo, err)
	}
	var r groupRunReply
	if err := json.Unmarshal(raw, &r); err != nil {
		return groupRunReply{}, fmt.Errorf("run reply is not the expected JSON: %w", err)
	}
	if r.Event == "" || r.Path == "" || r.Repository == nil || !strings.EqualFold(r.Repository.FullName, repo) {
		return groupRunReply{}, fmt.Errorf("run %d reply lacks event or path, or names another repository", runID)
	}
	g.runs[key] = r
	return r, nil
}

func (g *groupGate) defaultBranch(token, repo string) (string, error) {
	if b, ok := g.defaults[repo]; ok {
		return b, nil
	}
	b, err := defaultBranch(token, repo)
	if err != nil {
		return "", err
	}
	g.defaults[repo] = b
	return b, nil
}

// workflowRefs are the refs GitHub can judge the run's workflow file at, by
// event. Only events whose ref is known are mapped; any other is unknown, which
// the caller treats as "do not spawn", never as "assume it matches".
//
//   - workflow_dispatch, push: the ref the event ran on. Either can be a tag, and
//     head_branch then holds the tag name, so both spellings are tried.
//   - schedule, workflow_run, repository_dispatch: always the default branch, not
//     head_branch (for workflow_run that is the triggering run's branch).
//   - pull_request: refs/pull/<n>/merge.
func (g *groupGate) workflowRefs(token, repo string, run groupRunReply) ([]string, error) {
	switch run.Event {
	case "workflow_dispatch", "push":
		if run.HeadBranch == "" {
			return nil, fmt.Errorf("run has no head_branch")
		}
		return withSHA([]string{"refs/heads/" + run.HeadBranch, "refs/tags/" + run.HeadBranch}, run.HeadSHA), nil
	case "schedule", "workflow_run", "repository_dispatch":
		def, err := g.defaultBranch(token, repo)
		if err != nil {
			return nil, err
		}
		return []string{"refs/heads/" + def}, nil
	case "pull_request":
		if len(run.PullRequests) != 1 || run.PullRequests[0].Number < 1 {
			return nil, fmt.Errorf("pull_request run does not name exactly one pull request")
		}
		return []string{fmt.Sprintf("refs/pull/%d/merge", run.PullRequests[0].Number)}, nil
	default:
		return nil, fmt.Errorf("event %q has no known workflow ref", run.Event)
	}
}

func withSHA(refs []string, sha string) []string {
	if fullSHARe.MatchString(sha) {
		refs = append(refs, sha)
	}
	return refs
}

// splitWorkflowEntry splits "owner/repo/path@ref". Both halves must be present.
func splitWorkflowEntry(entry string) (path, ref string, ok bool) {
	path, ref, ok = strings.Cut(entry, "@")
	return path, ref, ok && path != "" && ref != ""
}

// refMatches compares a group entry's ref with a ref GitHub judges at. An entry
// may spell a branch or tag in full or by its short name.
func refMatches(entryRef, ref string) bool {
	if entryRef == ref {
		return true
	}
	if short, ok := strings.CutPrefix(ref, "refs/heads/"); ok && entryRef == short {
		return true
	}
	if short, ok := strings.CutPrefix(ref, "refs/tags/"); ok && entryRef == short {
		return true
	}
	return false
}

// check decides whether a runner minted into tier t's group can ever be
// assigned the job of run runID in repo. gateAdmit: yes (or there is nothing to
// check). gateReject: no, GitHub will never assign it. gateUnknown: the broker
// could not tell; the caller does not spawn either way.
func (g *groupGate) check(token string, t tier, repo string, runID int) (gateVerdict, string) {
	if parseTargetKind(targetKind) != kindOrg {
		return gateAdmit, ""
	}
	switch t.RegisterAt {
	case registerRepo:
		return gateAdmit, "" // repo runners join no group
	case registerOrg:
	default:
		panic(fmt.Sprintf("unknown register kind %d", t.RegisterAt))
	}
	info, err := g.group(token, t.RunnerGroup)
	if err != nil {
		return gateUnknown, err.Error()
	}
	if !info.Restricted {
		return gateAdmit, ""
	}
	if runID < 1 || !repoNameRe.MatchString(repo) {
		return gateUnknown, fmt.Sprintf("group %q is restricted to workflows and the run is not known", t.RunnerGroup)
	}
	run, err := g.run(token, repo, runID)
	if err != nil {
		return gateUnknown, err.Error()
	}
	refs, err := g.workflowRefs(token, repo, run)
	if err != nil {
		return gateUnknown, err.Error()
	}
	file, _, _ := strings.Cut(run.Path, "@") // the run's path may or may not carry its ref
	own := repo + "/" + file
	unparsed := 0
	for _, entry := range info.Workflows {
		entryPath, entryRef, ok := splitWorkflowEntry(entry)
		if !ok {
			unparsed++
			continue
		}
		if strings.EqualFold(entryPath, own) {
			for _, ref := range refs {
				if refMatches(entryRef, ref) {
					return gateAdmit, ""
				}
			}
		}
		// A job of a reusable workflow is judged by the workflow that holds it.
		for _, rw := range run.ReferencedWorkflows {
			if p, r, ok := splitWorkflowEntry(rw.Path); ok && strings.EqualFold(p, entryPath) && r == entryRef {
				return gateAdmit, ""
			}
		}
	}
	if unparsed > 0 {
		return gateUnknown, fmt.Sprintf("group %q lists %d workflow entr(ies) the broker cannot parse", t.RunnerGroup, unparsed)
	}
	return gateReject, fmt.Sprintf("group %q admits only %d workflow(s); %q at %q (event %s) is not among them",
		t.RunnerGroup, len(info.Workflows), own, refs, run.Event)
}

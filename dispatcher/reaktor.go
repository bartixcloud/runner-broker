package dispatcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	defaultReaktorWorkflow   = "reaktor.yml"
	defaultReaktorRef        = "main"
	defaultReaktorIssueLabel = "reaktor"

	// maxReaktorListLen caps reaktor_autoren and reaktor_branch_praefixe.
	maxReaktorListLen = 20
)

var (
	// botLoginPattern is a GitHub login, optionally with the "[bot]" suffix of an App.
	// It applies to the reaktor's own login and to every allowlisted PR author.
	botLoginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(\[bot\])?$`)
	// branchPrefixPattern is a branch-name prefix such as "dependabot/".
	branchPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
	// issueLabelPattern is a conservative label name for the reaktor channel.
	issueLabelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,49}$`)

	defaultReaktorAutoren        = []string{"dependabot[bot]"}
	defaultReaktorBranchPraefixe = []string{"dependabot/"}
)

// ReaktorConfig is the optional reaktor_* part of the org section: a second
// workflow_dispatch target (the reaktor repo) and the pre-filter deciding which org
// events wake it. nil in OrgConfig means the feature is off.
type ReaktorConfig struct {
	// Repo is "<owner>/<name>", the repo whose workflow is dispatched.
	Repo string
	// Workflow is the bare file name dispatched, Ref the branch it runs on.
	Workflow string
	Ref      string
	// Installation is the installation id of the dispatch App on Repo.
	Installation int
	// BotLogin is the login the reaktor's own App acts as (sender of its own events).
	BotLogin string
	// IssueLabel marks the issues that are the reaktor's human channel.
	IssueLabel string
	// Autoren are the PR authors (bot logins) whose pull requests wake the reaktor.
	Autoren []string
	// BranchPraefixe are the head-branch prefixes of those bots' PRs.
	BranchPraefixe []string
}

// fullName is the lower-cased "<owner>/<name>" RouteOrg compares payloads against.
func (c ReaktorConfig) fullName() string { return strings.ToLower(c.Repo) }

// resolveReaktor validates the reaktor_* wire fields. Any of them without
// reaktor_repo is an error, so a half-written block can never read as "off".
func (w orgWire) resolveReaktor(owner, spiegelRepo string) (*ReaktorConfig, error) {
	if w.ReaktorRepo == nil {
		if w.ReaktorInstallation != nil || w.ReaktorBotLogin != nil || w.ReaktorWorkflow != nil ||
			w.ReaktorRef != nil || w.ReaktorIssueLabel != nil || w.ReaktorAutoren != nil ||
			w.ReaktorBranchPraefixe != nil {
			return nil, errors.New(`"reaktor_repo" is missing but other reaktor_* fields are set`)
		}
		return nil, nil
	}
	var cfg ReaktorConfig
	ownerPart, name, found := strings.Cut(*w.ReaktorRepo, "/")
	if !found || !strings.EqualFold(ownerPart, owner) || !validRepoName(name) || name == "." || name == ".." {
		return nil, fmt.Errorf(`"reaktor_repo" must be <owner>/<repo> with owner %q`, owner)
	}
	if strings.EqualFold(*w.ReaktorRepo, spiegelRepo) {
		return nil, errors.New(`"reaktor_repo" must differ from "spiegel_repo"`)
	}
	cfg.Repo = *w.ReaktorRepo
	if w.ReaktorInstallation == nil || *w.ReaktorInstallation <= 0 {
		return nil, errors.New(`"reaktor_installation" is missing or not a positive integer`)
	}
	cfg.Installation = *w.ReaktorInstallation
	if w.ReaktorBotLogin == nil || !botLoginPattern.MatchString(*w.ReaktorBotLogin) {
		return nil, errors.New(`"reaktor_bot_login" is missing or not a valid login`)
	}
	cfg.BotLogin = *w.ReaktorBotLogin

	var err error
	if cfg.Workflow, err = patternField("reaktor_workflow", w.ReaktorWorkflow, defaultReaktorWorkflow, workflowFilePattern); err != nil {
		return nil, err
	}
	if cfg.Ref, err = patternField("reaktor_ref", w.ReaktorRef, defaultReaktorRef, gitRefPattern); err != nil {
		return nil, err
	}
	if strings.Contains(cfg.Ref, "..") {
		return nil, errors.New(`"reaktor_ref" is not a valid branch name`)
	}
	if cfg.IssueLabel, err = patternField("reaktor_issue_label", w.ReaktorIssueLabel, defaultReaktorIssueLabel, issueLabelPattern); err != nil {
		return nil, err
	}
	if cfg.Autoren, err = listField("reaktor_autoren", w.ReaktorAutoren, defaultReaktorAutoren, botLoginPattern); err != nil {
		return nil, err
	}
	if cfg.BranchPraefixe, err = listField("reaktor_branch_praefixe", w.ReaktorBranchPraefixe, defaultReaktorBranchPraefixe, branchPrefixPattern); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// listField resolves a list-valued field: absent -> a copy of the default, present
// -> every entry must match re. An empty list is an error because it would silence
// the reaktor without saying so.
func listField(key string, v *[]string, fallback []string, re *regexp.Regexp) ([]string, error) {
	if v == nil {
		return append([]string(nil), fallback...), nil
	}
	if len(*v) == 0 || len(*v) > maxReaktorListLen {
		return nil, fmt.Errorf("%q needs between 1 and %d entries", key, maxReaktorListLen)
	}
	for _, entry := range *v {
		if !re.MatchString(entry) {
			return nil, fmt.Errorf("%q has an invalid entry", key)
		}
	}
	return append([]string(nil), *v...), nil
}

// ReaktorArt is the closed set of event kinds the reaktor is woken by; the value is
// the X-GitHub-Event name and the "art" workflow input.
type ReaktorArt string

const (
	ReaktorWorkflowRun  ReaktorArt = "workflow_run"
	ReaktorCheckSuite   ReaktorArt = "check_suite"
	ReaktorPullRequest  ReaktorArt = "pull_request"
	ReaktorIssueComment ReaktorArt = "issue_comment"
	ReaktorIssues       ReaktorArt = "issues"
)

// reaktorArtFor maps an event name to its art; ok is false for every other event.
func reaktorArtFor(event string) (ReaktorArt, bool) {
	switch art := ReaktorArt(event); art {
	case ReaktorWorkflowRun, ReaktorCheckSuite, ReaktorPullRequest, ReaktorIssueComment, ReaktorIssues:
		return art, true
	default:
		return "", false
	}
}

// ReaktorInputs are the workflow_dispatch inputs of reaktor.yml. Exactly these five,
// all strings (GitHub allows at most 10 inputs). There is deliberately no sender: the
// loop protection is decided here, before the dispatch exists.
type ReaktorInputs struct {
	Art ReaktorArt `json:"art"`
	// Repo is the repository name without owner.
	Repo string `json:"repo"`
	// Bezug is the PR/issue number, or the run/suite id for workflow_run/check_suite.
	Bezug string `json:"bezug"`
	// Branch is a reading aid only (PR head branch / head_branch); the reaktor resolves
	// everything through Bezug. Empty for issues, and when the raw value is unusable.
	Branch string `json:"branch,omitempty"`
	// Delivery is the X-GitHub-Delivery id, set by the server, empty when not a UUID.
	Delivery string `json:"delivery,omitempty"`
}

const maxBranchInputLen = 255

var (
	deliveryPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	bezugPattern    = regexp.MustCompile(`^[0-9]{1,19}$`)
)

// branchInput passes a branch through unchanged unless it is overlong, not UTF-8 or
// holds a control character; then it is empty. No other character filter: Dependabot
// branches carry '@', '%' and '+'.
func branchInput(raw string) string {
	if len(raw) > maxBranchInputLen || !utf8.ValidString(raw) {
		return ""
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return raw
}

// sanitized is the last check before an input reaches a workflow dispatch: repo, bezug
// and art are hard errors, branch and delivery are dropped when unusable.
func (in ReaktorInputs) sanitized() (ReaktorInputs, error) {
	if _, ok := reaktorArtFor(string(in.Art)); !ok {
		return ReaktorInputs{}, fmt.Errorf("reaktor input art %q is not known", clip(string(in.Art), logFieldLimit))
	}
	if !validRepoName(in.Repo) || in.Repo == "." || in.Repo == ".." {
		return ReaktorInputs{}, errors.New("reaktor input repo is not a valid repository name")
	}
	if !bezugPattern.MatchString(in.Bezug) {
		return ReaktorInputs{}, errors.New("reaktor input bezug is not a number")
	}
	in.Branch = branchInput(in.Branch)
	if !deliveryPattern.MatchString(in.Delivery) {
		in.Delivery = ""
	}
	return in, nil
}

// reaktorAnlass decides whether a verified org event wakes the reaktor. An empty
// reason means forward; otherwise the reason says why not, for the log. repoFull is
// the lower-cased "<owner>/<name>" from authorize; f.repoName is valid when called.
func reaktorAnlass(event string, body []byte, f orgFields, repoFull string, o OrgConfig) (ReaktorInputs, string) {
	cfg := o.Reaktor
	if cfg == nil {
		return ReaktorInputs{}, "reaktor is not configured"
	}
	art, known := reaktorArtFor(event)
	if !known {
		return ReaktorInputs{}, "event " + clip(orDash(event), logFieldLimit) + " is not forwarded to the reaktor"
	}
	if f.archived {
		return ReaktorInputs{}, "repository is archived"
	}
	repoFull = strings.ToLower(repoFull)
	if repoFull == "" {
		// No full_name in the payload: judge the name under the org's owner, never as "unknown".
		repoFull = strings.ToLower(o.Owner + "/" + f.repoName)
	}
	if _, name, _ := strings.Cut(repoFull, "/"); !strings.EqualFold(name, f.repoName) {
		return ReaktorInputs{}, "repository name and full_name disagree"
	}
	switch art {
	case ReaktorWorkflowRun, ReaktorCheckSuite:
		if repoFull == cfg.fullName() {
			return ReaktorInputs{}, event + " of the reaktor repo never starts the reaktor (loop protection)"
		}
		if repoFull == o.spiegelFullName() {
			return ReaktorInputs{}, event + " of the mirror repo never starts the reaktor (flood protection)"
		}
	case ReaktorPullRequest:
		if repoFull == cfg.fullName() {
			return ReaktorInputs{}, "pull_request of the reaktor repo never starts the reaktor (loop protection)"
		}
	case ReaktorIssueComment, ReaktorIssues:
		// Issues in the reaktor repo count: cases targeting it get their issue there.
	default:
		return ReaktorInputs{}, "event " + clip(orDash(event), logFieldLimit) + " is not forwarded to the reaktor"
	}
	root, ok := decodeObject(body)
	if !ok {
		return ReaktorInputs{}, "payload is not a JSON object"
	}

	in := ReaktorInputs{Art: art, Repo: f.repoName}
	var bezug json.RawMessage
	switch art {
	case ReaktorPullRequest:
		if !mirroredPullRequestAction(f.action) {
			return ReaktorInputs{}, "pull_request action " + clip(orDash(f.action), logFieldLimit) + " does not wake the reaktor"
		}
		pr := objectField(root, "pull_request")
		if !slices.ContainsFunc(cfg.Autoren, func(a string) bool { return strings.EqualFold(a, stringField(objectField(pr, "user"), "login")) }) {
			return ReaktorInputs{}, "pull_request author is not on the reaktor allowlist"
		}
		if why := selfSender(root, cfg); why != "" {
			return ReaktorInputs{}, why
		}
		bezug = pr["number"]
		if positiveID(bezug) == "" {
			bezug = root["number"]
		}
		in.Branch = branchInput(stringField(objectField(pr, "head"), "ref"))
	case ReaktorWorkflowRun, ReaktorCheckSuite:
		if f.action != "completed" {
			return ReaktorInputs{}, event + " action " + clip(orDash(f.action), logFieldLimit) + " is not completed"
		}
		run := objectField(root, event)
		branch := stringField(run, "head_branch")
		botBranch := slices.ContainsFunc(cfg.BranchPraefixe, func(p string) bool { return strings.HasPrefix(branch, p) })
		defaultFailure := f.defaultBranch != "" && branch == f.defaultBranch && failedConclusion(stringField(run, "conclusion"))
		if !botBranch && !defaultFailure {
			return ReaktorInputs{}, event + " is neither on a bot branch nor a failure on the default branch"
		}
		if art == ReaktorCheckSuite {
			slug := stringField(objectField(run, "app"), "slug")
			if slug == "" || strings.EqualFold(slug, "github-actions") {
				return ReaktorInputs{}, "check_suite is not from a non-Actions app (workflow_run covers Actions)"
			}
		}
		bezug = run["id"]
		in.Branch = branchInput(branch)
	case ReaktorIssues, ReaktorIssueComment:
		allowed := f.action == "created"
		if art == ReaktorIssues {
			allowed = f.action == "opened" || f.action == "reopened" || f.action == "closed"
		}
		if !allowed {
			return ReaktorInputs{}, event + " action " + clip(orDash(f.action), logFieldLimit) + " does not wake the reaktor"
		}
		issue := objectField(root, "issue")
		if !hasLabel(issue, cfg.IssueLabel) {
			return ReaktorInputs{}, "issue does not carry the label " + cfg.IssueLabel
		}
		if why := selfSender(root, cfg); why != "" {
			return ReaktorInputs{}, why
		}
		bezug = issue["number"]
	default:
		return ReaktorInputs{}, "event " + clip(orDash(event), logFieldLimit) + " is not forwarded to the reaktor"
	}
	if in.Bezug = positiveID(bezug); in.Bezug == "" {
		return ReaktorInputs{}, event + " carries no usable number or id"
	}
	return in, ""
}

// selfSender is the loop protection for the events that start a new decision: an
// event caused by the reaktor's own App, or one whose sender is unreadable, is dropped.
func selfSender(root map[string]json.RawMessage, cfg *ReaktorConfig) string {
	login := stringField(objectField(root, "sender"), "login")
	switch {
	case login == "":
		return "sender is missing or unreadable"
	case strings.EqualFold(login, cfg.BotLogin):
		return "sender is the reaktor itself (loop protection)"
	default:
		return ""
	}
}

func failedConclusion(c string) bool { return c == "failure" || c == "timed_out" }

// hasLabel reports whether issue.labels holds a label called name (case-insensitive,
// as GitHub treats label names).
func hasLabel(issue map[string]json.RawMessage, name string) bool {
	var labels []json.RawMessage
	if json.Unmarshal(issue["labels"], &labels) != nil {
		return false
	}
	for _, raw := range labels {
		if strings.EqualFold(stringField(mustObject(raw), "name"), name) {
			return true
		}
	}
	return false
}

// positiveID returns the canonical decimal of a JSON integer > 0, else "". Strings
// and fractions do not count: GitHub always sends integers, anything else is bent.
func positiveID(raw json.RawMessage) string {
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != string(raw) {
		return ""
	}
	return string(raw)
}

// objectField decodes m[key] as an object; a missing or wrongly typed field is nil.
func objectField(m map[string]json.RawMessage, key string) map[string]json.RawMessage {
	return mustObject(m[key])
}

func mustObject(raw json.RawMessage) map[string]json.RawMessage {
	obj, _ := decodeObject(raw)
	return obj
}

// stringField reads m[key] as a string; anything else is "".
func stringField(m map[string]json.RawMessage, key string) string {
	s, _ := asString(m[key])
	return s
}

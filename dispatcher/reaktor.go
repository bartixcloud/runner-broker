package dispatcher

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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

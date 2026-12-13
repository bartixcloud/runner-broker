package dispatcher

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// js renders s as a JSON string literal.
func js(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// reaktorTestOrg is the org config of orgTestTable with the reaktor switched on.
func reaktorTestOrg() OrgConfig {
	o := *orgTestTable().Org
	o.Reaktor = &ReaktorConfig{
		Repo: "ekd-akd/reaktor", Workflow: "reaktor.yml", Ref: "main", Installation: 88,
		BotLogin: "akd-reaktor[bot]", IssueLabel: "reaktor",
		Autoren: []string{"dependabot[bot]"}, BranchPraefixe: []string{"dependabot/"},
	}
	return o
}

// rkBody builds a payload for repo `name`; extra is a JSON body fragment without braces.
func rkBody(name string, archived bool, extra string) []byte {
	repo := fmt.Sprintf(`"repository":{"name":%s,"default_branch":"main","archived":%t}`, js(name), archived)
	if extra != "" {
		extra = "," + extra
	}
	return []byte(`{` + repo + extra + `}`)
}

func rkSender(login string) string { return `"sender":{"login":` + js(login) + `}` }

func rkPR(action, author, ref, sender string) string {
	return fmt.Sprintf(`"action":%s,"number":12,"pull_request":{"number":12,"user":{"login":%s},"head":{"ref":%s}},%s`,
		js(action), js(author), js(ref), rkSender(sender))
}

func rkRun(action, branch, conclusion, sender string) string {
	return fmt.Sprintf(`"action":%s,"workflow_run":{"id":5000000001,"head_branch":%s,"conclusion":%s},%s`,
		js(action), js(branch), conclusion, rkSender(sender))
}

func rkSuite(action, branch, conclusion, slug string) string {
	return fmt.Sprintf(`"action":%s,"check_suite":{"id":7000000002,"head_branch":%s,"conclusion":%s,"app":{"slug":%s}},%s`,
		js(action), js(branch), conclusion, js(slug), rkSender("jona"))
}

func rkIssue(action, label, sender string) string {
	return fmt.Sprintf(`"action":%s,"issue":{"number":7,"labels":[{"name":"other"},{"name":%s}]},%s`,
		js(action), js(label), rkSender(sender))
}

func anlass(event, repoFull string, body []byte, o OrgConfig) (ReaktorInputs, string) {
	return reaktorAnlass(event, body, readOrgFields(body), repoFull, o)
}

func wantForward(t *testing.T, name string, got ReaktorInputs, reason string, want ReaktorInputs) {
	t.Helper()
	if reason != "" || got != want {
		t.Errorf("%s: got %+v (%q), want %+v", name, got, reason, want)
	}
}

func wantIgnore(t *testing.T, name string, got ReaktorInputs, reason string) {
	t.Helper()
	if reason == "" {
		t.Errorf("%s: forwarded %+v, want an ignore reason", name, got)
	}
}

func TestReaktorPRFromAnAllowlistedBot(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false,
		rkPR("opened", "dependabot[bot]", "dependabot/pip/ruff-0.8.0", "dependabot[bot]")), o)
	wantForward(t, "opened", got, reason, ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: "dependabot/pip/ruff-0.8.0"})
}

func TestReaktorPRActions(t *testing.T) {
	o := reaktorTestOrg()
	for _, action := range []string{"opened", "closed", "reopened", "synchronize", "ready_for_review", "converted_to_draft"} {
		got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false, rkPR(action, "dependabot[bot]", "dependabot/x", "jona")), o)
		wantForward(t, action, got, reason, ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: "dependabot/x"})
	}
	for _, action := range []string{"labeled", "assigned", "edited", ""} {
		got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false, rkPR(action, "dependabot[bot]", "dependabot/x", "jona")), o)
		wantIgnore(t, "action "+action, got, reason)
	}
	got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false,
		`"number":12,"pull_request":{"user":{"login":"dependabot[bot]"}},`+rkSender("jona")), o)
	wantIgnore(t, "no action", got, reason)
}

func TestReaktorPROnlyFromAllowlistAuthors(t *testing.T) {
	o := reaktorTestOrg()
	pr := func(author string) []byte {
		return rkBody("demo", false, rkPR("opened", author, "dependabot/x", "jona"))
	}
	for _, author := range []string{"jona", "renovate[bot]", ""} {
		got, reason := anlass("pull_request", "ekd-akd/demo", pr(author), o)
		wantIgnore(t, "author "+author, got, reason)
	}
	for name, extra := range map[string]string{
		"user missing":   `"action":"opened","number":12,"pull_request":{"head":{"ref":"x"}},` + rkSender("jona"),
		"user is string": `"action":"opened","number":12,"pull_request":{"user":"dependabot[bot]"},` + rkSender("jona"),
		"login not str":  `"action":"opened","number":12,"pull_request":{"user":{"login":7}},` + rkSender("jona"),
		"no pr object":   `"action":"opened","number":12,` + rkSender("jona"),
	} {
		got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false, extra), o)
		wantIgnore(t, name, got, reason)
	}
	if got, reason := anlass("pull_request", "ekd-akd/demo", pr("Dependabot[bot]"), o); reason != "" {
		t.Errorf("case-insensitive author: %+v %q", got, reason)
	}
	custom := reaktorTestOrg()
	custom.Reaktor.Autoren = []string{"renovate[bot]"}
	if got, reason := anlass("pull_request", "ekd-akd/demo", pr("renovate[bot]"), custom); reason != "" {
		t.Errorf("custom allowlist, renovate: %+v %q", got, reason)
	}
	got, reason := anlass("pull_request", "ekd-akd/demo", pr("dependabot[bot]"), custom)
	wantIgnore(t, "custom allowlist, dependabot", got, reason)
}

func TestReaktorWorkflowRunOnABotBranch(t *testing.T) {
	o := reaktorTestOrg()
	for _, conclusion := range []string{`"success"`, `"failure"`, `"cancelled"`, `null`} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false,
			rkRun("completed", "dependabot/npm_and_yarn/@types/node-22", conclusion, "dependabot[bot]")), o)
		wantForward(t, conclusion, got, reason, ReaktorInputs{
			Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001", Branch: "dependabot/npm_and_yarn/@types/node-22",
		})
	}
	// An open pull_requests array is irrelevant either way.
	body := rkBody("demo", false, `"action":"completed","workflow_run":{"id":5,"head_branch":"dependabot/x","pull_requests":[{"number":3}]},`+rkSender("jona"))
	if got, reason := anlass("workflow_run", "ekd-akd/demo", body, o); reason != "" || got.Bezug != "5" {
		t.Errorf("pull_requests present: %+v %q", got, reason)
	}
}

func TestReaktorWorkflowRunOnTheDefaultBranch(t *testing.T) {
	o := reaktorTestOrg()
	for _, conclusion := range []string{`"failure"`, `"timed_out"`} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", "main", conclusion, "jona")), o)
		wantForward(t, conclusion, got, reason, ReaktorInputs{Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001", Branch: "main"})
	}
	for _, conclusion := range []string{`"success"`, `"cancelled"`, `"skipped"`, `"neutral"`, `null`, `7`} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", "main", conclusion, "jona")), o)
		wantIgnore(t, "main "+conclusion, got, reason)
	}
	noConclusion := rkBody("demo", false, `"action":"completed","workflow_run":{"id":5,"head_branch":"main"},`+rkSender("jona"))
	got, reason := anlass("workflow_run", "ekd-akd/demo", noConclusion, o)
	wantIgnore(t, "main, conclusion absent", got, reason)
}

func TestReaktorWorkflowRunOnAForeignBranchIsDropped(t *testing.T) {
	o := reaktorTestOrg()
	for _, conclusion := range []string{`"failure"`, `"success"`} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", "feature/x", conclusion, "jona")), o)
		wantIgnore(t, "feature/x "+conclusion, got, reason)
	}
	body := rkBody("demo", false, `"action":"completed","workflow_run":{"id":5,"head_branch":"feature/x","conclusion":"failure","pull_requests":[{"number":3}]},`+rkSender("jona"))
	got, reason := anlass("workflow_run", "ekd-akd/demo", body, o)
	wantIgnore(t, "feature/x with pull_requests", got, reason)
}

func TestReaktorBranchPrefixesAreConfigurable(t *testing.T) {
	o := reaktorTestOrg()
	o.Reaktor.BranchPraefixe = []string{"renovate/"}
	run := func(branch string) (ReaktorInputs, string) {
		return anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", branch, `"success"`, "jona")), o)
	}
	if got, reason := run("renovate/x"); reason != "" {
		t.Errorf("renovate/x: %+v %q", got, reason)
	}
	for _, branch := range []string{"dependabot/x", "Renovate/x"} {
		got, reason := run(branch)
		wantIgnore(t, branch, got, reason)
	}
	got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", "Dependabot/x", `"success"`, "jona")), reaktorTestOrg())
	wantIgnore(t, "prefix match is case-sensitive", got, reason)
}

func TestReaktorWorkflowRunOtherActions(t *testing.T) {
	o := reaktorTestOrg()
	for _, action := range []string{"requested", "in_progress", ""} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun(action, "dependabot/x", `"failure"`, "jona")), o)
		wantIgnore(t, "action "+action, got, reason)
	}
}

func TestReaktorCheckSuiteOnlyFromNonActionsApps(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, rkSuite("completed", "dependabot/x", `"success"`, "circleci-checks")), o)
	wantForward(t, "circleci", got, reason, ReaktorInputs{Art: ReaktorCheckSuite, Repo: "demo", Bezug: "7000000002", Branch: "dependabot/x"})
	for _, slug := range []string{"github-actions", "GitHub-Actions"} {
		got, reason := anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, rkSuite("completed", "dependabot/x", `"success"`, slug)), o)
		wantIgnore(t, slug, got, reason)
	}
	for name, suite := range map[string]string{
		"app missing":  `{"id":9,"head_branch":"dependabot/x","conclusion":"success"}`,
		"slug missing": `{"id":9,"head_branch":"dependabot/x","conclusion":"success","app":{}}`,
		"app a string": `{"id":9,"head_branch":"dependabot/x","conclusion":"success","app":"circleci-checks"}`,
	} {
		got, reason := anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, `"action":"completed","check_suite":`+suite+`,`+rkSender("jona")), o)
		wantIgnore(t, name, got, reason)
	}
}

func TestReaktorCheckSuiteOnTheDefaultBranch(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, rkSuite("completed", "main", `"failure"`, "circleci-checks")), o)
	wantForward(t, "failure", got, reason, ReaktorInputs{Art: ReaktorCheckSuite, Repo: "demo", Bezug: "7000000002", Branch: "main"})
	got, reason = anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, rkSuite("completed", "main", `"success"`, "circleci-checks")), o)
	wantIgnore(t, "success", got, reason)
	got, reason = anlass("check_suite", "ekd-akd/demo", rkBody("demo", false, rkSuite("requested", "main", `"failure"`, "circleci-checks")), o)
	wantIgnore(t, "requested", got, reason)
}

func TestReaktorIssuesOnlyWithTheLabelAndFromHumans(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("issues", "ekd-akd/demo", rkBody("demo", false, rkIssue("opened", "reaktor", "jona")), o)
	wantForward(t, "opened", got, reason, ReaktorInputs{Art: ReaktorIssues, Repo: "demo", Bezug: "7"})
	for _, action := range []string{"reopened", "closed"} {
		if got, reason := anlass("issues", "ekd-akd/demo", rkBody("demo", false, rkIssue(action, "reaktor", "jona")), o); reason != "" {
			t.Errorf("%s: %+v %q", action, got, reason)
		}
	}
	for _, action := range []string{"labeled", "edited", "assigned"} {
		got, reason := anlass("issues", "ekd-akd/demo", rkBody("demo", false, rkIssue(action, "reaktor", "jona")), o)
		wantIgnore(t, action, got, reason)
	}
	got, reason = anlass("issues", "ekd-akd/demo", rkBody("demo", false, rkIssue("opened", "bug", "jona")), o)
	wantIgnore(t, "other label", got, reason)
	got, reason = anlass("issues", "ekd-akd/demo", rkBody("demo", false, `"action":"opened","issue":{"number":7,"labels":[]},`+rkSender("jona")), o)
	wantIgnore(t, "no labels", got, reason)
	got, reason = anlass("issues", "ekd-akd/demo", rkBody("demo", false, `"action":"opened","issue":{"number":7},`+rkSender("jona")), o)
	wantIgnore(t, "labels absent", got, reason)
	got, reason = anlass("issues", "ekd-akd/demo", rkBody("demo", false, `"action":"opened","issue":{"number":7,"labels":{"name":"reaktor"}},`+rkSender("jona")), o)
	wantIgnore(t, "labels is an object", got, reason)
}

func TestReaktorIssueComment(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("issue_comment", "ekd-akd/demo", rkBody("demo", false, rkIssue("created", "reaktor", "jona")), o)
	wantForward(t, "created", got, reason, ReaktorInputs{Art: ReaktorIssueComment, Repo: "demo", Bezug: "7"})
	for _, action := range []string{"edited", "deleted"} {
		got, reason := anlass("issue_comment", "ekd-akd/demo", rkBody("demo", false, rkIssue(action, "reaktor", "jona")), o)
		wantIgnore(t, action, got, reason)
	}
	got, reason = anlass("issue_comment", "ekd-akd/demo", rkBody("demo", false, rkIssue("created", "bug", "jona")), o)
	wantIgnore(t, "no label", got, reason)
}

// The reaktor acts as its own App: its own comments, issues and PR changes must never
// wake it again, but results on its own pushes close the case.
func TestReaktorOwnSenderStartsNothing(t *testing.T) {
	o := reaktorTestOrg()
	for _, self := range []string{"akd-reaktor[bot]", "AKD-Reaktor[bot]"} {
		for event, extra := range map[string]string{
			"pull_request":  rkPR("opened", "dependabot[bot]", "dependabot/x", self),
			"issues":        rkIssue("opened", "reaktor", self),
			"issue_comment": rkIssue("created", "reaktor", self),
		} {
			got, reason := anlass(event, "ekd-akd/demo", rkBody("demo", false, extra), o)
			wantIgnore(t, event+" by "+self, got, reason)
		}
	}
	for event, extra := range map[string]string{
		"pull_request":  rkPR("opened", "dependabot[bot]", "dependabot/x", "jona"),
		"issues":        rkIssue("opened", "reaktor", "jona"),
		"issue_comment": rkIssue("created", "reaktor", "jona"),
	} {
		if got, reason := anlass(event, "ekd-akd/demo", rkBody("demo", false, extra), o); reason != "" {
			t.Errorf("%s by a human: %+v %q", event, got, reason)
		}
	}
}

func TestReaktorOwnSenderOnCheckResultsStillCounts(t *testing.T) {
	o := reaktorTestOrg()
	got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", "dependabot/x", `"success"`, "akd-reaktor[bot]")), o)
	wantForward(t, "workflow_run", got, reason, ReaktorInputs{Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001", Branch: "dependabot/x"})
	body := rkBody("demo", false, `"action":"completed","check_suite":{"id":9,"head_branch":"dependabot/x","app":{"slug":"circleci-checks"}},`+rkSender("akd-reaktor[bot]"))
	got, reason = anlass("check_suite", "ekd-akd/demo", body, o)
	wantForward(t, "check_suite", got, reason, ReaktorInputs{Art: ReaktorCheckSuite, Repo: "demo", Bezug: "9", Branch: "dependabot/x"})
}

func TestReaktorSenderMissingOrUnreadable(t *testing.T) {
	o := reaktorTestOrg()
	for name, sender := range map[string]string{"missing": "", "string": `"sender":"jona"`, "empty object": `"sender":{}`, "login number": `"sender":{"login":3}`} {
		for event, extra := range map[string]string{
			"pull_request":  `"action":"opened","number":12,"pull_request":{"user":{"login":"dependabot[bot]"},"head":{"ref":"dependabot/x"}}`,
			"issues":        `"action":"opened","issue":{"number":7,"labels":[{"name":"reaktor"}]}`,
			"issue_comment": `"action":"created","issue":{"number":7,"labels":[{"name":"reaktor"}]}`,
		} {
			if sender != "" {
				extra += "," + sender
			}
			got, reason := anlass(event, "ekd-akd/demo", rkBody("demo", false, extra), o)
			wantIgnore(t, event+" sender "+name, got, reason)
		}
		run := `"action":"completed","workflow_run":{"id":5,"head_branch":"dependabot/x"}`
		if sender != "" {
			run += "," + sender
		}
		if got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, run), o); reason != "" {
			t.Errorf("workflow_run sender %s: %+v %q", name, got, reason)
		}
	}
}

func TestReaktorInputsHaveExactlyTheFiveFields(t *testing.T) {
	full := ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: "dependabot/x", Delivery: "2f1c0f4e-9d5a-4a6e-8a53-0e1f9b2f6c11"}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]string
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 5 {
		t.Fatalf("keys = %v", keys)
	}
	for _, k := range []string{"art", "repo", "bezug", "branch", "delivery"} {
		if keys[k] == "" {
			t.Errorf("key %q missing in %s", k, raw)
		}
	}
	if strings.Contains(string(raw), "sender") {
		t.Errorf("inputs carry the sender: %s", raw)
	}
	raw, _ = json.Marshal(ReaktorInputs{Art: ReaktorIssues, Repo: "demo", Bezug: "7"})
	if string(raw) != `{"art":"issues","repo":"demo","bezug":"7"}` {
		t.Errorf("empty branch and delivery must drop out: %s", raw)
	}
}

func TestReaktorRepoNeverStartsTheReaktorItself(t *testing.T) {
	o := reaktorTestOrg()
	for _, full := range []string{"ekd-akd/reaktor", "EKD-AKD/Reaktor"} {
		name := full[strings.Index(full, "/")+1:]
		loop := map[string]string{
			"workflow_run": rkRun("completed", "main", `"failure"`, "jona"),
			"check_suite":  rkSuite("completed", "main", `"failure"`, "circleci-checks"),
			"pull_request": rkPR("opened", "dependabot[bot]", "dependabot/x", "jona"),
		}
		for event, extra := range loop {
			got, reason := anlass(event, strings.ToLower(full), rkBody(name, false, extra), o)
			wantIgnore(t, event+" in "+full, got, reason)
		}
		for event, extra := range map[string]string{
			"issues":        rkIssue("opened", "reaktor", "jona"),
			"issue_comment": rkIssue("created", "reaktor", "jona"),
		} {
			if got, reason := anlass(event, strings.ToLower(full), rkBody(name, false, extra), o); reason != "" {
				t.Errorf("%s in %s: %+v %q", event, full, got, reason)
			}
		}
	}
}

func TestReaktorMirrorRepoRunsDoNotStartTheReaktor(t *testing.T) {
	o := reaktorTestOrg()
	for event, extra := range map[string]string{
		"workflow_run": rkRun("completed", "main", `"failure"`, "jona"),
		"check_suite":  rkSuite("completed", "main", `"failure"`, "circleci-checks"),
	} {
		got, reason := anlass(event, "ekd-akd/spiegel", rkBody("spiegel", false, extra), o)
		wantIgnore(t, event+" in spiegel", got, reason)
	}
	got, reason := anlass("pull_request", "ekd-akd/spiegel", rkBody("spiegel", false, rkPR("opened", "dependabot[bot]", "dependabot/x", "jona")), o)
	wantForward(t, "pull_request in spiegel", got, reason, ReaktorInputs{Art: ReaktorPullRequest, Repo: "spiegel", Bezug: "12", Branch: "dependabot/x"})
}

func TestReaktorArchivedRepoIsSkipped(t *testing.T) {
	o := reaktorTestOrg()
	for event, extra := range map[string]string{
		"pull_request":  rkPR("opened", "dependabot[bot]", "dependabot/x", "jona"),
		"workflow_run":  rkRun("completed", "dependabot/x", `"success"`, "jona"),
		"check_suite":   rkSuite("completed", "dependabot/x", `"success"`, "circleci-checks"),
		"issues":        rkIssue("opened", "reaktor", "jona"),
		"issue_comment": rkIssue("created", "reaktor", "jona"),
	} {
		got, reason := anlass(event, "ekd-akd/demo", rkBody("demo", true, extra), o)
		wantIgnore(t, event+" archived", got, reason)
	}
}

func TestReaktorUnknownEventAndSwitchedOff(t *testing.T) {
	o := reaktorTestOrg()
	for _, event := range []string{"push", "release", "repository", "star", ""} {
		got, reason := anlass(event, "ekd-akd/demo", rkBody("demo", false, `"action":"created"`), o)
		wantIgnore(t, "event "+event, got, reason)
	}
	off := reaktorTestOrg()
	off.Reaktor = nil
	got, reason := anlass("pull_request", "ekd-akd/demo", rkBody("demo", false, rkPR("opened", "dependabot[bot]", "dependabot/x", "jona")), off)
	wantIgnore(t, "reaktor off", got, reason)
}

// Nothing here may panic, and nothing may be forwarded without a usable bezug.
func TestReaktorBentPayloadsNeverPanicOrForwardWithoutABezug(t *testing.T) {
	o := reaktorTestOrg()
	snd := rkSender("jona")
	cases := map[string]struct{ event, extra string }{
		"pr number is a string":    {"pull_request", `"action":"opened","number":"12","pull_request":{"number":"12","user":{"login":"dependabot[bot]"}},` + snd},
		"pr number missing":        {"pull_request", `"action":"opened","pull_request":{"user":{"login":"dependabot[bot]"}},` + snd},
		"pr number zero":           {"pull_request", `"action":"opened","number":0,"pull_request":{"user":{"login":"dependabot[bot]"}},` + snd},
		"pr number negative":       {"pull_request", `"action":"opened","number":-3,"pull_request":{"user":{"login":"dependabot[bot]"}},` + snd},
		"pr number float":          {"pull_request", `"action":"opened","number":1.5,"pull_request":{"user":{"login":"dependabot[bot]"}},` + snd},
		"pull_request is a string": {"pull_request", `"action":"opened","number":12,"pull_request":"x",` + snd},
		"run id missing":           {"workflow_run", `"action":"completed","workflow_run":{"head_branch":"dependabot/x"},` + snd},
		"run id is a string":       {"workflow_run", `"action":"completed","workflow_run":{"id":"5","head_branch":"dependabot/x"},` + snd},
		"workflow_run missing":     {"workflow_run", `"action":"completed",` + snd},
		"workflow_run is an array": {"workflow_run", `"action":"completed","workflow_run":[],` + snd},
		"pull_requests an object":  {"workflow_run", `"action":"completed","workflow_run":{"id":5,"head_branch":"x","pull_requests":{}},` + snd},
		"head_branch not a string": {"workflow_run", `"action":"completed","workflow_run":{"id":5,"head_branch":4},` + snd},
		"suite id missing":         {"check_suite", `"action":"completed","check_suite":{"head_branch":"dependabot/x","app":{"slug":"x"}},` + snd},
		"suite app is a string":    {"check_suite", `"action":"completed","check_suite":{"id":5,"head_branch":"dependabot/x","app":"x"},` + snd},
		"issue missing":            {"issues", `"action":"opened",` + snd},
		"issue number missing":     {"issues", `"action":"opened","issue":{"labels":[{"name":"reaktor"}]},` + snd},
		"issue is a string":        {"issue_comment", `"action":"created","issue":"x",` + snd},
		"label entry is a string":  {"issues", `"action":"opened","issue":{"number":7,"labels":["reaktor"]},` + snd},
		"label name is a number":   {"issues", `"action":"opened","issue":{"number":7,"labels":[{"name":1}]},` + snd},
		"default_branch missing":   {"workflow_run", `"action":"completed","workflow_run":{"id":5,"head_branch":"main","conclusion":"failure"},` + snd},
		"conclusion is an object":  {"workflow_run", `"action":"completed","workflow_run":{"id":5,"head_branch":"main","conclusion":{}},` + snd},
	}
	for name, tc := range cases {
		body := rkBody("demo", false, tc.extra)
		if name == "default_branch missing" {
			body = []byte(`{"repository":{"name":"demo"},` + tc.extra + `}`)
		}
		got, reason := anlass(tc.event, "ekd-akd/demo", body, o)
		if reason == "" {
			t.Errorf("%s: forwarded %+v", name, got)
		}
	}
	// A PR without head still goes through, with an empty branch: bezug carries it.
	body := rkBody("demo", false, `"action":"opened","number":12,"pull_request":{"user":{"login":"dependabot[bot]"}},`+snd)
	got, reason := anlass("pull_request", "ekd-akd/demo", body, o)
	wantForward(t, "pr without head", got, reason, ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12"})
	// The payload itself being unusable.
	for _, raw := range []string{``, `null`, `[]`, `"x"`, `{`} {
		got, reason := reaktorAnlass("pull_request", []byte(raw), readOrgFields([]byte(raw)), "ekd-akd/demo", o)
		wantIgnore(t, "body "+raw, got, reason)
	}
}

func TestReaktorBranchOnlyLengthAndControlCharactersMatter(t *testing.T) {
	o := reaktorTestOrg()
	keep := []string{
		"dependabot/npm_and_yarn/@types/node-22",
		"dependabot/npm_and_yarn/%40types/node-22",
		"dependabot/a+b",
		"dependabot/with space",
		"dependabot/ümlaut",
	}
	for _, branch := range keep {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", branch, `"success"`, "jona")), o)
		wantForward(t, branch, got, reason, ReaktorInputs{Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001", Branch: branch})
		got, reason = anlass("pull_request", "ekd-akd/demo", rkBody("demo", false, rkPR("opened", "dependabot[bot]", branch, "jona")), o)
		wantForward(t, "pr "+branch, got, reason, ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: branch})
	}
	for name, branch := range map[string]string{
		"300 characters": "dependabot/" + strings.Repeat("a", 300),
		"newline":        "dependabot/a\nb",
		"nul":            "dependabot/a\x00b",
		"del":            "dependabot/a\x7fb",
		"tab":            "dependabot/a\tb",
	} {
		got, reason := anlass("workflow_run", "ekd-akd/demo", rkBody("demo", false, rkRun("completed", branch, `"success"`, "jona")), o)
		wantForward(t, name, got, reason, ReaktorInputs{Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001"})
	}
}

func TestBranchInput(t *testing.T) {
	ok255 := strings.Repeat("a", 255)
	cases := []struct{ name, in, want string }{
		{"plain", "dependabot/pip/x", "dependabot/pip/x"},
		{"at sign", "dependabot/npm_and_yarn/@types/node-22", "dependabot/npm_and_yarn/@types/node-22"},
		{"255 bytes", ok255, ok255},
		{"256 bytes", ok255 + "a", ""},
		{"newline", "a\nb", ""},
		{"nul", "a\x00b", ""},
		{"del", "a\x7fb", ""},
		{"invalid utf-8", "a\xffb", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		if got := branchInput(tc.in); got != tc.want {
			t.Errorf("%s: branchInput(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestReaktorSanitizedDeliveryAndBranch(t *testing.T) {
	const uuid = "2f1c0f4e-9d5a-4a6e-8a53-0e1f9b2f6c11"
	good := ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: "dependabot/@types/x%40", Delivery: uuid}
	got, err := good.sanitized()
	if err != nil || got != good {
		t.Errorf("good: %+v, %v", got, err)
	}
	soft := good
	soft.Delivery = "x"
	soft.Branch = "a\nb"
	got, err = soft.sanitized()
	if err != nil || got.Delivery != "" || got.Branch != "" || got.Repo != "demo" {
		t.Errorf("soft: %+v, %v", got, err)
	}
	long := good
	long.Branch = strings.Repeat("a", 256)
	if got, err := long.sanitized(); err != nil || got.Branch != "" {
		t.Errorf("long branch: %+v, %v", got, err)
	}
	for name, mutate := range map[string]func(*ReaktorInputs){
		"repo traversal":  func(in *ReaktorInputs) { in.Repo = "../x" },
		"repo empty":      func(in *ReaktorInputs) { in.Repo = "" },
		"bezug letters":   func(in *ReaktorInputs) { in.Bezug = "12a" },
		"bezug empty":     func(in *ReaktorInputs) { in.Bezug = "" },
		"bezug 20 digits": func(in *ReaktorInputs) { in.Bezug = strings.Repeat("1", 20) },
		"art unknown":     func(in *ReaktorInputs) { in.Art = "push" },
		"art empty":       func(in *ReaktorInputs) { in.Art = "" },
	} {
		in := good
		mutate(&in)
		if _, err := in.sanitized(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestReaktorSamplePayloadsFromTestdata(t *testing.T) {
	o := reaktorTestOrg()
	cases := []struct {
		file, event string
		want        ReaktorInputs
	}{
		{"pull_request_opened_dependabot.json", "pull_request", ReaktorInputs{Art: ReaktorPullRequest, Repo: "demo", Bezug: "12", Branch: "dependabot/npm_and_yarn/@types/node-22"}},
		{"workflow_run_completed_dependabot.json", "workflow_run", ReaktorInputs{Art: ReaktorWorkflowRun, Repo: "demo", Bezug: "5000000001", Branch: "dependabot/pip/ruff-0.8.0"}},
		{"check_suite_completed_default_failure.json", "check_suite", ReaktorInputs{Art: ReaktorCheckSuite, Repo: "demo", Bezug: "7000000002", Branch: "main"}},
		{"issues_opened_label.json", "issues", ReaktorInputs{Art: ReaktorIssues, Repo: "demo", Bezug: "7"}},
		{"issue_comment_created_fix.json", "issue_comment", ReaktorInputs{Art: ReaktorIssueComment, Repo: "demo", Bezug: "7"}},
	}
	for _, tc := range cases {
		body, err := os.ReadFile(filepath.Join("testdata", "reaktor", tc.file))
		if err != nil {
			t.Fatal(err)
		}
		got, reason := anlass(tc.event, "ekd-akd/demo", body, o)
		wantForward(t, tc.file, got, reason, tc.want)
	}
}

// The loop protection compares repository names; a payload whose full_name is missing
// or disagrees with repository.name must not slip past it.
func TestReaktorRepoIdentityFailsClosed(t *testing.T) {
	o := reaktorTestOrg()
	loop := rkRun("completed", "main", `"failure"`, "jona")
	// No full_name at all (authorize hands over ""): the name is judged under the org's owner.
	got, reason := anlass("workflow_run", "", rkBody("reaktor", false, loop), o)
	wantIgnore(t, "reaktor repo without full_name", got, reason)
	got, reason = anlass("workflow_run", "", rkBody("spiegel", false, loop), o)
	wantIgnore(t, "mirror repo without full_name", got, reason)
	if got, reason := anlass("workflow_run", "", rkBody("demo", false, loop), o); reason != "" {
		t.Errorf("an ordinary repo without full_name: %+v %q", got, reason)
	}
	// full_name and name disagree.
	got, reason = anlass("workflow_run", "ekd-akd/demo", rkBody("reaktor", false, loop), o)
	wantIgnore(t, "full_name demo, name reaktor", got, reason)
	got, reason = anlass("workflow_run", "ekd-akd/reaktor", rkBody("demo", false, loop), o)
	wantIgnore(t, "full_name reaktor, name demo", got, reason)
}

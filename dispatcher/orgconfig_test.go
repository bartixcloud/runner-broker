package dispatcher

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const orgMinimal = `{"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77}`

func orgTableText(org string) string {
	return `{"installations":{"5":{"owner":"ekd-akd","tenant":null}},"pokes":{},"org":` + org + `}`
}

func TestOrgSectionAbsentOrNullMeansOrgModeOff(t *testing.T) {
	for _, text := range []string{
		`{"installations":{},"pokes":{}}`,
		`{"installations":{},"pokes":{},"org":null}`,
	} {
		tbl, err := loadTableText(t, text)
		if err != nil || tbl.Org != nil {
			t.Errorf("%s: org = %+v, err = %v, want nil and no error", text, tbl.Org, err)
		}
	}
}

func TestOrgMinimalSectionGetsTheDocumentedDefaults(t *testing.T) {
	tbl, err := loadTableText(t, orgTableText(orgMinimal))
	if err != nil {
		t.Fatalf("LoadTable: %v", err)
	}
	want := OrgConfig{
		Owner: "ekd-akd", SpiegelRepo: "ekd-akd/spiegel", SpiegelWorkflow: "fakten.yml",
		SpiegelOrgWorkflow: "org.yml", SpiegelRef: "main", SpiegelInstallation: 77,
		SicherungDir: "/usr/local/lib/sicherung", SicherungWurzel: "/srv/sicherung",
		BefundDatei:      "/var/lib/sicherung/befunde.jsonl",
		Schwellen:        Schwellen{GeloeschteDateien: 50, GeloeschteZeilen: 5000},
		SicherungTimeout: 10 * time.Minute, ResticTimeout: 6 * time.Hour,
	}
	if tbl.Org == nil || *tbl.Org != want {
		t.Errorf("org = %+v, want %+v", tbl.Org, want)
	}
}

func TestOrgSectionOverrides(t *testing.T) {
	tbl, err := loadTableText(t, orgTableText(`{"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77,
	  "spiegel_workflow":"f.yaml","spiegel_org_workflow":"o.yml","spiegel_ref":"release/1",
	  "sicherung_dir":"/opt/s","sicherung_wurzel":"/data/s","befund_datei":"/data/b.jsonl",
	  "schwellen":{"geloeschte_dateien":3,"geloeschte_zeilen":0},"sicherung_timeout":"90s","restic_timeout":"2h"}`))
	if err != nil {
		t.Fatalf("LoadTable: %v", err)
	}
	o := tbl.Org
	if o.SpiegelWorkflow != "f.yaml" || o.SpiegelOrgWorkflow != "o.yml" || o.SpiegelRef != "release/1" ||
		o.SicherungDir != "/opt/s" || o.SicherungWurzel != "/data/s" || o.BefundDatei != "/data/b.jsonl" ||
		o.Schwellen != (Schwellen{3, 0}) || o.SicherungTimeout != 90*time.Second || o.ResticTimeout != 2*time.Hour {
		t.Errorf("org = %+v", o)
	}
}

// Every one of these is a config error that must stop the start, not become a zero
// value or a default.
func TestOrgSectionRejectsBadValues(t *testing.T) {
	const base = `"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77`
	cases := map[string]struct{ org, wantErr string }{
		"not an object":          {`[]`, "org"},
		"missing owner":          {`{"spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77}`, "owner"},
		"empty owner":            {`{"owner":"","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77}`, "owner"},
		"bad owner":              {`{"owner":"-x","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77}`, "owner"},
		"missing spiegel_repo":   {`{"owner":"ekd-akd","spiegel_installation":77}`, "spiegel_repo"},
		"spiegel_repo no slash":  {`{"owner":"ekd-akd","spiegel_repo":"spiegel","spiegel_installation":77}`, "spiegel_repo"},
		"spiegel_repo traversal": {`{"owner":"ekd-akd","spiegel_repo":"ekd-akd/..","spiegel_installation":77}`, "spiegel_repo"},
		"spiegel_repo foreign":   {`{"owner":"ekd-akd","spiegel_repo":"other/spiegel","spiegel_installation":77}`, "spiegel_repo"},
		"missing installation":   {`{"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel"}`, "spiegel_installation"},
		"zero installation":      {`{"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":0}`, "spiegel_installation"},
		"string installation":    {`{"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":"77"}`, "spiegel_installation"},
		"unknown key":            {`{` + base + `,"spiegle_ref":"x"}`, "spiegle_ref"},
		"empty workflow":         {`{` + base + `,"spiegel_workflow":""}`, "spiegel_workflow"},
		"workflow with slash":    {`{` + base + `,"spiegel_workflow":"a/b.yml"}`, "spiegel_workflow"},
		"workflow not yaml":      {`{` + base + `,"spiegel_org_workflow":"org.sh"}`, "spiegel_org_workflow"},
		"ref with space":         {`{` + base + `,"spiegel_ref":"a b"}`, "spiegel_ref"},
		"ref dash first":         {`{` + base + `,"spiegel_ref":"-x"}`, "spiegel_ref"},
		"relative dir":           {`{` + base + `,"sicherung_dir":"lib"}`, "sicherung_dir"},
		"relative wurzel":        {`{` + base + `,"sicherung_wurzel":"srv"}`, "sicherung_wurzel"},
		"relative befund":        {`{` + base + `,"befund_datei":"b.jsonl"}`, "befund_datei"},
		"negative schwelle":      {`{` + base + `,"schwellen":{"geloeschte_dateien":-1,"geloeschte_zeilen":5}}`, "schwellen"},
		"half schwellen":         {`{` + base + `,"schwellen":{"geloeschte_dateien":1}}`, "geloeschte_zeilen"},
		"unparsable timeout":     {`{` + base + `,"sicherung_timeout":"soon"}`, "sicherung_timeout"},
		"zero timeout":           {`{` + base + `,"restic_timeout":"0s"}`, "restic_timeout"},
		"numeric timeout":        {`{` + base + `,"restic_timeout":3600}`, "restic_timeout"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadTableText(t, orgTableText(tc.org))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one naming %q", err, tc.wantErr)
			}
		})
	}
}

func TestOrgOwnerNeedsAnInstallation(t *testing.T) {
	text := `{"installations":{"5":{"owner":"someone","tenant":null}},"pokes":{},"org":` + orgMinimal + `}`
	_, err := loadTableText(t, text)
	if err == nil || !strings.Contains(err.Error(), "no installation") {
		t.Errorf("err = %v, want one saying the owner has no installation", err)
	}
}

func TestOrgOwnerMatchesInstallationsCaseInsensitively(t *testing.T) {
	text := `{"installations":{"5":{"owner":"EKD-AKD","tenant":null}},"pokes":{},"org":` + orgMinimal + `}`
	if _, err := loadTableText(t, text); err != nil {
		t.Errorf("err = %v", err)
	}
}

func TestSpiegelNameIsTheLowerCasedRepoPart(t *testing.T) {
	o := OrgConfig{SpiegelRepo: "ekd-akd/Spiegel"}
	if got := o.spiegelFullName(); got != "ekd-akd/spiegel" {
		t.Errorf("spiegelFullName = %q", got)
	}
}

const orgReaktorBase = `"owner":"ekd-akd","spiegel_repo":"ekd-akd/spiegel","spiegel_installation":77`

// orgWithReaktor is the org section with the reaktor_* fragment merged in.
func orgWithReaktor(fragment string) string {
	return `{` + orgReaktorBase + `,` + fragment + `}`
}

const reaktorMinimal = `"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":88,"reaktor_bot_login":"akd-reaktor[bot]"`

func TestOrgReaktorAbsentMeansOff(t *testing.T) {
	for name, org := range map[string]string{
		"absent": orgMinimal,
		"null":   orgWithReaktor(`"reaktor_repo":null`),
	} {
		tbl, err := loadTableText(t, orgTableText(org))
		if err != nil || tbl.Org == nil || tbl.Org.Reaktor != nil {
			t.Errorf("%s: reaktor = %+v, err = %v, want nil and no error", name, tbl.Org, err)
		}
	}
}

func TestOrgReaktorMinimalGetsDefaults(t *testing.T) {
	tbl, err := loadTableText(t, orgTableText(orgWithReaktor(reaktorMinimal)))
	if err != nil {
		t.Fatalf("LoadTable: %v", err)
	}
	r := tbl.Org.Reaktor
	if r == nil {
		t.Fatal("Reaktor is nil")
	}
	if r.Repo != "ekd-akd/reaktor" || r.Installation != 88 || r.BotLogin != "akd-reaktor[bot]" ||
		r.Workflow != "reaktor.yml" || r.Ref != "main" || r.IssueLabel != "reaktor" ||
		!slices.Equal(r.Autoren, []string{"dependabot[bot]"}) || !slices.Equal(r.BranchPraefixe, []string{"dependabot/"}) {
		t.Errorf("reaktor = %+v", r)
	}
	if got := r.fullName(); got != "ekd-akd/reaktor" {
		t.Errorf("fullName = %q", got)
	}
}

func TestOrgReaktorFullNameIsLowerCased(t *testing.T) {
	if got := (ReaktorConfig{Repo: "EKD-AKD/Reaktor"}).fullName(); got != "ekd-akd/reaktor" {
		t.Errorf("fullName = %q", got)
	}
}

func TestOrgReaktorAcceptsOverridesAllowlistAndPrefixes(t *testing.T) {
	tbl, err := loadTableText(t, orgTableText(orgWithReaktor(reaktorMinimal+
		`,"reaktor_workflow":"r.yaml","reaktor_ref":"release/1","reaktor_issue_label":"auto fix",`+
		`"reaktor_autoren":["dependabot[bot]","renovate[bot]"],"reaktor_branch_praefixe":["dependabot/","renovate/"]`)))
	if err != nil {
		t.Fatalf("LoadTable: %v", err)
	}
	r := tbl.Org.Reaktor
	if r.Workflow != "r.yaml" || r.Ref != "release/1" || r.IssueLabel != "auto fix" ||
		!slices.Equal(r.Autoren, []string{"dependabot[bot]", "renovate[bot]"}) ||
		!slices.Equal(r.BranchPraefixe, []string{"dependabot/", "renovate/"}) {
		t.Errorf("reaktor = %+v", r)
	}
}

func TestOrgReaktorRejectsBadValues(t *testing.T) {
	many := `"a"` + strings.Repeat(`,"a"`, 20) // 21 entries
	cases := map[string]struct{ fragment, wantErr string }{
		"foreign owner":             {`"reaktor_repo":"other/reaktor","reaktor_installation":88,"reaktor_bot_login":"b[bot]"`, "reaktor_repo"},
		"no slash":                  {`"reaktor_repo":"reaktor","reaktor_installation":88,"reaktor_bot_login":"b[bot]"`, "reaktor_repo"},
		"traversal":                 {`"reaktor_repo":"ekd-akd/..","reaktor_installation":88,"reaktor_bot_login":"b[bot]"`, "reaktor_repo"},
		"same as spiegel":           {`"reaktor_repo":"EKD-AKD/Spiegel","reaktor_installation":88,"reaktor_bot_login":"b[bot]"`, "reaktor_repo"},
		"missing installation":      {`"reaktor_repo":"ekd-akd/reaktor","reaktor_bot_login":"b[bot]"`, "reaktor_installation"},
		"zero installation":         {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":0,"reaktor_bot_login":"b[bot]"`, "reaktor_installation"},
		"negative installation":     {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":-4,"reaktor_bot_login":"b[bot]"`, "reaktor_installation"},
		"missing bot login":         {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":88`, "reaktor_bot_login"},
		"bot login with space":      {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":88,"reaktor_bot_login":"a b"`, "reaktor_bot_login"},
		"bot login dash first":      {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":88,"reaktor_bot_login":"-x"`, "reaktor_bot_login"},
		"workflow with path":        {reaktorMinimal + `,"reaktor_workflow":"../x.yml"`, "reaktor_workflow"},
		"ref with dots":             {reaktorMinimal + `,"reaktor_ref":"a..b"`, "reaktor_ref"},
		"ref with space":            {reaktorMinimal + `,"reaktor_ref":"a b"`, "reaktor_ref"},
		"empty label":               {reaktorMinimal + `,"reaktor_issue_label":""`, "reaktor_issue_label"},
		"label with newline":        {reaktorMinimal + `,"reaktor_issue_label":"a\nb"`, "reaktor_issue_label"},
		"empty autoren":             {reaktorMinimal + `,"reaktor_autoren":[]`, "reaktor_autoren"},
		"autor with space":          {reaktorMinimal + `,"reaktor_autoren":["a b"]`, "reaktor_autoren"},
		"too many autoren":          {reaktorMinimal + `,"reaktor_autoren":[` + many + `]`, "reaktor_autoren"},
		"empty praefixe":            {reaktorMinimal + `,"reaktor_branch_praefixe":[]`, "reaktor_branch_praefixe"},
		"empty praefix":             {reaktorMinimal + `,"reaktor_branch_praefixe":[""]`, "reaktor_branch_praefixe"},
		"traversal praefix":         {reaktorMinimal + `,"reaktor_branch_praefixe":["../x"]`, "reaktor_branch_praefixe"},
		"praefix with newline":      {reaktorMinimal + `,"reaktor_branch_praefixe":["a\nb"]`, "reaktor_branch_praefixe"},
		"praefix of 101 characters": {reaktorMinimal + `,"reaktor_branch_praefixe":["` + strings.Repeat("a", 101) + `"]`, "reaktor_branch_praefixe"},
		"too many praefixe":         {reaktorMinimal + `,"reaktor_branch_praefixe":[` + many + `]`, "reaktor_branch_praefixe"},
		"installation without repo": {`"reaktor_installation":88`, "reaktor_repo"},
		"bot login without repo":    {`"reaktor_bot_login":"b[bot]"`, "reaktor_repo"},
		"autoren without repo":      {`"reaktor_autoren":["a"]`, "reaktor_repo"},
		"unknown reaktor key":       {reaktorMinimal + `,"reaktor_foo":1`, "reaktor_foo"},
		"string installation":       {`"reaktor_repo":"ekd-akd/reaktor","reaktor_installation":"88","reaktor_bot_login":"b[bot]"`, "reaktor_installation"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadTableText(t, orgTableText(orgWithReaktor(tc.fragment)))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want one naming %q", err, tc.wantErr)
			}
		})
	}
}

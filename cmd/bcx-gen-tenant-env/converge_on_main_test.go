package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bartixcloud/runner-broker/dispatcher"
)

// docWithMainPoke is goodDoc plus a juno-app VM and two branch pokes: alpha-org's
// "site" repo converges its existing app VM, and the user-kind tenant Juno (mixed
// case owner) converges juno-app for a mixed-case repo name.
func docWithMainPoke(t *testing.T) map[string]any {
	t.Helper()
	d := goodDoc()
	push(t, d, map[string]any{"name": "juno-app", "tenant": "juno", "role": "app"}, "vms")
	set(t, d, []any{map[string]any{"repo": "site", "vm": "alpha-org-app"}}, "tenants", 1, "converge_on_main")
	set(t, d, []any{map[string]any{"repo": "App", "vm": "juno-app"}}, "tenants", 2, "converge_on_main")
	return d
}

func branchPokesOf(t *testing.T, text string) map[string][][2]string {
	t.Helper()
	var table dispatcherTable
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&table); err != nil {
		t.Fatalf("dispatcher.json: %v", err)
	}
	return table.BranchPokes
}

func TestConvergeOnMainRendersBranchPokesKeyedLowerCase(t *testing.T) {
	stubPokeTargets(t)
	text := fileText(t, renderOf(t, docWithMainPoke(t)), "dispatcher.json")
	want := map[string][][2]string{
		"alpha-org/site": {{"alpha-org", "alpha-org-app"}},
		"juno/app":       {{"juno", "juno-app"}},
	}
	if got := branchPokesOf(t, text); !reflect.DeepEqual(got, want) {
		t.Errorf("branch_pokes = %v, want %v", got, want)
	}
	// The tag-push table is untouched by the new key.
	_, pk := decodeTable(t, text)
	if !reflect.DeepEqual(pk, pokes) {
		t.Errorf("pokes = %v, want %v", pk, pokes)
	}
}

func TestWithoutConvergeOnMainTheKeyIsAbsentFromTheBytes(t *testing.T) {
	stubPokeTargets(t)
	text := fileText(t, renderOf(t, goodDoc()), "dispatcher.json")
	if strings.Contains(text, "branch_pokes") {
		t.Errorf("dispatcher.json mentions branch_pokes with none configured:\n%s", text)
	}
}

func TestConvergeOnMainMayListSeveralVMsForOneRepo(t *testing.T) {
	stubPokeTargets(t)
	d := docWithMainPoke(t)
	push(t, d, map[string]any{"name": "alpha-org-b", "tenant": "alpha-org", "role": "app"}, "vms")
	push(t, d, map[string]any{"repo": "site", "vm": "alpha-org-b"}, "tenants", 1, "converge_on_main")
	got := branchPokesOf(t, fileText(t, renderOf(t, d), "dispatcher.json"))["alpha-org/site"]
	want := [][2]string{{"alpha-org", "alpha-org-app"}, {"alpha-org", "alpha-org-b"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("targets = %v, want %v", got, want)
	}
}

func TestConvergeOnMainNullOrEmptyMeansNone(t *testing.T) {
	for name, val := range map[string]any{"null": nil, "empty list": []any{}} {
		d := goodDoc()
		set(t, d, val, "tenants", 1, "converge_on_main")
		if errs := errsOf(t, d, nil); len(errs) != 0 {
			t.Errorf("%s: validate = %v", name, errs)
		}
	}
}

func TestRejectsBadConvergeOnMain(t *testing.T) {
	cases := map[string]struct {
		value any
		want  string
	}{
		"not a list":        {"alpha-org-app", "converge_on_main must be a list"},
		"mapping not list":  {map[string]any{"repo": "site", "vm": "alpha-org-app"}, "converge_on_main must be a list"},
		"entry not mapping": {[]any{"site"}, "must be a mapping with repo and vm"},
		"missing repo":      {[]any{map[string]any{"vm": "alpha-org-app"}}, "repo must be a bare repo name"},
		"missing vm":        {[]any{map[string]any{"repo": "site"}}, "vm must match"},
		"repo with slash":   {[]any{map[string]any{"repo": "a/b", "vm": "alpha-org-app"}}, "repo must be a bare repo name"},
		"repo dot-dot":      {[]any{map[string]any{"repo": "..", "vm": "alpha-org-app"}}, "repo must be a bare repo name"},
		"repo number":       {[]any{map[string]any{"repo": 7, "vm": "alpha-org-app"}}, "repo must be a bare repo name"},
		"vm upper-case":     {[]any{map[string]any{"repo": "site", "vm": "Alpha"}}, "vm must match"},
		"vm flag-like":      {[]any{map[string]any{"repo": "site", "vm": "-x"}}, "vm must match"},
		"vm not in vms":     {[]any{map[string]any{"repo": "site", "vm": "ghost"}}, "vm 'ghost' is not in vms[]"},
		"vm of another":     {[]any{map[string]any{"repo": "site", "vm": "beta-app"}}, "does not belong to tenant 'alpha-org'"},
		"platform vm":       {[]any{map[string]any{"repo": "site", "vm": "ingress"}}, "does not belong to tenant 'alpha-org'"},
		"duplicate entry": {[]any{
			map[string]any{"repo": "site", "vm": "alpha-org-app"},
			map[string]any{"repo": "site", "vm": "alpha-org-app"},
		}, "is listed twice"},
		"duplicate by case": {[]any{
			map[string]any{"repo": "Site", "vm": "alpha-org-app"},
			map[string]any{"repo": "site", "vm": "alpha-org-app"},
		}, "is listed twice"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := goodDoc()
			set(t, d, tc.value, "tenants", 1, "converge_on_main")
			if errs := errsOf(t, d, nil); !anyContains(errs, tc.want) {
				t.Errorf("errors = %v, want one containing %q", errs, tc.want)
			}
		})
	}
}

func TestRejectsConvergeOnMainOnADevbox(t *testing.T) {
	d := goodDoc()
	// dev-main is juno's devbox: it runs no nuk (G21), so a poke could never work.
	set(t, d, []any{map[string]any{"repo": "x", "vm": "dev-main"}}, "tenants", 2, "converge_on_main")
	if errs := errsOf(t, d, nil); !anyContains(errs, "is a devbox and runs no nuk-converge") {
		t.Errorf("errors = %v", errs)
	}
}

func TestConvergeOnMainDoesNotPileOnWhenVMsIsBroken(t *testing.T) {
	d := goodDoc()
	set(t, d, []any{map[string]any{"repo": "site", "vm": "alpha-org-app"}}, "tenants", 1, "converge_on_main")
	del(t, d, "vms")
	errs := errsOf(t, d, nil)
	if !anyContains(errs, "vms must be a non-empty list") {
		t.Errorf("errors = %v, want the vms error", errs)
	}
	if anyContains(errs, "is not in vms[]") {
		t.Errorf("errors = %v: a broken vms list must not also flag every entry", errs)
	}
}

// TestRenderedBranchPokesRouteAMainPushInTheDispatcher closes the loop between the
// two halves: what the generator writes, the dispatcher loads and routes.
func TestRenderedBranchPokesRouteAMainPushInTheDispatcher(t *testing.T) {
	stubPokeTargets(t)
	text := fileText(t, renderOf(t, docWithMainPoke(t)), "dispatcher.json")
	path := filepath.Join(t.TempDir(), "dispatcher.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	table, err := dispatcher.LoadTable(path)
	if err != nil {
		t.Fatalf("the dispatcher refuses the generator's output: %v", err)
	}
	payload := func(inst, repo, ref string) dispatcher.Payload {
		return dispatcher.Payload{
			Installation: dispatcher.InstallationRef{ID: dispatcher.InstallationID(inst)},
			Repository:   dispatcher.RepositoryRef{FullName: repo},
			Ref:          ref,
		}
	}
	d := dispatcher.Route("push", payload("102", "alpha-org/site", "refs/heads/main"), table)
	if d.Action != dispatcher.ActionPoke ||
		!reflect.DeepEqual(d.Targets, []dispatcher.PokeTarget{{Project: "alpha-org", VM: "alpha-org-app"}}) {
		t.Errorf("main push decision = %+v, want a poke of alpha-org/alpha-org-app", d)
	}
	d = dispatcher.Route("push", payload("103", "Juno/App", "refs/heads/main"), table)
	if d.Action != dispatcher.ActionPoke {
		t.Errorf("mixed-case owner and repo: decision = %+v, want poke", d)
	}
	if d := dispatcher.Route("push", payload("102", "alpha-org/site", "refs/heads/dev"), table); d.Action != dispatcher.ActionIgnore {
		t.Errorf("other branch: decision = %+v, want ignore", d)
	}
}

// TestRenderStillNeedsAnInfraPokeTargetPerTenant pins a known gap: C3 makes the
// generator refuse a tenant whose <owner>/infra has no poke targets, and kolbeapp-de
// has no infra repo. Until that rule is relaxed, branch_pokes for such a tenant can
// only be written into dispatcher.json by hand (DEPLOY.md, "Limits").
func TestRenderStillNeedsAnInfraPokeTargetPerTenant(t *testing.T) {
	orig := pokeTargets
	pokeTargets = func(_, repo string) ([][2]string, error) {
		if strings.EqualFold(repo, "alpha-org/infra") {
			return nil, nil // the tenant has no infra repo
		}
		return pokes[strings.ToLower(repo)], nil
	}
	t.Cleanup(func() { pokeTargets = orig })
	err := renderErr(t, docWithMainPoke(t))
	if err == nil || !strings.Contains(err.Error(), "alpha-org/infra") {
		t.Errorf("err = %v, want the C3 no-targets refusal for alpha-org/infra", err)
	}
}

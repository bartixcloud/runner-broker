package main

import (
	"strings"
	"testing"
)

func TestConfigDoesNotRequireIncusProjectWithoutIncusTier(t *testing.T) {
	cfg, err := loadConfig(lookupOf(without(orgEnv(), "BROKER_INCUS_PROJECT")))
	if err != nil {
		t.Fatalf("loadConfig must not demand the project by itself: %v", err)
	}
	tiers, err := loadTierYAML(t, dockerTierYAML("akd-agent", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkIncusProject(cfg, tiers); err != nil {
		t.Errorf("docker-only tiers need no incus project: %v", err)
	}
}

func TestConfigStillRequiresIncusProjectWithIncusTier(t *testing.T) {
	for _, env := range []map[string]string{
		without(orgEnv(), "BROKER_INCUS_PROJECT"),
		with(orgEnv(), "BROKER_INCUS_PROJECT", ""),
	} {
		cfg, err := loadConfig(lookupOf(env))
		if err != nil {
			t.Fatal(err)
		}
		tiers, err := loadTierYAML(t, tierYAML("build", map[string]string{"allowlist": `["alpha-org/x"]`}))
		if err != nil {
			t.Fatal(err)
		}
		if err := checkIncusProject(cfg, tiers); err == nil || !strings.Contains(err.Error(), "BROKER_INCUS_PROJECT") {
			t.Errorf("err = %v, want one naming BROKER_INCUS_PROJECT", err)
		}
	}
}

func TestIncusTierOfAnotherOwnerDoesNotRequireTheProject(t *testing.T) {
	cfg, err := loadConfig(lookupOf(without(orgEnv(), "BROKER_INCUS_PROJECT")))
	if err != nil {
		t.Fatal(err)
	}
	tiers, err := loadTierYAML(t, tierYAML("build", map[string]string{"allowlist": `["someone-else/x"]`}))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkIncusProject(cfg, tiers); err != nil {
		t.Errorf("a tier this tenant can never use needs no project: %v", err)
	}
}

func TestMaxTotalMustBePositiveInt(t *testing.T) {
	for _, bad := range []string{"0", "-1", "four", "4.5", "", " 4", "+4"} {
		_, err := loadConfig(lookupOf(with(orgEnv(), "BROKER_MAX_TOTAL", bad)))
		if err == nil || !strings.Contains(err.Error(), "BROKER_MAX_TOTAL") {
			t.Errorf("BROKER_MAX_TOTAL=%q: err = %v", bad, err)
		}
	}
	cfg, err := loadConfig(lookupOf(with(orgEnv(), "BROKER_MAX_TOTAL", "4")))
	if err != nil || cfg.MaxTotal != 4 {
		t.Errorf("got (%d, %v)", cfg.MaxTotal, err)
	}
	cfg, err = loadConfig(lookupOf(orgEnv()))
	if err != nil || cfg.MaxTotal != 0 {
		t.Errorf("unset must mean off (0), got (%d, %v)", cfg.MaxTotal, err)
	}
}

func TestDockerSocketDefaultAndValidation(t *testing.T) {
	cfg, err := loadConfig(lookupOf(orgEnv()))
	if err != nil || cfg.DockerSocket != "/var/run/docker.sock" {
		t.Errorf("default = (%q, %v)", cfg.DockerSocket, err)
	}
	cfg, err = loadConfig(lookupOf(with(orgEnv(), "BROKER_DOCKER_SOCKET", "/run/other.sock")))
	if err != nil || cfg.DockerSocket != "/run/other.sock" {
		t.Errorf("override = (%q, %v)", cfg.DockerSocket, err)
	}
	for _, bad := range []string{"", "relative.sock", "http://x"} {
		if _, err := loadConfig(lookupOf(with(orgEnv(), "BROKER_DOCKER_SOCKET", bad))); err == nil || !strings.Contains(err.Error(), "BROKER_DOCKER_SOCKET") {
			t.Errorf("BROKER_DOCKER_SOCKET=%q: err = %v", bad, err)
		}
	}
}

func TestSecretsFromEnvFlagIsStrict(t *testing.T) {
	cfg, err := loadConfig(lookupOf(with(orgEnv(), "BROKER_SECRETS_FROM_ENV", "1")))
	if err != nil || !cfg.SecretsFromEnv {
		t.Errorf("1 = (%v, %v)", cfg.SecretsFromEnv, err)
	}
	cfg, err = loadConfig(lookupOf(orgEnv()))
	if err != nil || cfg.SecretsFromEnv {
		t.Errorf("unset = (%v, %v)", cfg.SecretsFromEnv, err)
	}
	for _, bad := range []string{"true", "yes", "2", ""} {
		if _, err := loadConfig(lookupOf(with(orgEnv(), "BROKER_SECRETS_FROM_ENV", bad))); err == nil || !strings.Contains(err.Error(), "BROKER_SECRETS_FROM_ENV") {
			t.Errorf("BROKER_SECRETS_FROM_ENV=%q: err = %v", bad, err)
		}
	}
}

func secretTiers(t *testing.T) map[string]tier {
	t.Helper()
	swap(t, &tenantOwner, "alpha-org")
	f := map[string]string{
		"register_at": "repo", "runner_group": "-", "secrets": "[REAKTOR_APP_KEY_B64]", "run_gate": "default-branch-manual", "allowlist": `["alpha-org/reaktor"]`,
	}
	tiers, err := loadTierYAML(t, dockerTierYAML("akd-reaktor", f))
	if err != nil {
		t.Fatal(err)
	}
	return tiers
}

func TestSecretsFromEnvReadsTheNamedSecrets(t *testing.T) {
	got, err := loadSecretsFromEnv(secretTiers(t), lookupOf(map[string]string{"REAKTOR_APP_KEY_B64": "Zm9v", "UNRELATED": "x"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["REAKTOR_APP_KEY_B64"] != "Zm9v" {
		t.Errorf("got %v: only the names tiers declare may be read", got)
	}
}

func TestSecretsFromEnvMissingNameFailsStart(t *testing.T) {
	for _, env := range []map[string]string{{}, {"REAKTOR_APP_KEY_B64": ""}} {
		_, err := loadSecretsFromEnv(secretTiers(t), lookupOf(env))
		if err == nil || !strings.Contains(err.Error(), "REAKTOR_APP_KEY_B64") {
			t.Errorf("env %v: err = %v, want a startup error naming the secret", env, err)
		}
	}
}

func TestSecretsFromEnvErrorNeverCarriesValues(t *testing.T) {
	tiers := secretTiers(t)
	tiers["other"] = tier{Allowlist: []string{"*"}, Secrets: []string{"OTHER_SECRET"}}
	_, err := loadSecretsFromEnv(tiers, lookupOf(map[string]string{"REAKTOR_APP_KEY_B64": "TOPSECRETVALUE"}))
	if err == nil || strings.Contains(err.Error(), "TOPSECRETVALUE") {
		t.Errorf("err = %v", err)
	}
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bartixcloud/runner-broker/docker"
)

// Exit codes of `bcx-broker probe`. A container's own exit code is passed
// through unchanged, so the broker's codes sit outside the range scripts use.
const (
	probeUsage    = 2   // bad arguments, unknown or unusable tier
	probeNoSlot   = 3   // the box is full: the probe counts against the ceilings
	probeInfra    = 4   // daemon, secrets or setup failed
	probeTimedOut = 124 // the script did not finish within --timeout
)

// dockerProbeOps is what the probe needs beyond a job launch: to wait for the
// container and read its output before removing it.
type dockerProbeOps interface {
	dockerOps
	Wait(context.Context, string) (int, error)
	Logs(context.Context, string) ([]byte, error)
}

// envFlags collects repeated --env NAME=value flags.
type envFlags []string

func (e *envFlags) String() string { return strings.Join(*e, ",") }
func (e *envFlags) Set(v string) error {
	m := envEntryRe.FindStringSubmatch(v)
	if m == nil {
		return fmt.Errorf("%q is not NAME=value", truncate(v, 40))
	}
	if m[1] == jitEnvName {
		return fmt.Errorf("%s is the broker's own registration and cannot be set", jitEnvName)
	}
	*e = append(*e, v)
	return nil
}

// probeMain runs a script inside a profile exactly as a job would run, for the
// isolation test on the box. It builds the same create request as a real job and
// changes only what a probe must: entrypoint and command (the script, as an
// argument, not as a mount), no JIT registration, the extra --env values, a
// probe label, and no AutoRemove (it reads the exit code and the output first
// and then removes the container itself). It opens nothing the broker service
// could not open: the same socket, the same tiers.yml, the same key source, the
// same admission (the probe counts against the tier and the box ceiling).
func probeMain(args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tierName := fs.String("tier", "", "tier (profile) to run the script in")
	scriptPath := fs.String("script", "", "file holding the shell script")
	timeout := fs.Duration("timeout", 2*time.Minute, "give up after this long")
	var extra envFlags
	fs.Var(&extra, "env", "NAME=value for the probe (repeatable)")
	if err := fs.Parse(args); err != nil {
		return probeUsage
	}
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "probe: "+format+"\n", a...)
		return code
	}
	if *tierName == "" || *scriptPath == "" || fs.NArg() > 0 {
		return fail(probeUsage, "usage: bcx-broker probe --tier <name> --script <file> [--env NAME=value]...")
	}
	script, err := os.ReadFile(*scriptPath)
	if err != nil {
		return fail(probeUsage, "cannot read the script: %v", err)
	}

	cfg, err := loadConfig(lookup)
	if err != nil {
		return fail(probeInfra, "%v", err)
	}
	cfg.apply()
	tiers, err := loadTiers(tiersFile)
	if err != nil {
		return fail(probeInfra, "%v", err)
	}
	cfgTier, known := tiers[*tierName]
	if !known || cfgTier.Backend != backendDocker || !tierIsUsable(*tierName, tiers, "") {
		return fail(probeUsage, "%q is not a docker tier of this tenant", *tierName)
	}

	keys := map[string]string{}
	if len(cfgTier.Secrets) > 0 {
		var all map[string]string
		if cfg.SecretsFromEnv {
			all, err = loadSecretsFromEnv(map[string]tier{*tierName: cfgTier}, lookup)
		} else {
			all, err = loadSecrets()
		}
		if err != nil {
			return fail(probeInfra, "%v", err)
		}
		for _, k := range cfgTier.Secrets {
			v, ok := all[k]
			if !ok {
				return fail(probeUsage, "tier %s needs %s, which is not loaded", *tierName, k)
			}
			keys[k] = v
		}
	}

	client, err := loadDockerClient(cfg, tiers)
	if err != nil {
		return fail(probeInfra, "%v", err)
	}
	ops, ok := client.(dockerProbeOps)
	if !ok {
		return fail(probeInfra, "the docker client cannot wait for a container")
	}
	dockerAPI = client

	if !tryReserve(*tierName, tiers) {
		return fail(probeNoSlot, "no free slot for tier %s (it counts against the tier and the box ceiling)", *tierName)
	}
	defer releaseReservation(*tierName)

	name := fmt.Sprintf("ci-%s-0-%s", *tierName, randHex())
	spec := launchSpec{Name: name, Tier: *tierName, JobID: 0, Config: cfgTier, Secrets: keys}
	files, err := resolveSecrets(spec)
	if err != nil {
		return fail(probeInfra, "%v", err)
	}
	dir := filepath.Join(secretsBase, name)
	req := buildCreateRequest(spec, dir)
	req.Env = append(withoutJIT(req.Env), extra...)
	req.Entrypoint = []string{"/bin/sh", "-c"}
	req.Cmd = []string{string(script)}
	req.Labels["bcx-probe"] = "1"
	req.HostConfig.AutoRemove = false

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	id, err := ops.Create(ctx, req)
	if err != nil {
		return fail(probeInfra, "create: %v", err)
	}
	// Whatever happens next, the container and its key directory go.
	defer func() {
		rc, rcancel := context.WithTimeout(context.Background(), docker.CallTimeout)
		defer rcancel()
		if err := ops.Remove(rc, id, true); err != nil {
			_, _ = fmt.Fprintf(stderr, "probe: cleanup of %s failed: %v\n", name, err)
		}
		if len(files) > 0 {
			_ = os.RemoveAll(dir)
		}
	}()
	if len(files) > 0 {
		if err := writeSecretDir(dir, files); err != nil {
			return fail(probeInfra, "cannot write the key files: %v", err)
		}
	}
	if err := ops.Start(ctx, id); err != nil {
		return fail(probeInfra, "start: %v", err)
	}
	code, err := ops.Wait(ctx, id)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(probeTimedOut, "the script did not finish within %s", *timeout)
		}
		return fail(probeInfra, "wait: %v", err)
	}
	// The logs are read after the container stopped, with a fresh deadline: a
	// script that used its whole timeout must still be able to report.
	lc, lcancel := context.WithTimeout(context.Background(), docker.CallTimeout)
	defer lcancel()
	logs, err := ops.Logs(lc, id)
	if err != nil {
		return fail(probeInfra, "logs: %v", err)
	}
	_, _ = stdout.Write(logs)
	if code < 0 || code > 255 {
		code = probeInfra
	}
	return code
}

// withoutJIT drops the registration variable: a probe is not a runner.
func withoutJIT(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, jitEnvName+"=") {
			out = append(out, e)
		}
	}
	return out
}

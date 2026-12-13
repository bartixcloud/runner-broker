package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bartixcloud/runner-broker/docker"
)

// secretsBase is where the per-container secret directories live; a var so tests
// give each test its own. The policy constant is secretsRoot (tiers_docker.go).
var secretsBase = secretsRoot

// dockerLaunchTimeout bounds create+start together. It stays under the broker's
// 30 s drainTimeout so SIGTERM never waits on a wedged daemon.
var dockerLaunchTimeout = 25 * time.Second

// dockerOps is the slice of the Docker client the backend uses. A test swaps a
// fake; production is *docker.Client.
type dockerOps interface {
	Ping(context.Context) error
	Create(context.Context, docker.CreateRequest) (string, error)
	Start(context.Context, string) error
	List(context.Context, ...string) ([]docker.Container, error)
	Remove(context.Context, string, bool) error
}

// dockerAPI is the process's Docker client, installed once at startup.
var dockerAPI dockerOps

// Seam over the Docker client so the startup proof never opens a socket in tests.
var newDockerClient = func(socket string) dockerOps { return docker.New(socket) }

// dockerAccessRequired reports whether this tenant can use a docker tier. A tier
// of another owner never makes this broker touch the daemon.
func dockerAccessRequired(cfg Config, tiers map[string]tier) bool {
	for name, t := range tiers {
		if t.Backend == backendDocker && tierIsUsable(name, tiers, ownerOf(cfg.Target)) {
			return true
		}
	}
	return false
}

// loadDockerClient returns the daemon client, proven with a ping, when a usable
// docker tier exists, and nil otherwise. A broker that cannot reach its daemon
// must stop at start instead of refusing every job later.
func loadDockerClient(cfg Config, tiers map[string]tier) (dockerOps, error) {
	if !dockerAccessRequired(cfg, tiers) {
		return nil, nil
	}
	c := newDockerClient(cfg.DockerSocket)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		return nil, fmt.Errorf("docker daemon at %s: %w", cfg.DockerSocket, err)
	}
	return c, nil
}

// runnerNameRe is the shape spawn gives every runner. Only a name of this shape
// may become a path under secretsBase or steer a delete.
var runnerNameRe = regexp.MustCompile(`^ci-[a-z0-9-]+-[0-9]+-[0-9a-f]{6}$`)

// dockerBackend runs a job as one container on the box's Docker daemon. It only
// ever lists, counts and removes containers that carry this tenant's labels.
type dockerBackend struct{}

func (dockerBackend) ops() (dockerOps, error) {
	if dockerAPI == nil {
		return nil, errors.New("docker backend has no client: no usable docker tier was configured at start")
	}
	return dockerAPI, nil
}

// dockerSelector is the one listing scope: managed by us, this tenant, and
// optionally one tier.
func dockerSelector(t string) []string {
	sel := []string{"bcx-managed=ci", "bcx-tenant=" + tenant}
	if t != "" {
		sel = append(sel, "bcx-tier="+t)
	}
	return sel
}

func (b dockerBackend) Running(t string) ([]string, error) {
	api, err := b.ops()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), docker.CallTimeout)
	defer cancel()
	cs, err := api.List(ctx, dockerSelector(t)...)
	if err != nil {
		return nil, fmt.Errorf("cannot list docker containers for tier %q: %w", t, err)
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return out, nil
}

// Admit refuses when the tier is full or the box lacks the memory the tier asks
// for at start. The memory rule uses admit_mem, not mem: mem is only the
// documented ceiling, and with 6 GiB per job a 15 GiB box would stop admitting
// after two. Not being able to count is a refusal, never "none running".
func (b dockerBackend) Admit(t string, cfg tier, reserved int) bool {
	current, err := b.Running(t)
	if err != nil {
		logf("ERROR", "try_reserve(%s): cannot determine current docker count, refusing reservation: %s", t, err)
		return false
	}
	if len(current)+reserved >= cfg.MaxRunners {
		return false
	}
	avail, err := availableBytes()
	if err != nil {
		logf("ERROR", "try_reserve(%s): cannot measure memory headroom, refusing reservation: %s", t, err)
		return false
	}
	need := uint64(cfg.AdmitMem)
	// Two comparisons: need+floor can wrap uint64 for a huge floor and would
	// then admit everything.
	if avail < need || avail-need < memFloorBytes {
		logf("WARNING", "ADMISSION REFUSED tier=%s tenant=%s: %.1f GiB available - %.1f GiB admit_mem "+
			"would leave less than the %.1f GiB floor — the job waits for a free slot; "+
			"the reconciler retries every %s",
			t, tenant, float64(avail)/(1<<30), float64(need)/(1<<30), float64(memFloorBytes)/(1<<30), reconcileInterval)
		return false
	}
	return true
}

// secretContent is one secret file ready to write: the bytes, decoded in memory
// before anything exists on disk or in the daemon.
type secretContent struct {
	file string // file name inside the container's secret dir
	data []byte
}

// resolveSecrets turns spec.Secrets into file contents per the tier's
// secret_files. A value that does not decode, or decodes to nothing, is an error
// that never quotes the value.
func resolveSecrets(spec launchSpec) ([]secretContent, error) {
	cfg := spec.Config
	decode := make(map[string]decodeKind, len(cfg.SecretFiles))
	for _, f := range cfg.SecretFiles {
		decode[f.Secret] = f.Decode
	}
	out := make([]secretContent, 0, len(cfg.Secrets))
	for _, name := range slices.Sorted(slices.Values(cfg.Secrets)) {
		v, ok := spec.Secrets[name]
		if !ok {
			return nil, fmt.Errorf("tier %s needs secret %s, which is not loaded", spec.Tier, name)
		}
		var data []byte
		switch decode[name] {
		case decodeNone:
			data = []byte(v)
		case decodeBase64:
			var err error
			if data, err = base64.StdEncoding.DecodeString(strings.TrimSpace(v)); err != nil {
				return nil, fmt.Errorf("secret %s is not valid base64", name)
			}
		default:
			panic(fmt.Sprintf("unknown decode kind %d", decode[name]))
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			return nil, fmt.Errorf("secret %s is empty", name)
		}
		out = append(out, secretContent{file: name, data: data})
	}
	return out, nil
}

// writeSecretDir creates dir 0700 and the files 0444 (readable by the container's
// non-root user through the single-file bind mount; the 0700 directory keeps
// every other process out). The caller removes dir on any later failure.
func writeSecretDir(dir string, files []secretContent) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	for _, f := range files {
		p := filepath.Join(dir, f.file)
		fh, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
		if err != nil {
			return err
		}
		_, werr := fh.Write(f.data)
		cerr := fh.Close()
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
		if err := os.Chmod(p, 0o444); err != nil { // the umask may have narrowed it
			return err
		}
	}
	return nil
}

// buildCreateRequest is the container a job gets, a pure function of the launch
// spec and the directory holding that container's secret files. Nothing in it
// depends on the tier's name: an untrusted profile is hardened, a trusted one
// (the socket holder) is exactly as configured.
func buildCreateRequest(spec launchSpec, hostDir string) docker.CreateRequest {
	cfg := spec.Config
	binds := slices.Clone(cfg.Mounts)
	fileOf := make(map[string]secretFile, len(cfg.SecretFiles))
	for _, f := range cfg.SecretFiles {
		fileOf[f.Secret] = f
	}
	for _, name := range slices.Sorted(slices.Values(cfg.Secrets)) {
		dst := secretsDir + "/" + name
		if f, ok := fileOf[name]; ok {
			dst = f.Path
		}
		binds = append(binds, filepath.Join(hostDir, name)+":"+dst+":ro")
	}
	env := append([]string{jitEnvName + "=" + spec.JIT}, cfg.Env...)
	hc := docker.HostConfig{
		Binds:       binds,
		NetworkMode: cfg.Network,
		AutoRemove:  true,
		NanoCPUs:    cfg.CPUNano,
	}
	if cfg.MemLimit {
		hc.Memory = cfg.MemBytes
	}
	if !cfg.Trusted {
		hc.CapDrop = []string{"ALL"}
		hc.SecurityOpt = []string{"no-new-privileges"}
		hc.PidsLimit = int64(cfg.PidsLimit)
		hc.Tmpfs = map[string]string{"/tmp": "rw,nosuid,size=1g"}
	}
	return docker.CreateRequest{
		Name:       spec.Name,
		Image:      cfg.Image,
		User:       cfg.User,
		Entrypoint: slices.Clone(cfg.Entrypoint),
		Cmd:        slices.Clone(cfg.Cmd),
		Env:        env,
		Labels: map[string]string{
			"bcx-managed": "ci",
			"bcx-tenant":  tenant,
			"bcx-tier":    spec.Tier,
			"bcx-job":     strconv.Itoa(spec.JobID),
		},
		HostConfig: hc,
	}
}

// Launch creates the container, then writes its secrets, then starts it: if the
// daemon is down nothing secret ever reaches the disk, and a container that never
// starts takes its secret directory with it. A daemon-side failure leaves the job
// queued for the reconciler (errLaunchAbandoned); a bad secret or a missing client
// is a configuration fault and fails loudly instead.
func (b dockerBackend) Launch(spec launchSpec) error {
	api, err := b.ops()
	if err != nil {
		return err
	}
	if !runnerNameRe.MatchString(spec.Name) {
		return fmt.Errorf("refusing to launch %q: not a runner name", spec.Name)
	}
	files, err := resolveSecrets(spec)
	if err != nil {
		return err
	}
	dir := filepath.Join(secretsBase, spec.Name)
	req := buildCreateRequest(spec, dir)

	ctx, cancel := context.WithTimeout(context.Background(), dockerLaunchTimeout)
	defer cancel()
	id, err := api.Create(ctx, req)
	if err != nil {
		logf("ERROR", "docker create %s failed: %v — job waits for the reconciler", spec.Name, err)
		return errLaunchAbandoned
	}
	// A fresh context: the launch deadline may be gone by the time we clean up.
	undo := func() {
		rc, rcancel := context.WithTimeout(context.Background(), docker.CallTimeout)
		defer rcancel()
		if err := api.Remove(rc, id, true); err != nil {
			logf("ERROR", "docker cleanup of %s failed: %v", spec.Name, err)
		}
		if len(files) > 0 {
			_ = os.RemoveAll(dir)
		}
	}
	if len(files) > 0 {
		if err := writeSecretDir(dir, files); err != nil {
			undo()
			return fmt.Errorf("cannot write the secret files of %s: %w", spec.Name, err)
		}
	}
	if err := api.Start(ctx, id); err != nil {
		logf("ERROR", "docker start %s failed: %v — job waits for the reconciler", spec.Name, err)
		undo()
		return errLaunchAbandoned
	}
	return nil
}

// Delete removes the one container of this tenant with exactly this name, and
// its secret directory. Unknown is nil; a name that is not a runner name is an
// error and touches nothing.
func (b dockerBackend) Delete(name string) error {
	api, err := b.ops()
	if err != nil {
		return err
	}
	if !runnerNameRe.MatchString(name) {
		return fmt.Errorf("refusing to delete %q: not a runner name", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), docker.CallTimeout)
	defer cancel()
	cs, err := api.List(ctx, dockerSelector("")...)
	if err != nil {
		return fmt.Errorf("cannot list docker containers to delete %s: %w", name, err)
	}
	for _, c := range cs {
		if c.Name != name {
			continue
		}
		if err := api.Remove(ctx, c.ID, true); err != nil {
			return fmt.Errorf("docker remove of %s failed: %w", name, err)
		}
		// Only for a container found under our labels. A directory without one
		// is left to the sweep (SweepSecretDirs), which has the proof it is orphaned.
		if err := os.RemoveAll(filepath.Join(secretsBase, name)); err != nil {
			return fmt.Errorf("cannot remove the secret dir of %s: %w", name, err)
		}
		return nil
	}
	return nil
}

// sweepOrphanedDirs removes the per-container directories whose container is gone
// (docker.SweepOrphans). It runs at start and in every reconcile tick, so a
// decoded key does not outlive its job by more than one interval. Without a docker
// client there is nothing to sweep; a failed list deletes nothing.
func sweepOrphanedDirs() {
	if dockerAPI == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), docker.CallTimeout)
	defer cancel()
	removed, err := docker.SweepOrphans(ctx, secretsBase, func(ctx context.Context) ([]docker.Container, error) {
		return dockerAPI.List(ctx, dockerSelector("")...)
	}, docker.SecretDirsMinAge, time.Now())
	if err != nil {
		logf("ERROR", "%v", err)
	}
	for _, name := range removed {
		logf("WARNING", "removed orphaned secret dir of %s (its container is gone)", name)
	}
}

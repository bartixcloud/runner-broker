package main

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/bartixcloud/runner-broker/mem"
)

// secretsRoot holds one 0700 directory per container with that container's
// secret files. The path is the same in the broker container and on the host,
// because the daemon resolves bind sources on the host.
const secretsRoot = "/run/bcx-broker/secrets"

// jitEnvName is where the runner reads its single-use registration. A tier's
// env: must not set it: that is the broker's own variable.
const jitEnvName = "ACTIONS_RUNNER_INPUT_JITCONFIG"

// secretsDir is where a tier's secret files are mounted from inside the container.
const secretsDir = "/run/secrets"

var (
	secretNameRe  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)
	envEntryRe    = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=`)
	numericUserRe = regexp.MustCompile(`^[0-9]+$`)
)

// protectedMountRoots are the places an untrusted profile must never see, nor
// any directory that contains them. A var so the symlink test can add a root it
// controls.
var protectedMountRoots = []string{
	"/proc", "/sys", "/dev", "/var/run", "/run", "/opt/nuklaut", "/etc", "/var/lib", "/root", "/home", "/boot",
}

// forbiddenNetworks are the networks an untrusted profile may not join:
// the host's, the default bridge, and the edge network the platform's services share.
var forbiddenNetworks = []string{"host", "bridge", "default", "edge"}

// mountAllowed decides whether src may be the source of a bind mount. A trusted
// tier may mount anything absolute (it is the profile that holds the socket); an
// untrusted one must stay out of the protected roots and of every directory that
// contains one, after path.Clean has resolved "..", doubled slashes and trailing
// slashes. The only exception is a per-container directory below secretsRoot.
func mountAllowed(src string, trusted bool) error {
	if !path.IsAbs(src) {
		return fmt.Errorf("mount source %q must be an absolute path", src)
	}
	if trusted {
		return nil
	}
	clean := path.Clean(src)
	if path.Base(clean) == "docker.sock" {
		return fmt.Errorf("mount source %q is a docker socket", src)
	}
	// No exception for the key root: the broker adds each container's own key
	// directory itself, outside this check, so a configured mount can never reach
	// another job's directory.
	if clean == "/" {
		return fmt.Errorf("mount source %q is the host root", src)
	}
	for _, root := range protectedMountRoots {
		switch {
		case clean == root, strings.HasPrefix(clean, root+"/"):
			return fmt.Errorf("mount source %q is inside %s", src, root)
		case strings.HasPrefix(root, clean+"/"):
			return fmt.Errorf("mount source %q contains %s", src, root)
		}
	}
	return nil
}

// parseMount splits "host:target[:ro|rw]".
func parseMount(m string) (src, dst, mode string, err error) {
	parts := strings.Split(m, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "", "", "", fmt.Errorf("mount %q must be host:target[:ro]", m)
	}
	src, dst = parts[0], parts[1]
	if len(parts) == 3 {
		mode = parts[2]
	}
	if mode != "" && mode != "ro" && mode != "rw" {
		return "", "", "", fmt.Errorf("mount %q: mode must be ro or rw", m)
	}
	if !path.IsAbs(dst) {
		return "", "", "", fmt.Errorf("mount %q: target must be an absolute path", m)
	}
	return src, dst, mode, nil
}

// decodeOptionalList reads an optional list of strings; absent or null is nil.
func decodeOptionalList(fields map[string]yaml.Node, key string) ([]string, error) {
	node, ok := fields[key]
	if !ok || node.ShortTag() == "!!null" {
		return nil, nil
	}
	var l stringList
	if err := node.Decode(&l); err != nil {
		return nil, fmt.Errorf("%s %w", key, err)
	}
	return l, nil
}

// decodeBool reads an optional YAML boolean. Only true and false pass: a string
// such as "yes please" or a number is an error, never a silent false.
func decodeBool(fields map[string]yaml.Node, key string, def bool) (bool, error) {
	node, ok := fields[key]
	if !ok || node.ShortTag() == "!!null" {
		return def, nil
	}
	var b bool
	if node.Kind != yaml.ScalarNode || node.ShortTag() != "!!bool" || node.Decode(&b) != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return b, nil
}

// decodeSize reads a required size such as 4GiB as a positive int64 byte count.
func decodeSize(fields map[string]yaml.Node, key string) (int64, error) {
	text, err := decodeText(fields, key)
	if err != nil {
		return 0, err
	}
	n, err := mem.ParseMemBytes(text)
	if err != nil || n == 0 || n > math.MaxInt64 {
		return 0, fmt.Errorf("%s must be a size such as 4GiB, got %q", key, text)
	}
	return int64(n), nil
}

// decodeDockerTier reads the docker-specific keys. Cross-field rules live in
// validateDockerTier, which runs once the common keys are decoded too.
func decodeDockerTier(t *tier, fields map[string]yaml.Node) error {
	var err error
	if t.Network, err = decodeText(fields, "network"); err != nil {
		return err
	}
	if t.User, err = decodeText(fields, "user"); err != nil {
		return err
	}
	if t.Mem, err = decodeText(fields, "mem"); err != nil {
		return err
	}
	if t.MemBytes, err = decodeSize(fields, "mem"); err != nil {
		return err
	}
	if t.AdmitMem, err = decodeSize(fields, "admit_mem"); err != nil {
		return err
	}
	if t.AdmitMem > t.MemBytes {
		return fmt.Errorf("admit_mem (%d bytes) must not exceed mem (%d bytes)", t.AdmitMem, t.MemBytes)
	}
	if node, ok := fields["cpu"]; ok && node.ShortTag() != "!!null" {
		if t.CPU, err = decodeText(fields, "cpu"); err != nil {
			return err
		}
		f, perr := strconv.ParseFloat(t.CPU, 64)
		if perr != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f > 1024 {
			return fmt.Errorf("cpu must be a positive number of cores, got %q", t.CPU)
		}
		t.CPUNano = int64(math.Round(f * 1e9))
	}
	if t.Mounts, err = decodeOptionalList(fields, "mounts"); err != nil {
		return err
	}
	if t.Env, err = decodeOptionalList(fields, "env"); err != nil {
		return err
	}
	if t.Entrypoint, err = decodeOptionalList(fields, "entrypoint"); err != nil {
		return err
	}
	if t.Cmd, err = decodeOptionalList(fields, "cmd"); err != nil {
		return err
	}
	if t.Trusted, err = decodeBool(fields, "trusted", false); err != nil {
		return err
	}
	if t.MemLimit, err = decodeBool(fields, "mem_limit", true); err != nil {
		return err
	}
	t.PidsLimit = 1024
	if node, ok := fields["pids_limit"]; ok && node.ShortTag() != "!!null" {
		if node.ShortTag() != "!!int" || node.Decode(&t.PidsLimit) != nil || t.PidsLimit < 1 {
			return errors.New("pids_limit must be a positive int")
		}
	}
	if t.MaxAge, err = decodeMaxAge(fields); err != nil {
		return err
	}
	if t.RegisterAt, err = decodeEnum(fields, "register_at", registerOrg, parseRegisterKind); err != nil {
		return err
	}
	if t.RunGate, err = decodeEnum(fields, "run_gate", gateNone, parseGateKind); err != nil {
		return err
	}
	if t.SecretFiles, err = decodeSecretFiles(fields); err != nil {
		return err
	}
	group, hasGroup := fields["runner_group"]
	hasGroup = hasGroup && group.ShortTag() != "!!null"
	switch t.RegisterAt {
	case registerOrg:
		if !hasGroup {
			return errors.New("runner_group is required for register_at: org")
		}
		if t.RunnerGroup, err = decodeText(fields, "runner_group"); err != nil {
			return err
		}
	case registerRepo:
		if hasGroup {
			return errors.New("runner_group must not be set for register_at: repo (a repo runner has no group)")
		}
	default:
		panic(fmt.Sprintf("unknown register kind %d", t.RegisterAt))
	}
	return nil
}

// decodeEnum reads an optional closed-set key through parse; absent is def.
func decodeEnum[E any](fields map[string]yaml.Node, key string, def E, parse func(string) (E, error)) (E, error) {
	node, ok := fields[key]
	if !ok || node.ShortTag() == "!!null" {
		return def, nil
	}
	var s scalarText
	if err := node.Decode(&s); err != nil {
		var zero E
		return zero, fmt.Errorf("%s %w", key, err)
	}
	v, err := parse(string(s))
	if err != nil {
		var zero E
		return zero, err
	}
	return v, nil
}

// decodeSecretFiles reads the optional secret_files list. Structure only; which
// secret and which path are allowed is validateDockerTier's business.
func decodeSecretFiles(fields map[string]yaml.Node) ([]secretFile, error) {
	node, ok := fields["secret_files"]
	if !ok || node.ShortTag() == "!!null" {
		return nil, nil
	}
	if node.Kind != yaml.SequenceNode {
		return nil, errors.New("secret_files must be a list")
	}
	var out []secretFile
	for i, item := range node.Content {
		var entry map[string]yaml.Node
		if item.Kind != yaml.MappingNode || item.Decode(&entry) != nil {
			return nil, fmt.Errorf("secret_files[%d] must be a mapping", i)
		}
		for k := range entry {
			if k != "secret" && k != "path" && k != "decode" {
				return nil, fmt.Errorf("secret_files[%d]: key %q is not valid (secret, path, decode)", i, k)
			}
		}
		secret, err := decodeText(entry, "secret")
		if err != nil {
			return nil, fmt.Errorf("secret_files[%d]: %w", i, err)
		}
		p, err := decodeText(entry, "path")
		if err != nil {
			return nil, fmt.Errorf("secret_files[%d]: %w", i, err)
		}
		dec, err := decodeEnum(entry, "decode", decodeNone, parseDecodeKind)
		if err != nil {
			return nil, fmt.Errorf("secret_files[%d]: %w", i, err)
		}
		out = append(out, secretFile{Secret: secret, Path: p, Decode: dec})
	}
	return out, nil
}

// validateDockerTier enforces the rules that make a profile safe by its own
// properties instead of by its name: what a tier may mount, hold and run is a
// consequence of `trusted`, `secrets` and `register_at`, so a new profile cannot
// slip past a check that only knew the old names.
func validateDockerTier(t tier) error {
	if err := validateAllowlist(t); err != nil {
		return err
	}
	if t.Trusted {
		switch {
		case len(t.Secrets) > 0:
			return errors.New("a trusted tier (docker socket access) must not have secrets")
		case len(t.SecretFiles) > 0:
			return errors.New("a trusted tier (docker socket access) must not have secret_files")
		case t.RegisterAt != registerOrg:
			return errors.New("a trusted tier (docker socket access) must have register_at: org")
		case t.RunGate != gateNone:
			return errors.New("a trusted tier (docker socket access) must have run_gate: none")
		}
	} else {
		if !numericUserRe.MatchString(t.User) {
			return fmt.Errorf("user %q must be a numeric uid for a tier that is not trusted", t.User)
		}
		if uid, err := strconv.ParseUint(t.User, 10, 32); err != nil || uid == 0 {
			return fmt.Errorf("user %q must be a non-zero uid for a tier that is not trusted", t.User)
		}
		if slices.Contains(forbiddenNetworks, asciiLower(t.Network)) || strings.HasPrefix(asciiLower(t.Network), "container:") {
			return fmt.Errorf("network %q is not allowed for a tier that is not trusted", t.Network)
		}
	}
	for _, m := range t.Mounts {
		src, _, mode, err := parseMount(m)
		if err != nil {
			return err
		}
		if err := mountAllowed(src, t.Trusted); err != nil {
			return err
		}
		if t.Trusted {
			continue
		}
		if mode != "ro" {
			return fmt.Errorf("mount %q must be read-only (:ro) for a tier that is not trusted", m)
		}
		// A symlink in the path would carry the mount somewhere the name does not
		// say. A source that does not exist yet is judged by its name alone.
		resolved, err := filepath.EvalSymlinks(src)
		switch {
		case err == nil && resolved != path.Clean(src):
			if err := mountAllowed(resolved, false); err != nil {
				return fmt.Errorf("mount %q resolves through a symlink: %w", m, err)
			}
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("mount %q: cannot resolve the source path: %w", m, err)
		}
	}
	if err := validateSecrets(t); err != nil {
		return err
	}
	if (len(t.Secrets) > 0 || t.RegisterAt == registerRepo) && t.RunGate == gateNone {
		return errors.New("a tier with secrets or register_at: repo needs a run_gate (it must not run arbitrary workflows)")
	}
	// An idle JIT runner takes any queued job that carries its labels, so a runner
	// registered for the whole org could be handed another repo's job together
	// with its key. A tier with keys is bound to one repo at registration.
	if !t.Trusted && len(t.Secrets) > 0 && t.RegisterAt != registerRepo {
		return errors.New("a tier with secrets that is not trusted must have register_at: repo")
	}
	return validateEnv(t)
}

// validateAllowlist: "*" belongs to a trusted tier only; every other tier names
// plain owner/repo entries, and exactly one when the tier registers at a repo or
// gates runs.
func validateAllowlist(t tier) error {
	for _, a := range t.Allowlist {
		if a == "*" {
			if !t.Trusted {
				return errors.New(`allowlist "*" is only valid in a trusted tier`)
			}
			continue
		}
		if _, repo, _ := strings.Cut(a, "/"); !repoNameRe.MatchString(a) || repo == "." || repo == ".." {
			return fmt.Errorf("allowlist entry %q must be a plain owner/repo (no wildcards)", a)
		}
	}
	if (t.RegisterAt == registerRepo || t.RunGate != gateNone) && len(t.Allowlist) != 1 {
		return errors.New("allowlist must have exactly one owner/repo entry for register_at: repo or a run_gate")
	}
	return nil
}

// validateSecrets checks the secret names and where each lands in the container.
func validateSecrets(t tier) error {
	declared := make(map[string]struct{}, len(t.Secrets))
	for _, s := range t.Secrets {
		if !secretNameRe.MatchString(s) {
			return fmt.Errorf("secrets entry %q must match %s", s, secretNameRe)
		}
		if _, dup := declared[s]; dup {
			return fmt.Errorf("secrets entry %q is listed more than once", s)
		}
		declared[s] = struct{}{}
	}
	placed := make(map[string]string) // container path -> secret
	filed := make(map[string]struct{})
	for i, f := range t.SecretFiles {
		if _, ok := declared[f.Secret]; !ok {
			return fmt.Errorf("secret_files[%d]: %s is not listed in secrets", i, f.Secret)
		}
		if _, dup := filed[f.Secret]; dup {
			return fmt.Errorf("secret_files: %s is placed more than once", f.Secret)
		}
		filed[f.Secret] = struct{}{}
		clean := path.Clean(f.Path)
		if !strings.HasPrefix(clean, secretsDir+"/") {
			return fmt.Errorf("secret_files[%d]: path %q must be a file below %s/", i, f.Path, secretsDir)
		}
		placed[clean] = f.Secret
	}
	for _, s := range t.Secrets {
		if _, ok := filed[s]; ok {
			continue
		}
		p := secretsDir + "/" + s
		if other, taken := placed[p]; taken {
			return fmt.Errorf("secret %s and secret_files entry for %s collide at %s", s, other, p)
		}
		placed[p] = s
	}
	return nil
}

// validateEnv: env carries settings, never the broker's registration and never a
// secret (a secret is a file; an env value is visible in `docker inspect`).
func validateEnv(t tier) error {
	for _, e := range t.Env {
		m := envEntryRe.FindStringSubmatch(e)
		if m == nil {
			return fmt.Errorf("env entry %q must be NAME=value", truncate(e, 40))
		}
		if m[1] == jitEnvName {
			return fmt.Errorf("env must not set %s", jitEnvName)
		}
		if slices.Contains(t.Secrets, m[1]) {
			return fmt.Errorf("env must not set %s: it is a secret and reaches the container as a file", m[1])
		}
	}
	return nil
}

# bcx-broker: deploy and operate

Ephemeral GitHub Actions runners on Incus for every bartixcloud tenant, behind one
GitHub App (`bartixcloud-runners`). Spec: `docs/superpowers/specs/2026-10-04-platform-design.md`
§3.3 (CI: App, dispatcher, per-tenant brokers) and §2.2 (L0 metal layer, which
installs all of this); contracts C5.

```
GitHub App webhook ─► https://hooks.example.org/github ─► host Traefik
  ─► bcx-dispatcher 172.17.0.1:9100 (HMAC, installation.id → tenant)
       ├─ workflow_job ─► /run/bcx-broker/<tenant>.sock ─► bcx-broker@<tenant>
       │                    JIT runner [self-hosted, <tenant>, <tier>],
       │                    VM in the tenant's Incus project on nat-ci
       ├─ push refs/tags/v* on <owner>/infra ─► incus exec … nuk-converge (poke)
       └─ push refs/heads/main on a branch_pokes repo ─► same poke, no commit status
```

## Files

Every binary is a static Go program, built by `build.sh` from the checkout on metal
(`<checkout>`, pinned to a commit) and installed from its
`bin/`. `binaries.txt` is the one place that names them: `role installed-name go-package`.

| Binary | Installed at | Purpose |
|---|---|---|
| `bcx-dispatcher` | `/opt/bcx-broker/` | webhook endpoint, HMAC, routing by installation, poke |
| `bcx-broker` | `/opt/bcx-broker/` | per-tenant broker (`bcx-broker@<tenant>.service`) |
| `bcx-reap` | `/opt/bcx-broker/` | orphan reaper, a security control (`bcx-broker-reap@<tenant>.timer`) |
| `bcx-appauth` | `/opt/bcx-broker/` | App JWT and installation tokens: `bcx-appauth token --installation-id <id>` |
| `bcx-gen-tenant-env` | `/opt/bcx-broker/` | `tenants.yml` → `/etc/bcx-broker/<tenant>.env` + `dispatcher.json` |

| Source | Installed at | Purpose |
|---|---|---|
| `broker-firewall.sh` | `/opt/bcx-broker/` | ufw: edge network → 172.17.0.1:9100 |
| `nat-ci-firewall.sh` | `/opt/bcx-broker/` | nftables CI-ISOLATION for the `nat-ci` bridge |
| `tiers.yml` | `/etc/bcx-broker/tiers.yml` | tier shapes |
| `bcx-dispatcher.service`, `bcx-broker@.service`, `bcx-broker-reap@.service`, `bcx-broker-reap@.timer`, `broker-firewall.service`, `nat-ci-firewall.service` | `/etc/systemd/system/` | units |
| `traefik-hooks.yml` | `/opt/docker-volumes/traefik/config/dynamic/hooks.yml` | host-Traefik route; placed by hand at the cutover, not by `install.sh` |
| generated `<tenant>.env`, `dispatcher.json` | `/etc/bcx-broker/` (0600) | per-tenant broker config and the dispatcher's routing table |

`bcx-gen-tenant-env` still shells out to `python3` for the poke targets of
`tenants.yml`, so metal keeps `python3` and `python3-yaml` until that is ported.
Nothing else needs an interpreter.

Secrets on metal (never in git):
- `/etc/bartixcloud/app.pem`: App private key, root 0600.
- `/etc/bartixcloud/app.env`: `BCX_APP_ID=`.
- `/etc/bartixcloud/dispatcher.env`: `BCX_WEBHOOK_SECRET=` (at least 20 characters), 0600.
- Optional `/etc/bcx-broker/<tenant>.age`: tier secrets, age-encrypted to `/etc/bartixcloud/age.key`. Absent means none. A tier this tenant can use that needs secrets fails the broker's start.

## Runner disk and the pool floor (Incus tiers)

An Incus tier may carry `disk: <size>` (for example `30GiB`). It goes to `incus launch` as
`-d root,size=<size>` on the instance's own root device, so one tier's size never touches the shared
default profile. Without it a runner gets the pool's default volume size (10 GiB for VMs), which is
too small for Kolbe's E2E stack (`No space left on device` while pulling images, 2026-12-09).

The size is a cap, not a reservation, and one full pool pauses every VM on it (outage 2026-11-11). So
admission also checks the pool: a new runner is refused unless the pool keeps at least
`BROKER_DISK_FLOOR` (default `25GiB`) free after the tier's `disk`. The refusal is a `WARNING ADMISSION
REFUSED` line like the memory one and the job waits for the reconciler. A pool that cannot be
measured (`incus query /1.0/storage-pools/<pool>/resources`) refuses too. `BROKER_DISK_POOL` names the
pool (default `default`). Both are broker environment variables; a value that does not parse stops
the unit, like `BROKER_MEM_FLOOR`.

## Jobs no runner will take (spawn bounds)

A queued job that GitHub never assigns to the runners the broker mints used to start a new
runner whenever the reaper had deleted the last idle one (2026-12-25/26: `e2e` on a feature
branch, group `e2e-ephemeral` restricted to `e2e.yml@refs/heads/main`, about 65 servers in 12 h).
Two bounds stop that. Both refuse with one `WARNING REFUSE job <id> ...` line per job and reason
(repeated at most every 15 min) and never cancel the run; the job stays queued until GitHub ends
it after 24 h or someone cancels it.

- **Runner-group restriction.** For an org tier whose group has `restricted_to_workflows`, the
  broker reads `selected_workflows` and the run (`event`, `head_branch`, `path`,
  `referenced_workflows`) and starts a runner only if the run's workflow at its ref is listed.
  Refs by event: `workflow_dispatch` the branch, `push` the branch or tag, `schedule` /
  `workflow_run` / `repository_dispatch` the repo's default branch, `pull_request`
  `refs/pull/<n>/merge`. Any other event, an unreadable group or run, a reply without
  `restricted_to_workflows`, or an unparseable entry with no match means "cannot tell" and also
  refuses. Repo-registered tiers and user tenants have no group and skip it. It needs no new App
  permission (the broker already lists the org's runner groups and reads runs).
- **Spawn ledger.** Any other cause is bounded by counting, per job, the runners launched for it
  that were never seen working: at most 3, the second no sooner than 2 min and the third 4 min
  after the previous launch. A runner seen busy (a `workflow_job` `in_progress` or `completed`
  webhook naming it, or the reconciler's busy-runner list) is credited back, because GitHub gives
  an idle runner any queued job of its labels and a deep queue must not lock a job out. Only a
  runner that was actually launched counts (a refused reservation, mint or launch error does not).
  A job still inside its backoff is normal demand (INFO line, no spawn); a job at the limit is
  refused (WARNING, and no longer counted as demand). The record lives in
  `/var/lib/bcx-broker/<tenant>.spawns.json` (mode 0600, written atomically before each launch,
  dropped after 48 h) so a restart does not reset it. An unreadable, corrupt or unwritable ledger
  stops the unit; a launch whose record cannot be written is refused. `BROKER_STATE_DIR`
  overrides the directory (absolute path); the unit's `StateDirectory=bcx-broker` creates the
  default, so a rollout needs the new unit file and a `systemctl daemon-reload`, not only the
  binary.

**Not a systemd host (`ekd-akd/runner-broker-akd`).** That container runs this broker read-only
with tmpfs only for `/etc/bartixcloud` and `/run`, and sets no `BROKER_STATE_DIR`. The first
commit with the ledger would stop it at start (`spawn ledger ... not writable`). Before its
`RUNNER_BROKER_REF` moves past this change, its compose needs a writable state directory
(`BROKER_STATE_DIR`, a volume if the cap should survive recreating the container).

Both bounds also keep a refused job out of the reconciler's demand count, so it cannot make an
unrelated job spawn an extra runner.

## Hetzner Cloud (`backend: hcloud`)

An hcloud tier runs one-shottable Hetzner Cloud servers instead of Incus containers. It is
enabled per tier with `backend: hcloud`; absent means Incus. The tier takes exactly
`image, server_type, locations, runner_group, max_runners, allowlist, secrets` and optional
`max_age` (Go duration, default `2h`). It must not carry Incus' `network`, `cpu` or `mem`, and
its allowlist must not contain `*`. Example (the shipped `tiers.yml` carries the Kolbe `e2e` tier, enabled only in the
separate rollout step):

```yaml
e2e:
  backend: hcloud
  image: bcx-e2e-base          # snapshot labelled bcx-image=bcx-e2e-base, newest wins
  server_type: cpx42
  locations: [fsn1, nbg1, hel1]
  runner_group: e2e-ephemeral
  max_runners: 2
  max_age: 2h
  allowlist: ["kappa-org/app"]
  secrets: []
```

The token is project-scoped, root-owned, mode 0600, at
`/etc/bcx-broker/<tenant>.hcloud-token` (override with `BROKER_HCLOUD_TOKEN_FILE`). It is read
only when this tenant can use an hcloud tier (an allowlist owner equal to `BROKER_TARGET`;
never `*`). The broker then requires the file and one successful
`GET /servers?per_page=1` at startup, or it fails loudly. Deliver it over stdin, never argv:

```bash
sops -d --extract '["HCLOUD_TOKEN"]' secrets/broker-hcloud-<tenant>.enc.env |
  ssh metal 'sudo install -m 0600 -o root -g root /dev/stdin /etc/bcx-broker/<tenant>.hcloud-token'
```

VMs get public IPv4 only (`enable_ipv6: false`), the rule-less firewall
`bcx-ci-deny-inbound`, no SSH key and no private network (decision D7). The JIT config is in
cloud-init `user_data`; the baked snapshot has Docker, the runner and the one-job unit.

Deploy in this order (spec §8):
1. Create the tenant's Hetzner project, a read/write token, and its runner group; check the
   project server limit is at least 4.
2. Put the token in sops, deliver it to metal, and bake/verify the snapshot. Both the token
   and the snapshot must exist before step 3.
3. Merge and deploy the broker binary **without** the hcloud tier; the existing Incus tiers
   must keep working.
4. Only then add the hcloud tier to `tiers.yml`, build/install, and restart the tenant's
   broker. Startup proves the token. A rollback removes the tier first and restarts; an old
   binary must never see `backend: hcloud`.

## Build

Metal builds it, from its own checkout. `go.mod` pins `go 1.27.1`, which Debian 13
does not package, so metal carries the upstream toolchain at `/usr/local/go`
(`/usr/local/bin/go` precedes `/usr/bin/go` on PATH):

```bash
sudo curl -fsSLO https://go.dev/dl/go1.27.1.linux-amd64.tar.gz
echo "63d339f0da5ab53635a56f2490a7984dfe12dfcff22ad749f63edaf590168445  go1.27.1.linux-amd64.tar.gz" | sha256sum -c -
sudo tar -C /usr/local -xzf go1.27.1.linux-amd64.tar.gz
sudo ln -sf /usr/local/go/bin/go /usr/local/bin/go      # /etc/profile.d/go.sh does it for logins
go version                                              # go1.27.1 linux/amd64
```

A toolchain bump is a `go.mod` edit plus this install, in that order.

Deploy from the checkout at a pinned commit (a detached HEAD: a deploy host must not
follow a moving branch):

```bash
cd <checkout>
git fetch origin
git checkout --detach <commit>   # the commit under deploy; record it in the ticket
./build.sh                       # all five, linux/amd64, into bin/
sudo ./install.sh --tenants <infra>/tenants.yml --check
```

`build.sh` itself, unchanged, for a one-role build or another target:

```bash
./build.sh --only dispatcher  # one role from binaries.txt
BCX_GOOS=darwin BCX_GOARCH=arm64 ./build.sh --only dispatcher   # other targets
```

`CGO_ENABLED=0`, `-trimpath -buildvcs=false -ldflags='-s -w'`. `bin/` is git-ignored.
If a package directory does not exist yet, `build.sh` names it, builds nothing, and
exits 2. `-trimpath` plus a pinned commit makes the build reproducible: on 2026-10-07
the same commit built on the laptop and on metal produced byte-identical binaries, so
`sha256sum bin/* /opt/bcx-broker/*` is a valid deploy check. Building elsewhere and
copying `bin/` over still works — `install.sh --bin-dir` exists for that — it just
leaves the checkout and the installed binary free to disagree.

## Install (idempotent; P3 `metal/bootstrap.sh` calls this)

```bash
sudo ./install.sh --tenants infra/tenants.yml                  # install
sudo ./install.sh --tenants infra/tenants.yml --check          # drift: exit 1 + "would change:" lines
sudo ./install.sh --tenants infra/tenants.yml --bin-dir /path  # binaries from somewhere other than ./bin
```

| Exit | Meaning |
|---|---|
| 0 | installed, or `--check` found nothing to change |
| 1 | `--check` found drift (one `would change: <path>` per file, content or mode); outside `--check`, a write failed |
| 2 | nothing was touched: `tenants.yml` invalid, a binary or source file missing (`missing binary: <path> (run build.sh)`), or bad arguments |

Every binary in `binaries.txt` must be an executable file in the bin dir, or the run
exits 2 before rendering or writing anything, `--check` included. The generator renders
into a temporary directory first, so an invalid `tenants.yml` leaves the host as it
was. Each file is replaced by rename, so a running binary is never overwritten in
place.

`install.sh` never enables or starts a unit. After a real install it runs
`systemctl daemon-reload` if a unit file changed, and
`systemctl try-restart bcx-dispatcher.service 'bcx-broker@*.service'` if a binary,
`broker-firewall.sh`, `tiers.yml` or a generated file changed; `try-restart` leaves
stopped units stopped.

## Adding a tenant

A tenant is an owner whose repositories use `bcx-broker@<tenant>`. The GitHub App must be
installed on that owner and the tenant added to the platform `tenants.yml`; then, per owner:

```bash
sudo ./install.sh --tenants <platform tenants.yml>
sudo systemctl enable --now "bcx-broker@<tenant>.service" "bcx-broker-reap@<tenant>.timer"
```

Host-specific facts of the production deployment (hostnames, paths, installation ids, the
retirement of the old Python brokers) are not kept in this repository.

## Verify

```bash
curl -s http://172.17.0.1:9100/healthz                                       # {"status":"ok"}
sudo curl -s --unix-socket /run/bcx-broker/<tenant>.sock http://x/healthz    # {"status":"ok"}
journalctl -u bcx-dispatcher -u 'bcx-broker@*' -f
sudo /opt/bcx-broker/broker-firewall.sh --check
```

## Org instance

A second `bcx-dispatcher` for the organisation's own GitHub App (`akd-leitstand`,
spec K1/K8). It is a separate process, not a mode of the bartixcloud one: own listen
port, own `BCX_WEBHOOK_SECRET`, own `dispatcher.json`. Run it from its own unit (a copy
of `bcx-dispatcher.service` with its own `EnvironmentFile=` and a longer
`TimeoutStopSec=`: running plans get 25 s to finish on a stop, then they are cancelled
and recorded as findings).

The `org` section of its `dispatcher.json` switches org mode on. `installations` must
hold the org's installation (`"tenant": null`); `pokes` may stay empty:

```json
{
  "installations": {"<installation id>": {"owner": "ekd-akd", "tenant": null}},
  "pokes": {},
  "org": {
    "owner": "ekd-akd",
    "spiegel_repo": "ekd-akd/spiegel",
    "spiegel_installation": 0,
    "spiegel_workflow": "fakten.yml",
    "spiegel_org_workflow": "org.yml",
    "spiegel_ref": "main",
    "sicherung_dir": "/usr/local/lib/sicherung",
    "sicherung_wurzel": "/srv/sicherung",
    "befund_datei": "/var/lib/sicherung/befunde.jsonl",
    "schwellen": {"geloeschte_dateien": 50, "geloeschte_zeilen": 5000},
    "sicherung_timeout": "10m",
    "restic_timeout": "6h"
  }
}
```

Required: `owner`, `spiegel_repo`, `spiegel_installation` (the `akd-spiegel` App's
installation id on the mirror repo, a positive integer; the `0` above is a placeholder
that fails the start). Everything else shows its default. Any invalid value, unknown
key or missing credential file stops the start.

Environment (besides `BCX_WEBHOOK_SECRET`, `BCX_DISPATCHER_HOST`, `BCX_DISPATCHER_PORT`,
`BCX_DISPATCHER_MAP`): the `akd-spiegel` App is configured by two paths, never by value.

| Variable | Default | Content |
|---|---|---|
| `AKD_SPIEGEL_APP_ENV` | `/etc/akd-spiegel/app.env` | file with `BCX_APP_ID=<numeric app id>` (the process's own `BCX_APP_ID` is ignored) |
| `AKD_SPIEGEL_APP_KEY` | `/etc/akd-spiegel/app.pem` | the App's RSA private key, root 0600 |

Optionally the findings are also sent to a Telegram chat, both variables or neither:

| Variable | Default | Content |
|---|---|---|
| `BCX_TELEGRAM_TOKEN_FILE` | unset | absolute path of a file holding the bot token (0600; the token itself never goes into the environment) |
| `BCX_TELEGRAM_CHAT_ID` | unset | target chat: a numeric id (groups are negative) or `@channelname` |

One message per event, sent right after the findings are appended to the befund file and
before restic starts, so a slow snapshot never delays the alert. A failed message is
logged and does not stop the plan; the token never appears in a log line.

All of these are read only in org mode (the reaktor pair only when `reaktor_repo` is set). The scripts `sichern.sh` and `restic-sichern.sh` run
with `SICHERUNG_WURZEL` set from the config; their own environment (`RESTIC_*`,
`SICHERUNG_MOUNT`, `SICHERUNG_TOKEN_DATEI`, ...) is inherited from the unit's
`EnvironmentFile=`. The unit's user needs write access to `befund_datei`'s directory and
the clone root.

Per event (after HMAC, installation and owner checks; a signed `ping` is answered
first, a new `v*` tag on a poke repo still pokes): `push` and `delete` back up and rate;
`repository` rates only (and the mirror follows); a push to the default branch,
`pull_request`, completed `check_suite` / `workflow_run`, `release` and repository
changes dispatch `fakten.yml` for the repo, a deleted repo dispatches `org.yml`. The
mirror repo's own events never dispatch anything. Replies are immediate (202); plans run
in the background, at most 4 at once, one repo at a time. A failed backup or snapshot is
a finding of kind `unpruefbar`; a failed dispatch is logged. Findings are one JSON line
each in `befund_datei`.

A second token for the clone fetch (the `akd-leitstand` App) is minted with
`bcx-appauth token --installation-id <int> --key <pem> --app-env <env file>`; with
`--app-env` the id comes from that file only.

### Reaktor dispatch (org instance)

An optional second dispatch target in the `org` section. It is off unless `reaktor_repo`
is set; without it the instance behaves as before (the existing decision
table is pinned by a test). Add the keys next to the `spiegel_*` ones:

```json
"reaktor_repo": "ekd-akd/reaktor",
"reaktor_installation": 0,
"reaktor_bot_login": "akd-reaktor[bot]"
```

| Key | Default | Meaning |
|---|---|---|
| `reaktor_repo` | off | `<owner>/<name>` whose workflow is dispatched; owner must be the org's, must differ from `spiegel_repo` |
| `reaktor_installation` | required | installation id of the dispatch App on that repo (`0` fails the start) |
| `reaktor_bot_login` | required | login the reaktor's own App acts as, exactly `<slug>[bot]` as GitHub sends it in `sender.login` |
| `reaktor_workflow` / `reaktor_ref` | `reaktor.yml` / `main` | workflow file and branch it runs on |
| `reaktor_issue_label` | `reaktor` | label that marks the reaktor's human channel |
| `reaktor_autoren` | `["dependabot[bot]"]` | PR authors (bot logins) that may wake the reaktor, case-insensitive |
| `reaktor_branch_praefixe` | `["dependabot/"]` | head-branch prefixes of those bots' PRs, case-sensitive |

Any `reaktor_*` key without `reaktor_repo`, an empty list, a list over 20 entries or an
invalid value stops the start (an empty allowlist would silence the reaktor without
saying so). The dispatch App (`actions: write` on the reaktor repo only, no webhook) is
configured by two paths, read only when the section is present:

| Variable | Default | Content |
|---|---|---|
| `AKD_REAKTOR_DISPATCH_APP_ENV` | `/etc/akd-reaktor-dispatch/app.env` | file with `BCX_APP_ID=<numeric app id>` |
| `AKD_REAKTOR_DISPATCH_APP_KEY` | `/etc/akd-reaktor-dispatch/app.pem` | the App's RSA private key, 0600 |

The dispatched workflow takes exactly five string inputs (GitHub allows 10): `art` (the
event name), `repo` (name without owner), `bezug` (PR or issue number; run id for
`workflow_run`, suite id for `check_suite`), `branch` (PR head branch or `head_branch`; a
reading aid only, empty when over 255 bytes or holding a control character) and
`delivery` (`X-GitHub-Delivery`, only if it is a UUID). Empty `branch`/`delivery` are left
out. There is no `sender` input. The event only wakes the reaktor; it reads the state
itself. The pre-filter, so that the single reaktor slot is not clogged:

- `pull_request` (`opened`, `closed`, `reopened`, `synchronize`, `ready_for_review`,
  `converted_to_draft`) only from an author in `reaktor_autoren`.
- `workflow_run` / `check_suite` (`completed`) only on a branch with a prefix from
  `reaktor_branch_praefixe` (any conclusion: green means merge), or when the branch is the
  repo's default branch and the conclusion is `failure` or `timed_out`. A `check_suite` only
  from a non-`github-actions` app (Actions runs arrive as `workflow_run`).
- `issues` (`opened`, `reopened`, `closed`) and `issue_comment` (`created`) only if the
  issue carries `reaktor_issue_label`.
- Archived repositories never start it; the mirror jobs of the same event stay as before.

Loop protection (reaktor spec 5.9):

1. In the reaktor repo, `workflow_run`, `check_suite` and `pull_request` start nothing:
   every run of `reaktor.yml` / `agent.yml` there produces them, so each dispatch would
   start the next.
2. `issues` and `issue_comment` in the reaktor repo still count: cases about that repo get
   their issue there and `/fix`, `/ignorieren`, `/retry` must work.
3. `pull_request`, `issues` and `issue_comment` caused by `reaktor_bot_login` start nothing,
   in every repo; an unreadable or missing `sender` fails closed. Check results of its own
   pushes (`workflow_run`, `check_suite`) still count: they close the case.

Also, `workflow_run` and `check_suite` of the mirror repo never start the reaktor (the
mirror runs per push and hourly per repo: a flood). A failed reaktor dispatch (404 when
`reaktor.yml` is missing, 422 on wrong inputs, a token error) is logged with the clipped
response and no token, the mirror dispatch of the same event is unaffected, and nothing is
retried: GitHub does not redeliver, the reaktor's hourly pass picks the case up.

## Converge on a push to `main` (`branch_pokes`)

Hosts that follow a branch instead of signed tags (Kolbe test and shadow, via nuk on
`kolbe-app`) get no poke from a `v*` tag, so they wait for the 6 h `nuk-converge.timer`.
`branch_pokes` pokes them on a push to `main` of the app repo.

`dispatcher.json` takes one optional top-level key, same target shape as `pokes`:

```json
"branch_pokes": {"kolbeapp-de/lernstanderfassung": [["kolbeapp-de", "kolbe-app"]]}
```

- The key is the lower-cased `<owner>/<repo>`. After the HMAC, installation and owner
  checks, a push whose ref is exactly `refs/heads/main` (never a prefix, never a deleted
  ref) of a listed repo runs `systemctl start nuk-converge.service` in each target VM.
  Any other push, or a repo not listed, is ignored as before.
- No commit status is posted for a branch poke (`ConvergeState` would read red whenever
  the host is already on a newer commit).
- Absent or empty means no branch pokes; an older `dispatcher.json` stays valid.
- A repo may be in `pokes` (tag) and `branch_pokes` (main) at once; they are independent.
- A non-empty `branch_pokes` together with an `org` section is refused at startup (org
  mode does not read it).

In `tenants.yml` the generator renders it from the tenant row; each `vm` must be a
`vms[]` entry of that same tenant and not a `devbox`, the project is the row's
`incus_project`, the owner is its `github.target`:

```yaml
tenants:
  - name: kolbeapp-de
    # ...
    converge_on_main:
      - {repo: lernstanderfassung, vm: kolbe-app}
```

**Rollout order matters.** The dispatcher decodes `dispatcher.json` strictly, so an
older binary refuses a file that has `branch_pokes` and fails at startup. Deploy as
usual (build at a pinned commit, `install.sh --check`, install), `systemctl restart
bcx-dispatcher` (the table is read at startup; `install.sh` starts nothing), *then* add
the key and restart again. While `infra/tenants.yml` is still the pre-bartixcloud schema
the generator refuses it and `dispatcher.json` is written by hand: add the key there.

Before relying on it, check in the GitHub App's recent deliveries that `push` events of
`kolbeapp-de/lernstanderfassung` reach the dispatcher (a main push answers
`202 ignored (push is not a new v* tag)` until the key is in), and after the rollout that
one answers `202 poking 1 vm(s)` and `journalctl -u bcx-dispatcher` shows `poked
kolbeapp-de/kolbe-app`.

Limits:

- A poke while a converge is still running is lost: `nuk-converge.service` is a
  `Type=oneshot` that holds a flock, and a later `systemctl start` returns without
  applying. A pin commit landing mid-converge of the previous push waits for the next
  poke or the 6 h timer. Builds usually outlast a converge, so the push CI needs is
  normally safe; a push that follows another within a converge's duration is not.
- The generator cannot yet render this for Kolbe end to end. It still demands at least
  one poke target for every tenant's `<owner>/infra` (C3), and `kolbeapp-de` has no
  infra repo (its manifests live in the app repo), so a target-schema `tenants.yml`
  with that tenant fails before `converge_on_main` is read
  (`TestRenderStillNeedsAnInfraPokeTargetPerTenant`). Until the generator accepts a
  tenant without an infra repo, `branch_pokes` for Kolbe is written into
  `dispatcher.json` by hand, as above.
- Prod releases have the same up-to-6 h latency. `promote.py` pushes a signed `v*` tag
  on `kolbeapp-de/lernstanderfassung`, but the tag path only pokes repos in `pokes`,
  and the generator only writes `<owner>/infra` keys there, so that repo has no entry
  and prod converges on the timer. Candidate fix: a `pokes` entry for the app repo
  pointing at the VM that serves prod. Verify first which VM that is (this change only
  covers test and shadow on `kolbe-app`) and which source name its converge status
  carries, since the tag path posts a status that goes red when the host's applied
  commit differs from the tag's. A hand-added entry is also dropped by the next
  generator run, so the durable fix needs a generator change (the same one as above).

## Security invariants

- One HMAC check, in the dispatcher. Brokers accept only their 0600 root socket.
- Unknown `installation.id` → 403 and a log line.
- No PAT. Tokens are minted per installation and live ≤ 1 h.
- A JIT runner carries `[self-hosted, <tenant>, <tier>]`. Another tenant's label, two tiers, or a stray label → DENY.
- CI VMs live in the tenant's Incus project on `nat-ci`. `TENANT-ISOLATION` (P3, nftables on metal) lets them reach `ingress:443` and the internet only.

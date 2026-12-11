# Changelog

Tide is a production-grade GitOps controller for Docker Compose hosts paired with the `tidectl` CLI. The project evolved from an early ConOps prototype (Anurag Gupta, `anuragxxd/conops`), retaining only the core concept of polling Git and reconciling `docker compose` stacks while adding and rewriting over 26,000 lines of code across a dozen subsystems for multi-tenant, security-hardened production operations.

---

## How Tide Differs from Original ConOps (Anurag Gupta)

### 1. Control Plane UX & CLI (`tidectl` Replacing Web UI and `conops-ctl`)
- **Removed Web UI and static marketing site**: the embedded HTML dashboard and site were stripped out to minimize attack surface; all administration runs through the authenticated HTTPS API and CLI.
- **Full-featured GitOps CLI `tidectl`** (replacing the basic `conops-ctl`):
  - kubeconfig-style context management (`tidectl config init / view / get-contexts / use-context / set-context`) with automatic host CA discovery;
  - offline validation of host manifests without a running controller or Docker daemon (`tidectl validate --fleet-file ... --with-compose`);
  - asynchronous `reconcile` backed by server-side `operations`, exit codes, and `--wait`;
  - operational commands: `tidectl retry` (requeue a single application without restarting the controller), `suspend` / `resume` (persistent operator pause surviving restarts and fleet syncs), `wait` (assert synced commit, image digest, and public variables), `history`, `audit`, `gc`, `migrate-repo`, `check`, `logs`, `export`, and aligned `table`/`wide`/`json` output.

### 2. Declarative Fleet GitOps (`internal/fleet`, `internal/fleetcheck`)
- Original ConOps required manual per-app registration over HTTP/UI. In Tide, a **fleet Git repository** (`hosts/<fqdn>.yaml`) is the single source of truth that registers, updates, and decommissions host applications automatically.
- Strict YAML schema validation and unknown-field detection (`TIDE_FLEET_STRICT=warn|enforce`) prevent silent policy typos.
- Host-level and `tenants`-level policy inheritance down to individual applications (`vars`, `public_vars`, `env_files`, `build`, `require_digest`, `allowed_registries`, `reconcile_interval`, `retry_rejected`, `priority`, `require_pipeline_sources`, `strict_pipeline_gate`, `shared_required_jobs`, `trusted_web_pipelines`).
- Seamless adoption of pre-existing Compose stacks on the host via explicit Compose project naming (`project`).

### 3. Multi-Tenant GitLab CI Gate (`internal/cigate`)
- Original ConOps had no CI verification at all — every new commit was deployed unconditionally.
- **Per-tenant repository isolation**: CI gate checks evaluate only the target application's own `repo_url`, exact commit SHA, and expected Git `ref` (branch or tag). A failing pipeline in one tenant never blocks other tenants on the same host.
- **Required job sets for shared monorepos (`required_jobs`, `shared_required_jobs`, `tenants`)**: isolates tenants sharing a repository by checking shared checks plus tenant-specific jobs, including **child pipelines** discovered via `/bridges` with parent linkage, exact `sha`, and `ref` verification. Missing, `skipped`, or unfinished required jobs never count as green.
- **Automatic unblock on job retry**: Tide evaluates the latest attempt (highest job `id`) of each required job on the push pipeline, transitioning `failed` → `waiting` → `allowed` and deploying the same SHA automatically without a new commit or controller restart.
- **Pipeline source rules & strict mode**: only `push` and `merge_request_event` decide deployments by default; failed `trigger`, `api`, or manual `web` pipelines never block a green `push`. In strict mode (`strict_pipeline_gate` / `TIDE_STRICT_CI_GATE`), absence of a trusted pipeline holds deployment in `waiting` instead of allowing `absent`.
- **Opt-in trusted manual pipelines (`trusted_web_pipelines`)**: disabled by default; when enabled, enforces allowlisted users, exact SHA and ref match, allowlisted pipeline variables (rejecting check-skipping flags such as `SKIP_*` / `NO_TEST*`), and the full required job set. If the API token lacks Maintainer permissions to read `/variables` (`read_api`-only token), the policy safely stays inactive.
- **Hardened emergency bypass (`tidectl reconcile --force`)**: single-use and short-TTL, bound to one application and exact `--sha`, requires a mandatory `--reason` and authorized token (`TIDE_FORCE_TOKENS`), automatically revokes if the commit SHA changes, never bypasses Compose security/digest/secret checks, and writes immutable audit records.

### 4. Priority Apply Queue, Periodic Reconciler & Self-Healing (`internal/controller`)
- Priority work queue with trigger classes (`manual`/`rollback` → `commit`/`fleet` → `drift` → `retry`), per-app `priority`, and automatic class promotion via `queue_aging`.
- Separate concurrency semaphores for stack applies (`TIDE_RECONCILE_CONCURRENCY`) and image pulls (`TIDE_PULL_PARALLEL`) with stream-activity idle timeouts (`pull_timeout`) so waiting for a pull slot never triggers a false timeout.
- Atomic `desired_generation` and `FollowUp` tracking ensure commits or `vars` updates arriving mid-sync are always queued for another pass and never lost.
- No-op queue dropping when desired state already matches the last applied revision, duplicate-enqueue collapsing during retry backoff, and automatic stuck-queue recovery past `TIDE_QUEUE_WARN_AFTER`.

### 5. Container Health Verification, Automatic Rollback & One-Shot Jobs (`internal/compose`, `internal/controller`)
- **Direct Docker Engine API inspection**: reads container states, `RestartCount`, crash-loop flapping, exit codes, and local image digests directly from the Docker Engine socket without noisy CLI polling.
- **Healthcheck gate & automatic rollback**: after `compose up`, Tide waits for all service containers to pass healthchecks within `health_timeout` (with optional early slot release via `TIDE_SLOT_HEALTH_HOLD`). Unhealthy, flapping, or timed-out rollouts automatically roll back to `LastHealthyCommit` and `LastHealthyVars`, recording `RejectedCommit` / `RejectedVars` to prevent crash-looping on broken revisions.
- **First-class One-Shot & DB migration phase**: services depended on via `service_completed_successfully` or labeled `com.tide.oneshot=rerun` execute in a dedicated pre-stack phase with bounded `oneshot_timeout` and exit-code diagnostics.
- **Registry failure classification**: missing manifests enter a permanent `image_not_found` hold until desired state changes (preventing endless 5-minute pull loops), whereas transient network/registry failures use exponential backoff.

### 6. Compose Security Policies & Host Guardrails (`internal/fleetcheck`, `internal/compose`)
- Mandatory `@sha256` image digest pinning enforcement (`require_digest`).
- Registry allowlists (`allowed_registries`) and host-side build prohibition (`build: forbidden` / `TIDE_BUILD=forbidden`).
- Service security policy engine (`TIDE_POLICY_MODE=off|warn|enforce`) inspecting `privileged`, `network_mode: host`, `pid: host`, `ipc: host`, `cap_add`, `devices`, `security_opt`, and `container_name`, with auditable per-service `policy_exceptions`.
- Host bind-mount prefix allowlists (`TIDE_ALLOWED_BIND_PREFIXES`) and cross-project published port conflict detection prior to `compose up`.
- Controlled creation of missing external Docker volumes (`create_volumes` + `volume_name_pattern` regex) labeled with `com.tide.managed=true`.

### 7. Zero-Recreate Config Reloads (`watch_files`, `inplace_linux`)
- On Linux, Git worktree updates materialize **in-place while preserving file inodes** so containers with single-file bind mounts observe updated config bytes immediately.
- Per-entry file, directory, and glob hashing for `watch_files`: config changes trigger HTTP reload hooks (`reload_url`), in-container commands (`reload_command`, e.g. `kill -HUP 1`), or targeted single-service restarts instead of recreating containers.
- Content hashing for external host `env_files` and Compose `env_file` references with automatic drift reconciliation.

### 8. Zero-Downtime Application Source Migration (`tidectl migrate-repo` & Fleet)
- Original ConOps had no repository migration workflow. Tide performs in-place source switches (`repo_url`, `branch`, `compose_path`, `revision`, or `repo_auth_method`) while preserving `app.ID`, `ComposeProject`, `env_file`, and all data volumes:
  - stages and validates the target source before touching the live stack: checks Git readability, green CI gate for the target commit, valid rendered Compose config, external `env_file` availability, absence of persistent data or writable bind mounts inside the managed app directory, and availability of all pinned images;
  - compares the rendered Compose configuration (image with `@sha256` digest, environment variables, published ports, volumes/mounts, networks, command/entrypoint, and user labels) against the currently running containers;
  - **zero-restart adoption (`mode=no_restart`, `reason=config_identical`)**: when the rendered configuration matches the live stack, Tide swaps the Git checkout metadata in-place (preserving file inodes), records the new source and commit, and enters regular reconciliation without stopping or recreating any containers;
  - **targeted service recreation (`mode=restarted`)**: when configuration differs, Tide runs standard `docker compose up -d --remove-orphans` (never `compose down`) so only changed services are recreated while unchanged services remain running;
  - aborts immediately on any preflight error (unreachable source, red/pending CI gate, invalid Compose, missing `env_file` or image), keeping the old source and leaving the running application untouched;
  - emits structured migration logs, persistent `audit_events`, and `tide_repo_migrations_total{app,mode,reason}` Prometheus metrics; supports `--dry-run` impact plans and symmetric rollback.

### 9. Security, Encryption & Secret Redaction (`internal/apiauth`, `internal/redact`, `internal/secrets`, `internal/tlsutil`)
- **HTTPS by default** (`:8443`) with automatic self-signed certificate generation or custom `TIDE_TLS_CERT` / `TIDE_TLS_KEY`.
- **API authentication & authorization**: mandatory Bearer token auth (on-disk SHA-256 hash + generated `bootstrap_token`), named operator tokens (`TIDE_OPERATOR_TOKENS`) for audit attribution, and dedicated `TIDE_FORCE_TOKENS` for CI bypass privileges.
- **OpenBao secrets integration** (direct KV v2 provider with cert/approle/jwt/token auth, encrypted offline cache) and external host `env_files`.
- **Credential-safe Git & Registry execution**: HTTPS Git tokens are injected via transient `GIT_CONFIG` `http.<host>.extraheader` environment variables (never written to `.git/config`), and `docker login` pipes passwords via `stdin` into an ephemeral per-sync `DOCKER_CONFIG` directory removed immediately after pull.
- **Log secret redaction**: `redact` wraps `slog` to scrub secret env values, URL userinfo, and GitLab token prefixes (`glpat-*`, `gldt-*`, `glrt-*`); rendered `docker compose config` output is never logged at any level, and missing local image checks (`docker image inspect`) log at `DEBUG`.

### 10. Git Transport & Filesystem Permission Hardening (`internal/gitremote`, `internal/gitrev`, `internal/repoauth`, `internal/fsperm`)
- Tracks branches, tags, and full 40-char commit SHA pins (`revision`), polling via lightweight `ls-remote` with jitter before fetching.
- Full support for private GitLab and custom SSH servers (`deploy_key`, `token`, `public`, managed `known_hosts`, and `ssh-keyscan`).
- Automatic recovery from corrupted Git caches and dirty worktrees, with split filesystem permissions (`0700`/`0600` for `.git`, `.ssh`, keys, and DB; `0755`/`0644` for checkout files read by unprivileged container UIDs).

### 11. Process Guardrails, Early CLI Parsing & Image Garbage Collection (`internal/procguard`, `internal/imagegc`)
- **Inter-process environment lock (`tide.lock`)**: non-blocking `flock` acquired before file migration, database open, or `syncing`-state recovery — a second controller instance exits immediately with a clear error without mutating state.
- **Early CLI flag handling**: `--help`, `--version`, and unknown flags in both `tide` and `tidectl` exit before touching files, databases, network, or Docker.
- **Image GC & volume protection**: scheduled and on-demand (`tidectl gc [--dry-run]`) pruning of unused Tide-managed images while protecting images belonging to the last `N` rollback revisions, supporting disk-usage thresholds (`TIDE_IMAGE_GC_DISK_PCT`) and `com.tide.keep=true` volume protection.
- **Self-contained controller image**: bundles Docker 27 CLI and Compose plugin (API ≥ 1.44) at build time without runtime downloads, plus SQLite `SQLITE_BUSY` retry handling.

### 12. Observability, Deploy History, Persistent Audit & Multi-Host (`internal/metrics`, `internal/store`, `internal/agent`)
- Dedicated metrics and health listener (`127.0.0.1:8081`, `/metrics` and `/healthz`) with optional `TIDE_METRICS_TOKEN` bearer protection.
- Over 35 Prometheus metrics under `tide_*` (app states, commit/image/env drift, sync durations, structured `syncerr` code/stage counters, CI gate blocks by pipeline source, per-app queue wait gauges, rollbacks, reloads, Git fetch errors, GC) with strict label hygiene — no commit SHAs, pipeline IDs, or user IDs in metric labels.
- Persistent revision history (`app_revisions`), deploy events (`deploy_events`), and append-only security/migration audit log (`audit_events`).
- Optional Git push webhooks (`POST /api/v1/hooks/git` for GitLab/GitHub) and `TIDE_MODE=standalone|agent|hub` heartbeat aggregation across hosts.

---

## Release History

### v2.11.1 (2026-12-11)
- **tidectl `--tls-server-name` / `TIDE_TLS_SERVER_NAME`**: verify the controller certificate against a given name instead of the URL host — for hosts reached by IP or `127.0.0.1` whose certificate (e.g. issued by a Puppet CA) carries only the FQDN in the SAN.
- **TLS certificate hot-reload**: Tide now serves the API certificate through a reloading `GetCertificate` hook — when the files behind `TIDE_TLS_CERT` / `TIDE_TLS_KEY` change (mtime or size), the new certificate is picked up on the next TLS handshake without restarting the controller; a broken pair is rejected and the previous certificate keeps serving.

### v2.11.0 (2026-12-11)
- **Canary rollout is now the default for shared fleet templates**: when two or more applications on a host use the same `template`, Tide stages template changes automatically — no `host.yaml` change needed. The canary is picked deterministically: an explicit `rollout.canary_apps` list wins, otherwise the first application by name within the template group. `rollout.strategy: all` remains the explicit opt-out and `strategy: manual` is unchanged. The rollout gate is per-template: a broken `backend` template never holds `frontend` apps.
- **Soak window after the canary goes healthy**: once the canary has applied the template and reports `synced`, the rest of the group waits out a soak period (`rollout.soak`, default `10m`) measured from the canary's `LastSyncAt`. If the canary restarts, goes unhealthy, or rolls back during the window (checked via live Docker state in addition to app status), the remaining apps never receive the change and stay `held` with the reason in the app status.
- **`tidectl apply --all`**: applies a held template change to every held application on the host at once, skipping the soak — the emergency path for urgent fixes.
- **New metric and alert**: `tide_template_rollout_held{app,template}` is 1 while an application is held by the rollout gate; the example Prometheus rules ship `TideTemplateRolloutStuck` (`tide_template_rollout_held == 1 for: 15m`) to catch rollouts parked on a canary or in hold for too long.

### v2.10.2 (2026-12-11)
- **Automatic rollback when `docker compose up` fails**: a non-zero `compose up` exit (e.g. `dependency failed to start: container ... is unhealthy`) now takes the same rollback path as a failed health gate — when the app has a `LastHealthyCommit` different from the failed target, Tide re-applies the last healthy revision, marks the failed commit as `RejectedCommit` so it is not retried, records status `rolled_back`, and the `tide_app_rolled_back{failed_revision,running_revision}` gauge fires. Failures before `compose up` (git fetch, compose config, image pull, validation) keep the previous behavior and never roll back, as do `compose up` timeouts. If the rollback itself fails, the sync error is recorded with the new code `rollback_failed` (stage `health`), the app lands in `error` so tenant failure policies apply, and `tide_app_current_unhealthy` fires until a healthy revision is restored.

### v2.10.1 (2026-12-01)
- **Per-container metrics**: Tide now exports `tide_container_restarts_total{tenant,app,service,container}` (the absolute Docker `RestartCount` — a Tide restart does not reset it, so `rate()` keeps working; a container recreate starts a fresh count, which `increase()`/`rate()` handle as a counter reset), `tide_container_oom_killed{tenant,app,service,container}` (1 while the container's last stop/restart was an OOM kill), and `tide_container_state{tenant,app,service,container,state}` (1 on the current state: running, restarting, exited, dead, ...). Values come from the Docker inspect data Tide already collects in its observe cycle — no extra Docker calls; the snapshot is replaced wholesale each reconcile loop, so one container yields exactly one row and removed containers lose their series. Alert examples: `increase(tide_container_restarts_total[15m]) > N` per app or container, and `tide_container_oom_killed == 1`.

### v2.10.0 (2026-11-28)
- **Commits without a pipeline no longer block deploys when no deploy file changed**: a commit pushed with `[skip ci]` used to sit in "waiting for trusted pipeline" until the `ConOpsDeployCIPending` alert fired, forcing service-only edits (`.gitlab-ci.yml`, README) through a pointless pipeline. Now, when the commit to deploy has no counted pipeline, Tide diffs it against its parent (GitLab commit + diff APIs, fetched at most once per commit and cached by SHA) and compares the changed paths against the app's deploy files — the list Tide itself reads for that app: the compose file (compose_path mode), the app folder's `.env` and `compose.override.yaml`, and the `env_file` / `watch_files` entries that live inside the app repo (fleet template files and absolute host paths never match an app-repo diff). While no deploy file changed, the gate walks the first-parent chain (up to 25 commits) until it finds a commit with a counted pipeline: a green ancestor verifies the commit; any other outcome — a red or running ancestor, a touched deploy file, an unreadable diff — keeps the exact current waiting behavior. Inherited decisions are visible in the log and CI status with the parent SHA and the reason "no deploy files changed".

### v2.9.4 (2026-11-26)
- **Docker Engine connection leak fixed**: `newEngineClient()` built a fresh `http.Transport` on every observe/inspect cycle and never released its idle keep-alive connections — over days a host accumulated ~100k connections to `docker.sock` (Tide RSS 2.3 GB, dockerd 2.1 GB, ~1450 connections/h). All engine reads now share one process-wide client and transport (rebuilt only if `DOCKER_HOST` changes, with the previous idle connections closed), and the unix transport is bounded (`MaxIdleConnsPerHost: 4`, `IdleConnTimeout: 90s`). A Linux regression test drives 1000 observe cycles against a unix-socket fake engine and fails if the process fd count grows by more than 10.
- **Runtime metrics for Prometheus**: the registry now also exposes the standard Go and process collectors — `go_goroutines`, `process_open_fds`, `process_resident_memory_bytes` and friends — on the existing `/metrics` listener (open by default, or behind the optional `TIDE_METRICS_TOKEN` scrape token). This gives the fd/RSS/goroutine panels needed to watch this class of leak.

### v2.9.3 (2026-11-22)
- **Scoped env_file recreate works with compose v2.33.0+**: the v2.9.2 mapping render used `--no-env-resolution`, which v2.33.0 does not have and which still drops the `env_file` key in v2.35+. Tide now renders the mapping config with `--no-interpolate` (where the key survives in every checked version) and expands `${VAR}` / `${VAR:?}` / `${VAR:-x}` references itself — from the same environment the render uses (process env, project `.env`, fleet vars) — then normalizes paths to absolute, dropping the project-directory prefix the renderer attaches in front of a variable that expands to an absolute path. Anchors and `<<:` merge keys are handled by compose itself. A changed env file recreates only the services mounting it; services whose rendered config changes through interpolation are still recreated by `compose up` via the config hash. Unresolvable paths fall back to the previous whole-project recreate. Deploy plan uses the same mapping. The integration test builds the config with the real compose CLI from an anchored `${APP_ENV_FILE:?}` env_file, exactly like the backend template.

### v2.9.2 (2026-11-22)
- **Scoped env_file recreate actually scopes**: the resolved `docker compose config` output merges env_file contents into `environment` and drops the `env_file` key, so the change mapping found no service and fell back to recreating the whole project. Tide now renders a second, best-effort config with `--no-env-resolution` (where `env_file` entries survive) and maps changed files to their services through it — a single key change in one env file recreates only the services mounting that file, leaving untouched services (e.g. nginx) with their container IDs and start times intact. On compose versions without the flag, behavior falls back to the previous whole-project recreate. Services whose rendered config changes through variable interpolation are still recreated by `compose up` itself via the config hash. Deploy plan uses the same mapping render, so it no longer reports a false whole-project recreate either.

### v2.9.1 (2026-11-22)
- **Plan no longer reports false recreates for bind-mounted files**: the apply plan compares mounts without the bind content hash. `docker compose up -d` never recreates on bind content alone (the container reads the new bytes through the mount), and content changes of watched files surface as `watch_actions` — so a hash mismatch must not show `recreate`. A changed mount declaration (source, target, type) still shows `recreate`, matching what apply does.
- **Plan understands `replicas: 0`** (`deploy.replicas` or legacy `scale`): a scaled-to-0 service without containers is `no_change` instead of `create`; with containers still running it is `remove`, and its volumes are no longer listed under `volumes_to_create`.
- **env_file hash migration without recreate**: apps applied before v2.9.0 stored only a plain list of env_file paths, so their first env_file change after the upgrade force-recreated the whole project. While the combined hash still matches, Tide now rewrites the stored baseline into the per-path hash format in place — the first real change then recreates only the services mounting the changed file. No containers are touched by the migration.
- **Plan API accepts app names**: `GET /api/v1/apps/{id}/plan` resolves the path parameter by ID or by app name (case-insensitive), like the other app endpoints.

### v2.9.0 (2026-11-21)
- **Deploy plan (`tidectl plan`, GET `/api/v1/apps/{id}/plan`)**: reports what an apply would change before anything happens — per-service actions (`create` / `recreate` / `restart` / `remove` / `noop`) with reasons, watch_files actions (reload vs restart), volumes to create, and one-shot reruns. Reasons never contain env or secret values. `--fleet-ref <ref>` renders the fleet template at a not-yet-applied revision, so a template change can be reviewed before it rolls out.
- **Template rollout policies** (`rollout` in the host file): `strategy: all` (default, unchanged behavior), `canary` (apps in `canary_apps` apply the template first and must stay healthy, then the rest roll out one at a time), and `manual` (template changes park the app in `held` until `tidectl apply APP` or POST `/api/v1/apps/{id}/apply` grants one apply; audited as `template_apply`). Only template drift is gated — commit, env, and watch syncs are never held. Held apps release themselves once the gate opens, and fixing a broken template heals failed apps without manual steps. `tidectl apply` can also jump one app ahead of the canary order.
- **Scoped env_file recreate**: env hashes are stored per file, so an `env_file` change force-recreates only the services that actually mount the changed file (mapped through the rendered compose config) instead of the whole project. A changed file mounted by no service still falls back to a full project recreate, logged explicitly.
- **watch_files on fleet templates**: `watch_files` entries under `templates/` are hashed inside the fleet checkout, so a template config change triggers its `reload_url` / `reload_command` / targeted restart without recreating containers. The fleet checkout now syncs in place (fetch + truncate/write instead of pull-with-replace), preserving bind-mounted file inodes so running containers observe the new content after a reload.

### v2.8.3 (2026-11-20)
- **Faster runtime inspection**: Docker Engine inspect calls are fetched in parallel (up to 8 concurrent requests) and `image inspect` results for content-addressed `sha256:` references are cached for 10 minutes, noticeably speeding up status, drift detection, and apply on hosts with many apps.

### v2.8.2 (2026-11-19)
- **Restart race fixes**: a whole-app restart no longer collides with the reconcile loop — runtime drift during an in-flight restart is reported as `runtime_restarting` instead of triggering a redundant apply, and duplicate restarts while one is busy are collapsed.

### v2.8.1 (2026-11-19)
- **Correct `stopped` status**: `tidectl stop` now persists the app status as `stopped` (matching the suspended flag), and `start` returns it to `pending`, so `tidectl status` no longer shows a stopped app as failed or syncing.

### v2.8.0 (2026-11-19)
- **App stop/start actions**: `tidectl stop APP` stops all long-running services of an app and pauses its reconciliation; `tidectl start APP` starts the stack again and resumes reconciliation (POST `/api/v1/apps/{id}/stop|start`). `tidectl restart APP` without a service name restarts the whole app through the same action path.

### v2.7.1 (2026-11-19)
- **Service restart honors runtime options**: `tidectl restart <app> <service>` now runs with the app's full runtime options (template, `app_dir`, project name, env files and deploy vars), fixing restarts of template-based apps that previously resolved the wrong compose source or missed variables.

### v2.7.0 (2026-11-19)
- **Operator service restart**: `tidectl restart <app> <service>` (POST `/api/v1/apps/{id}/restart`) restarts one compose service without SSH and without a new commit. The service name is validated against the running project containers; every attempt is written to the audit log (`service_restart`, decisions `restarted` / `restart_failed`) and counted in `tide_service_restarts_total{app,service,result}`.

### v2.6.1 (2026-11-18)
- **Crash-loop restart metric**: `tide_app_service_restarting{app,service}` reports the restart count of every service container that keeps restarting, refreshed on each reconcile pass from the Docker Engine runtime state.
- **Accurate rollback vs unhealthy distinction**: `tide_app_rolled_back` now fires only when a failed revision was actually rolled back to a different healthy state (commit or vars differ); when the running revision itself fails health and there is no other healthy revision to roll back to, the new `tide_app_current_unhealthy{app,revision}` gauge fires instead.
- **Revision labels on rollback**: `tide_app_rolled_back{app,reason,failed_revision,running_revision}` carries short 12-char revisions so dashboards show what failed and what is running now.
- **Vars-only rollback detection**: the registry now tracks when rejected vars differ from the last healthy vars, so a vars-only rejection counts as a rollback even when the commit is unchanged.

### v2.6.0 (2026-11-16)
- **Direct OpenBao secrets provider** (`secrets_provider: openbao` on host, tenant, or app; `vault` accepted as an alias): cert / approle / jwt / token auth via env vars or `/etc/tide/secrets-provider.hcl`, token kept only in memory, login at startup, renew at 2/3 TTL, re-login on revocation, login backoff capped at 5 minutes. Legacy `TIDE_VAULT_ADDR` / `TIDE_VAULT_TOKEN` are mapped with a deprecation warning.
- **Fleet fields**: `secret_paths` (KV v2 paths with `{prefix}` / `{tenant}` / `{app}` templates, later paths override earlier ones), `secret_keys` (automatically appended to `required_env`), `secret_from` (explicit `path` + `key` mapping), `secret_file` (default `/var/lib/tide/secrets/<app>.env`, automatically appended to `env_files`). Rendered before `compose up` with atomic `0600` writes; values containing `'`, newline, or NUL are rejected as `secrets_invalid_value` without leaking the value.
- **Offline cache**: last good render is stored AES-GCM encrypted under `.cache/<app>.json` (key at `/etc/tide/cache.key`). When OpenBao is unreachable, deploys proceed from cache (`secrets_stale`); without a cache the sync fails with `secrets_unavailable`. KV `metadata` is polled once a minute; a new version triggers re-render and env drift detection.
- **Removed `vault://` inline secrets**: the `vault://path#key` syntax and the old secrets manager are deleted; `tidectl validate` rejects `secret_*` fields without `secrets_provider: openbao` and any combination of the agent path with the direct provider on the same app.
- **Observability**: metrics `tide_secrets_provider_up`, `tide_secrets_login_total{result}`, `tide_secrets_token_ttl_seconds`, `tide_secrets_fetch_total{app,result}`, `tide_secrets_last_success_timestamp_seconds`, `tide_secrets_stale{app}`, `tide_secrets_version{app,path}`; `GET /api/v1/secrets/status[?app=]`; `tidectl secrets status [app]`; alerts `TideSecretsStale`, `TideSecretsLoginFailing`.

### v2.5.1 (2026-11-16)
- **`app_dir` before first clone is not an error**: `envFilePaths` no longer stats the app directory before `applyRuntime` creates it; required-env and env-hash checks are skipped until the checkout exists. Fixes the `app_dir_not_found` crash and the `vars_changed` sync loop on fresh `app_dir` apps.
- **Backoff on repeated errors**: when the error reason and code do not change, retries pause with exponential backoff from 5 seconds up to 5 minutes instead of spinning every cycle. New metric `tide_sync_backoff_seconds{app}` shows the current pause.
- **Fleet revision metric**: `tide_fleet_revision_info{host,sha}` (short 12-char commit SHA, value 1, one series per host) so dashboards can show which fleet commit each host runs.
- **Uniform `host` label**: every metric on `/metrics` now carries `host=<fqdn>` (full hostname as in node_exporter), so dashboard filters no longer lose hosts.

### v2.5.0 (2026-11-16)
- **Unified `env_files` hash**: compose absolute `env_file` paths and fleet `env_files` share one `envHash` (`path=sha256(content)\n`). Drift detection, post-health apply recording, force sync, and repo migration all use the same function — fixes the redeploy loop when fleet-only env files changed while only the compose hash was stored.
- **Adopt without redeploy**: empty `LastAppliedEnvHash`, or path-only additions (new `env_files` on an already-running app), record the hash with `env_hash_adopted` / `tide_env_hash_adopted_total` and leave containers alone. Store keeps `last_applied_env_paths` next to the hash.
- **Debounce**: `env_debounce` (default 30s) / `env_debounce_max` (default 5m) on host, tenant, app, or `TIDE_ENV_DEBOUNCE` / `TIDE_ENV_DEBOUNCE_MAX`. Content must stay stable for the window (or hit max wait) before `env_file_changed` redeploys with `--force-recreate`.
- **`required_env`**: keys must be present and non-empty in env files before pull/`compose up` (`env_key_missing`). Fleet `vars` do not satisfy the check. `__INVALID__` counts as empty. Empty env files fail as `env_file_empty`.
- **Observability**: `tidectl env status <app>`; metrics `tide_env_key_missing`, `tide_env_file_insecure`, `tide_env_debounce_pending`; example alerts `TideEnvKeyMissing`, `TideEnvDriftStuck` (provider alerts stubbed for v2.6).
- **OpenBao direct provider**: deferred to **v2.6.0** (shipped there). Agent-written `secrets.env` + §1/§2 is the supported path in v2.5.x (`secrets_provider` remains unset/`none`).

### v2.4.1 (2026-11-12)
- **Hold does not block failed/pending reconcile**: while a tenant is held, healthy apps skip new applies, but failed and pending apps keep syncing each cycle when their spec changes or an image appears.
- **Auto-hold clears itself**: when every holding app reaches `synced`, Tide drops the auto hold in the same cycle and requeues deferred sibling updates. `tidectl release` is only required for manual holds.
- **Manual vs auto release**: `tidectl hold` lasts until `tidectl release`. Releasing an auto hold suppresses re-arming until the tenant is fully healthy again; the next new failure may re-hold (ongoing failures do not re-arm on the next Evaluate).
- **Source switch without containers**: compose_path → template/`app_dir` with `image_not_found` and no containers adopts the new desired source as `pending` (old compose file is no longer required). With running containers, the old source stays, the app is marked `error`, and the next cycle retries.
- **Observability**: `tide_tenant_held{reason="auto|manual"}`; `tidectl status --tenant` shows hold reason and `holding_apps`. Pending `image_not_found` does not increment `tide_app_sync_errors_total` (TideAppSyncErrors).

### v2.4.0 (2026-11-12)
- **Tenants as a first-class entity**: optional `tenant` on each registration (omit for single apps like mon). Metrics and status roll up at app, tenant (`tide_tenant_apps`, `tide_tenant_held`), and host (`tide_host_apps`) levels. App sync/error series carry a `tenant` label.
- **Tenant failure policies** (`tenants.<name>.failure_policy`, overridable per app):
  - `isolate` (default): one app failure stays local.
  - `hold`: if any tenant app fails reconcile, Tide freezes updates for the whole tenant while leaving running stacks untouched (recommended for shared dev).
  - `stop` (explicit only): when a `critical: true` app stays unhealthy past `critical_grace` (default 5m), Tide stops sibling apps and requeues them when the critical app recovers.
- **Resources and startup order**: `cpu_limit` / `memory_limit` on tenant and app; applies that would exceed the tenant budget are rejected. Cross-registration `depends_on` delays apply until dependencies are synced.
- **Alerts**: example rules in `examples/alerts/tide.yaml` — `TideFleetStale` only when host fleet reconcile is not succeeding; per-app errors include `tenant`+`app`; `TideTenantHeld` when a tenant is frozen.
- **CLI**: `tidectl status [--tenant NAME]`, `tidectl hold TENANT`, `tidectl release TENANT`. API: `GET /api/v1/tenants`, `POST .../hold`, `POST .../release`.
- **Compatibility**: without the new fields behaviour matches v2.3.2 (per-registration isolation). Upgrading does not recreate containers.

### v2.3.2 (2026-11-12)
- **Per-registration fleet isolation**: each host-file registration is upserted with its own preflight/migration path. One registration failure is marked on that app only; sibling registrations continue in the same cycle. Host-wide YAML/schema errors still stop the whole host reconcile.
- **Last-known-good source**: a failed registration upsert/preflight leaves the previous applied source and running containers untouched (files of the old compose path are not required for the running stack; new config is staged and applied only after successful preflight).
- **Soft per-app validation**: unknown template / invalid `app_dir` and other `apps[N]` issues disable only that registration; the rest of the host file still applies.
- **`image_not_found` without containers is `pending`**: when an app has no compose containers, a missing image is recorded as `pending` (not an error alert). Registration create/update (including template switches) still works; retries remain held until desired state changes. Apps that already have containers keep status `image_not_found`.

### v2.3.1 (2026-11-12)
- **Template `app_dir` for apps living in a repository subdirectory**:
  - A fleet/API registration may set `app_dir: backend` (or `tools/pgadmin`, etc.). Tide then runs `docker compose --project-directory <repo>/<app_dir> -f <fleet template> [-f <app_dir>/compose.override.yaml] …`. `.env`, `env_file`, and relative paths resolve from `<app_dir>`; a missing override is still silently skipped. Empty `app_dir` keeps the repository root, matching v2.3.0. The compose project name is unchanged, so containers are not recreated solely by introducing `app_dir`.
  - `app_dir` requires `template` (`app_dir_requires_template`); absolute paths, `..`, and escapes are rejected (`invalid_app_dir`). Storage gains an additive `app_dir` column (default `''`); `compose_path` apps and template apps without `app_dir` behave exactly as in v2.3.0. Host format version stays `schema: 1` (additive field only).
  - `tidectl migrate-repo --template <t> --app-dir <dir> --dry-run` reports `no_restart`, `restarted` (with changed services and config field diffs), or an error. Without `--dry-run` a `restarted` plan is not applied unless `--allow-restart` is set. `tidectl migrate-repo --all --template <t> [--app-dir <dir>]` dry-runs every registration on the host and prints a per-app summary.
  - Preflight and `tidectl check-template --repo-dir <checkout> --app-dir <rel>` validate the template together with `<app_dir>/.env` and the override; an unset variable is reported with the compose file that expects it (`unset_var: API_KEY (in …/compose.yaml)`). `tide validate` accepts `app_dir`; the generated `schemas/host.schema.json` includes it.
  - Release workflow now generates `host.schema.json` before GoReleaser, attaches it with the binaries (`release.extra_files`), and fails the job if `host.schema.json`, `tidectl_*`, `tide_*`, or `checksums.txt` are missing from the published assets. Fixed `TestEndToEndExecutorMigrationNoRestartThenTargetedServiceRecreate`, which expected the pre-v2.2 relative `compose -p … -f docker-compose.yml up` form and broke `go test -race` on the v2.2.0/v2.3.0 tags.

### v2.3.0 (2026-11-12)
- **Generated JSON Schema for the fleet host format**:
  - The JSON Schema for `hosts/<fqdn>.yaml` is generated from the same Go structs the fleet parser accepts (`internal/fleet` `HostDocument`/`AppSpec`, field names and types from the `yaml` tags, descriptions from `desc` tags in the code). The schema is never written or edited by hand: `tide schema host --version v2.3.0 > schemas/host.schema.json`. A repository test fails if the committed `schemas/host.schema.json` diverges from the generated one or from the parser structs, so the schema can no longer drift from what Tide actually accepts.
  - The schema carries `$id` with the Tide version (`https://github.com/valthaide/tide/releases/download/v2.3.0/host.schema.json`), `title`, and per-field descriptions. Every release publishes it as a release asset at that versioned address; `https://github.com/valthaide/tide/releases/latest/download/host.schema.json` always resolves to the latest release. The same schema ships inside the controller image (`/app/schemas/host.schema.json`) and is printed by `tide schema host` for the running version.
- **Offline `tide validate <files>` in the image**:
  - New controller-binary subcommand `tide validate [-o json|text] [--strict warn|enforce] [--with-compose] [--apps-dir DIR] <host-file.yaml> [...]` needs no controller, DB, Docker daemon, or network. It checks each file against the generated schema plus the rules a schema cannot express: mutually exclusive fields (`template` vs `compose_path`), unique app names on a host, compose project conflicts, and template references resolving to `templates/<template>/compose.yaml` in the fleet checkout derived from the file location. Output is human-readable `file: field.path: reason`; `-o json` is the machine-readable form for CI. Exit code is 1 on any validation error, 2 on usage errors.
  - Fleet repositories pin the Tide image of the same version that runs on the hosts and run `tide validate hosts/*.yaml` in CI — no local schema copy or validator is needed. Host files reference the published schema (`$schema: https://github.com/valthaide/tide/releases/download/v2.3.0/host.schema.json`, see `examples/fleet/`) so editors highlight errors and complete fields.
- **Format versioning and controller parity**:
  - The host format version is the existing `schema:` field (current version: 1). Tide validates against it and rejects unknown or unsupported versions with `unsupported_fleet_schema: schema version N is not supported by this Tide (supported: 1; …)` — in the parser, in offline validation, and in the controller. v2.3 only adds the optional `$schema` key, so the format version stays 1 and all existing host files remain valid. Breaking format changes will raise `schema`, and will be called out in these release notes.
  - The controller's fleet loading now runs the exact same `ValidateDocument` as `tide validate`/`tidectl validate` (generated schema + cross-field rules, same paths in errors): a host file that passed offline validation cannot be rejected by the controller for format.

### v2.2.0 (2026-11-12)
- **Fleet template compose source (`template` + app `compose.override.yaml`)**:
  - A fleet registration may now set `template: <name>` instead of `compose_path`. The base compose file is `templates/<template>/compose.yaml` in the fleet checkout Tide already maintains; the app repository may add `compose.override.yaml` in its app folder (checkout root), which is merged after the template. A missing override is silently skipped. Setting both `template` and `compose_path` is a validation error (`template_compose_path_conflict`); template names are single directory names — paths and traversal are rejected (`invalid_template`).
  - Deploys run `docker compose --project-directory <app folder in its repo> -p <project> -f <fleet template> [-f <app override>] -f <Tide files…> …`, so relative paths, `.env`, and `env_file` resolve from the app folder. The compose project name (and therefore containers, networks, and volumes) is derived from the app/project exactly as before and never from the compose source.
  - Synchronization triggers on app repository commits (as before, including override changes) and on changes to `templates/<template>/` in the fleet repository, which requeue only the apps using that template. A persisted template+override source hash (`last_applied_template_hash`) also detects a template that changed while the controller was down. `docker compose up -d` recreates only services whose rendered configuration changed.
  - Switching a registration between `compose_path` and `template` (fleet, `PATCH`, or `tidectl migrate-repo --template`) goes through the existing production-safe source migration: the target source is rendered and diffed against the running containers first, so an unchanged rendered configuration is adopted with `mode=no_restart` and no container is recreated, while a changed one recreates only the changed services. `--dry-run` shows `no_restart` or the services that will be recreated.
  - Preflight: `docker compose config` over template + override + Tide files runs before any pull or `up`; a failure aborts the deploy before anything starts and leaves the app in an error state with a clear `template_compose_invalid: …` reason (a missing template reports `template_unavailable: …`).
  - Status now shows the template, the fleet commit, the app repository commit, and whether an override is present (`tidectl get app`, API `template` / `fleet_revision` / `has_override`).
  - New offline CI command `tidectl check-template --fleet-dir <checkout> --template <name> --app-dir <app folder>` renders and validates a template with an app's override without a controller — the same invocation a deploy would use, suitable for CI in both fleet and application repositories. `tidectl validate --fleet-file … --with-compose` renders template apps the same way.
  - Storage migrates itself: SQLite and Postgres gain additive `template` and `last_applied_template_hash` columns (default `''`) with no manual step. Rolling back to v2.1.x is safe — the old binary ignores the new columns, `compose_path` applications are untouched, and running containers are never stopped by the downgrade.

### v2.1.1 (2026-11-11)
- **Fixed false `restarted` plans in `tidectl migrate-repo` when the configuration is unchanged**:
  - **`$` in values**: `docker compose config` prints every `$` as `$$`. Tide compared that escaped text with the values Docker Engine reports for the running containers, so an environment value, command, entrypoint, or label containing `$` was reported as `env_changed`, `command_changed`, or `labels_changed`. The rendered configuration is now unescaped before the comparison. Container values and image defaults are compared as they are and nothing is interpolated a second time; a literal `$$` in a container matches `$$$$` in the rendered configuration.
  - **Images referenced by tag**: for an image without `@sha256` the digest read from local `image inspect` was lost between two comparison steps, so the service was reported as `image_changed` (`no resolved digest`) while the container was running that very image. The digest (first RepoDigest, or the image ID when the image has none) now reaches the comparison and is derived the same way for the desired and the running side. A tag that points to another local image, a changed tag, and an image that is not available locally are still reported as `image_changed`.
- Added regression tests for `$` and literal `$$` values, image defaults, tag-only images, and a dry run that must not start, stop, pull, or create anything and must not print environment values in the plan or the log.

### v2.1.0 (2026-11-11)
- **Zero-downtime application source migration (`repo_url`, `branch`, `compose_path`)**:
  - When moving an application to a new repository, branch, or `compose_path` (in Fleet YAML, API `PATCH` / `migrate-repo`, or `tidectl migrate-repo`), Tide fetches the target repository in staging, verifies the CI gate for the target commit, renders `docker compose config`, and compares the normalized specification (image + `@sha256` digest, environment variables, ports, volumes/bind mounts, networks, command/entrypoint, and labels) against the currently running containers.
  - **No-restart source adoption (`mode=no_restart`, `reason=config_identical`)**: If the rendered configuration matches the live stack, Tide swaps the checkout metadata in-place (preserving regular file inodes for bind mounts), updates the stored source and commit, and resumes normal reconciliation without stopping or recreating any containers.
  - **Targeted service recreation (`mode=restarted`)**: If the configuration differs (e.g., `image_changed`, `env_changed`, `ports_changed`, `volumes_changed`, `networks_changed`, `command_changed`, `labels_changed`), Tide swaps the checkout in-place and runs standard `docker compose up -d --remove-orphans` without `compose down`, recreating only the changed services while unchanged services continue running uninterrupted.
  - **Preserved identity & safe failure**: Preserves `app.ID`, `ComposeProject`, named/external volumes, and `env_file` references. If the new source is unreachable, CI gate is not green, `env_file` is missing, or Compose fails to render/validate, Tide stays on the previous source and leaves the running application untouched.
  - **Observability**: Added `tide_repo_migrations_total{app,mode,reason}` Prometheus counter, structured logs (`mode`, `strategy`, `reason`, `changed_services`, `unchanged_services`), `migrated_no_restart` / `migrated_restarted` deploy history & audit decisions, and migration diff fields in `tidectl migrate-repo [--dry-run]`.

### v2.0.1 (2026-11-10)
- Consolidated repository branches to a single `main` branch and unified binary archive + GHCR container image publishing in the release workflow.
- Documented the full architectural and functional diff between Tide and the original ConOps prototype.

### v2.0.0 (2026-11-10)
- Renamed product from ConOps to **Tide** and CLI from `cps` to **`tidectl`** (`github.com/valthaide/tide`, `TIDE_*` / `TIDECTL_*` env vars, `tide_*` metrics, `/opt/tide` and `/etc/tide` paths, `com.tide.*` labels).
- Added one-release transitional compatibility layer (`internal/envcompat`) supporting `CONOPS_*`, `CPS_*`, the `cps` binary alias, and verified migration of `conops.db` / `conops-encryption.key` to `tide.db` / `tide-encryption.key` with deprecation warnings.
- Isolated CI gate checks per application repository, exact commit SHA, and ref; added `required_jobs`, `shared_required_jobs`, `tenants`, and parent-verified child pipeline bridge checks.
- Added automatic push-pipeline re-evaluation on job retry (`failed` → `waiting` → `allowed` using the latest attempt per job); `tidectl retry` triggers immediate re-evaluation without bypassing CI.
- Added opt-in `trusted_web_pipelines` policy (disabled by default) and `strict_pipeline_gate` / `TIDE_STRICT_CI_GATE` mode.
- Hardened `tidectl reconcile --force` with mandatory `--sha` and `--reason`, token authorization checks, short TTL, single-use consumption, automatic revocation on SHA change, and permanent `audit_events` storage (`tidectl audit`).
- Added CI gate status, reason, pipeline/job URL, source, and check timestamp to application status; stripped commit SHAs, pipeline IDs, and user identifiers from Prometheus metric labels.
- Added non-blocking `flock` startup guard (`tide.lock`) prior to opening the database, and early `--help`, `--version`, and unknown-flag handling.
- Added production-safe repository migration (`tidectl migrate-repo` and fleet `repo_url` updates) with preflight checks, volume/project preservation, `--dry-run`, rollback, and audit logging.

### v1.3.6 (2026-11-06)
- Fixed apply-queue race when an enqueue arrived as a sync finished; added stuck-queue self-recovery, `retry` endpoint/command, permanent `image_not_found` hold, `watch_files` `reload_command`, and removed `docker compose config` output from logs.

### v1.2.0 – v1.3.5
- Added periodic reconciler, priority apply queue with aging, direct Docker Engine API container inspection, controlled external volume creation, and CI gate pipeline source filtering.

### v1.0.0 – v1.1.2
- Removed Web UI, introduced Flux-style CLI, HTTPS + Bearer auth, Fleet GitOps, Vault integration, arbitrary SSH Git host support, `watch_files`, healthcheck rollback, one-shot services, Compose security policies, `require_digest`, `allowed_registries`, sync/pull concurrency limits, Image GC, and Prometheus metrics.

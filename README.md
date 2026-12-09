# Automated Canary Deployment & Zero-Downtime Service Migration (Chirp)

An automated, state-machine-driven Continuous Deployment (CD) and zero-downtime service migration platform built with **Ansible**, **Nginx**, **Go**, **PostgreSQL**, **Grafana k6**, and **Chart.js**.

The platform deploys new builds of **Chirp** (a PostgreSQL-backed micro-Twitter Go API) into alternating blue/green deployment slots (`chirp-a` and `chirp-b`), benchmarks the canary against the active stable slot under identical mixed load, evaluates per-operation SLA gates, shifts organic traffic progressively with Nginx log observation, and automatically **promotes** or **rolls back** with zero dropped requests.

---

## Architecture

Deployment slots (`chirp-a`, `chirp-b`) are decoupled from application builds and behavior modes (`v1`, `v2_buggy`, `v2_fast`). Authoritative runtime state lives on the control node in `/var/lib/chirp-deploy/state.json` (updated atomically), and an exclusive `flock` lock at `/var/lock/chirp-deploy.lock` serializes deployments.

```text
                    [ Ansible Control Node ]
             [ state.json + flock + k6 + SLA ]
                            |
              +-------------+-------------+
              |                           |
              v                           v
        [ Nginx :8080 ]             [ PostgreSQL ]
        weighted routing            Docker Compose
              |                    (:9999 -> :5432)
       +------+------+
       |             |
       v             v
 [ chirp-a ]     [ chirp-b ]
   :8081           :8082
       \             /
        +-----+-----+
              |
      [ Mission Control ]
         127.0.0.1:9090
              |
    [ Offline Chart.js UI ]
```

### Service Ports

| Service | Address / Port | Runtime |
|---|---|---|
| Nginx Reverse Proxy (public entry point) | `127.0.0.1:8080` | Native `systemd` (`nginx.service`) |
| `chirp-a` deployment slot | `127.0.0.1:8081` | Native `systemd` (`chirp-a.service`) |
| `chirp-b` deployment slot | `127.0.0.1:8082` | Native `systemd` (`chirp-b.service`) |
| Mission Control Dashboard | `127.0.0.1:9090` | Native `systemd` (`chirp-mission-control.service`) |
| PostgreSQL 17 | `127.0.0.1:9999` (container `:5432`) | Docker Compose (`chirp-postgres`) |

> **Port note:** `group_vars/all.yml` and `.env.example` default `postgres_port` / `DB_PORT` to `9999` (mapped to container port `5432` in `docker-compose.yml`) to avoid colliding with a host PostgreSQL instance on `5432`. Adjust `postgres_port` in `group_vars/all.yml` if you bind directly to `5432`.

---

## Repository Layout

```text
.
├── ansible.cfg
├── requirements.yml
├── docker-compose.yml
├── .env.example
├── inventory/hosts.yml
├── group_vars/
│   ├── all.yml                # Non-secret ports, pool budgets, k6 & SLA defaults
│   └── vault.yml              # Encrypted Ansible Vault secrets (DB_PASSWORD, DASHBOARD_TOKEN)
├── data/.gitkeep              # Generated data/seed_tweets.csv is gitignored
├── scripts/
│   ├── extract_seed.py        # Deterministic DuckDB dataset extractor
│   └── verify_phase8.sh       # Automated 13-scenario Phase 8 validation runner
├── app/                       # Chirp Go backend + schema.sql + import_seed.sql
├── dashboard/                 # Mission Control Go backend + offline Chart.js UI
├── loadtest/
│   ├── chirp_load.js          # Mixed 75/20/5 k6 benchmark (warmup + measure)
│   └── availability_probe.js  # Continuous CANARY_MODE=auto zero-downtime probe
├── roles/
│   ├── postgres_db/           # Compose lifecycle, health wait, schema, idempotent \copy seed
│   ├── app_deploy/            # Slot binary build/install, 0600 EnvironmentFile, systemd unit
│   ├── load_balancer/         # Slot-based Nginx template, nginx -t validation, graceful reload
│   └── mission_control/       # Dashboard binary install, 0600 EnvironmentFile, systemd unit
└── playbooks/
    ├── 00_bootstrap.yml       # Idempotent full-stack bootstrap & initial state.json
    ├── site.yml               # Full canary state machine with resilient rescue & always
    └── tasks/                 # Modular lock, state, Nginx, benchmark, SLA, ramp, notify tasks
```

---

## Prerequisites & Setup

### 1. System Dependencies (Linux / systemd)

Install:
- `go` (1.22+)
- `docker` & Docker Compose v2 (`docker compose`)
- `python3` (with `duckdb` for seed extraction if regenerating CSV)
- `ansible-core`
- `nginx`
- `k6` (Grafana k6)

Install pinned Ansible collections:

```bash
ansible-galaxy collection install -r requirements.yml
```

### 2. Dataset Extraction & Provenance

Seed data is extracted from the Hugging Face dataset [`SinclairSchneider/tweets_sample_2026`](https://huggingface.co/datasets/SinclairSchneider/tweets_sample_2026) (May–June 2026 subset, `2026-05-01` to `2026-07-01`).

Generate `data/seed_tweets.csv` (gitignored by default):

```bash
# From remote Hugging Face Parquet shards (default: 100,000 rows)
python3 scripts/extract_seed.py --output data/seed_tweets.csv --limit 100000

# Or from locally downloaded Parquet shards
python3 scripts/extract_seed.py --local-dir tweets_2026 --output data/seed_tweets.csv --limit 100000
```

**Documented transformations in `scripts/extract_seed.py`:**
- Original tweet `id` values are preserved as `VARCHAR`/`TEXT` strings (never auto-incremented and never prefixed with `usr_`).
- Records are filtered to `date >= '2026-05-01' AND date < '2026-07-01'`, non-empty `id`, `username`, and `text`.
- Timestamps are normalized to UTC ISO-8601 (`%Y-%m-%dT%H:%M:%S+00:00`).
- Deterministic sampling uses `ORDER BY sha256(id) ASC, id ASC` and deduplicates duplicate tweet IDs via `QUALIFY row_number() OVER (PARTITION BY id ORDER BY date ASC) = 1`.
- **Engagement column mapping:** the source dataset exposes `quotes`, `retweets`, and `comments`; `extract_seed.py` maps `greatest(0, coalesce(try_cast(quotes AS BIGINT), 0))` into the `likes` CSV column and clamps `retweets`/`comments` to non-negative integers.

### 3. Secrets & Environment Configuration

Non-secret local defaults are documented in `.env.example`, and deployment defaults live in `group_vars/all.yml`. Secrets are stored **only** in Ansible Vault (`group_vars/vault.yml`) and rendered by Ansible into root/service-readable `0600` systemd `EnvironmentFile` files (`/etc/chirp/chirp-a.env`, `/etc/chirp/chirp-b.env`, `/etc/chirp/mission-control.env`) with `no_log: true`. Secrets are never placed in systemd `Environment=`, `.env.example`, source code, or command-line arguments.

Create or edit `group_vars/vault.yml`:

```bash
ansible-vault create group_vars/vault.yml
```

Required Vault keys:

```yaml
vault_db_password: "<strong-postgres-password>"
vault_dashboard_token: "<strong-bearer-token>"
```

#### Application & Deployment Variables

| Variable (`group_vars/all.yml` / `.env`) | Default | Purpose |
|---|---|---|
| `nginx_port` | `8080` | Public Nginx reverse proxy port (k6 target) |
| `chirp_a_port` / `chirp_b_port` | `8081` / `8082` | Internal application slot ports |
| `mission_control_port` | `9090` | Mission Control dashboard port (loopback only) |
| `postgres_host` / `postgres_port` (`DB_HOST` / `DB_PORT`) | `127.0.0.1` / `9999` | PostgreSQL connection endpoint |
| `postgres_db` / `postgres_user` (`DB_NAME` / `DB_USER`) | `chirp` / `chirp` | PostgreSQL database & role |
| `db_max_connections` (`DB_MAX_CONNECTIONS`) | `100` | PostgreSQL `max_connections` (verified in preflight) |
| `app_max_open_conns` / `app_max_idle_conns` | `25` / `10` | Per-slot Go `sql.DB` pool budget (`2 × 25 = 50 < 100`) |
| `APP_MODE` | `v1` | Behavior mode: `v1`, `v2_buggy`, or `v2_fast` |
| `DEPLOY_SLOT` | `chirp-a` | Slot identity (`chirp-a` or `chirp-b`) |
| `BUGGY_PER_QUERY_DELAY` (`buggy_per_query_delay`) | `2ms` | Per-author-query delay in `v2_buggy` (see disclosure below) |
| `TEST_USERNAME` (`test_username`) | `chirp_bench` | Author username for `POST /api/tweets` |
| `canary_weight` / `stable_weight` / `promotion_weight` | `10` / `90` / `100` | Traffic split percentages |
| `promotion_step` | `20` | Progressive canary ramp increment after 10% observation |
| `nginx_keepalive_timeout` | `5` | Seconds to drain old slot connections after cutover |
| `k6_rate` / `k6_vus` / `k6_warmup` / `k6_duration` | `160` / `50` / `5s` / `15s` | k6 constant-arrival-rate benchmark profile |
| `k6_min_requests` | `1000` | Minimum measured requests (runs below floor are `INVALID`) |
| `sla.latency_regression_tolerance` | `1.15` | Relative p95/p99 multiplier |
| `sla.latency_absolute_floor_ms` | `5` | Absolute latency floor in milliseconds |
| `sla.max_error_rate_increase` | `0.005` | Maximum allowed error-rate delta (0.5%) |
| `sla.minimum_operation_requests` | `200` | Per-operation sample floor for p95/p99 latency gating (`timeline` ~1,800 & `search` ~480 gated; `post` ~120 error-rate gated & recorded) |

---

## PostgreSQL & Schema Compatibility

PostgreSQL runs via `docker-compose.yml` (`postgres:17-alpine`) with a built-in `pg_isready` healthcheck, persistent volume, and `max_connections=100`.

Manual startup / health check (handled automatically by `roles/postgres_db`):

```bash
docker compose up -d postgres
docker compose ps
docker compose exec -T postgres pg_isready -U chirp -d chirp
```

`app/schema.sql` establishes the normalized `users` and `tweets` tables, an unlogged `staging_tweets` table for bulk `\copy`, and all baseline indexes **before** any benchmark runs:
- `idx_tweets_created_at_id` on `tweets(created_at DESC, id DESC)`
- `idx_tweets_user_id` on `tweets(user_id)`
- `idx_tweets_content_trgm` GIN trigram index on `tweets USING GIN (content gin_trgm_ops)`

`app/import_seed.sql` normalizes users and tweets with `ON CONFLICT DO NOTHING`, making repeated bootstrap runs completely idempotent with zero duplicates. Schema changes follow the Expand-and-Contract pattern and are never introduced between baseline and canary runs.

---

## Chirp Application (`app/`)

### HTTP API

| Method | Endpoint | Behavior |
|---|---|---|
| `GET` | `/health` | Executes `SELECT 1`; returns `200` when healthy, `503` without leaking DB details when unhealthy |
| `GET` | `/api/timeline?limit=20` | Deterministic `ORDER BY created_at DESC, id DESC`; clamps to `TIMELINE_MAX_LIMIT` |
| `GET` | `/api/search?q=term` | Case-insensitive parameterized `ILIKE` search; identical SQL across all versions |
| `POST` | `/api/tweets` | Accepts `{"text": "..."}`; inserts under `TEST_USERNAME` with a `usr_<uuidv7>` ID; returns `201` |

Every response emits `X-App-Version` (`v1`, `v2_buggy`, or `v2_fast`) and `X-Deploy-Slot` (`chirp-a` or `chirp-b`). Go systemd units configure `KillSignal=SIGTERM` and `TimeoutStopSec=30` for graceful shutdown.

### Behavior Modes & `BUGGY_PER_QUERY_DELAY` Disclosure

| Mode | Implementation | Expected Outcome |
|---|---|---|
| `v1` | Single parameterized SQL `JOIN` between `tweets` and `users` | Stable baseline |
| `v2_buggy` | Deliberate N+1 pattern: fetches 20 tweets, then issues 20 separate `SELECT ... FROM users WHERE id = $1` queries | Fails timeline SLA -> automatic rollback |
| `v2_fast` | Code-level optimization only: prepared timeline statement + short-lived (1s) in-memory TTL cache invalidated on writes (zero schema/index changes) | Meets SLA -> eligible for promotion |

> **Artificial Delay Disclosure (`BUGGY_PER_QUERY_DELAY`):** Because both Chirp and PostgreSQL run on loopback (`127.0.0.1`), 20 local primary-key lookups would otherwise complete in only a few milliseconds. `v2_buggy` includes a configurable per-lookup delay (`BUGGY_PER_QUERY_DELAY`, default `2ms`, adding ~40 ms across 20 rows) to make the N+1 regression unambiguously measurable in this local lab environment. Set `BUGGY_PER_QUERY_DELAY=0s` (or `-e buggy_per_query_delay=0s`) to disable it for raw localhost experiments. All benchmark values reported below were directly measured under the documented configuration.

---

## Nginx Slot-Based Routing

`roles/load_balancer/templates/chirp.conf.j2` defines three upstreams:
- `chirp_stable`: points to the current stable slot port.
- `chirp_canary`: points to the current inactive/canary slot port.
- `chirp_weighted`: distributes organic traffic using positive weights only. **Never renders `weight=0`** — a 100/0 split marks the inactive peer `down`.

### Lab-Only `X-Canary` Header Routing

For deterministic isolated benchmarking, Nginx maps `X-Canary`:
- `never` -> `chirp_stable`
- `always` -> `chirp_canary`
- `auto` (or absent) -> `chirp_weighted`

This header is a **lab-only** routing control, not a public security mechanism. Nginx restricts `X-Canary` honors via a `geo` allowlist (`127.0.0.1` and `::1` only) and strips `X-Canary` at the proxy edge (`proxy_set_header X-Canary "";`) before forwarding upstream. Every update backs up `/etc/nginx/conf.d/chirp.conf`, validates with `nginx -t`, restores the previous known-good file on failure, and performs a graceful `systemctl reload nginx`.

---

## Load Testing, SLA Evaluation & A/A Calibration

### Mixed Workload (`loadtest/chirp_load.js`)

k6 runs as the non-root deploying user against Nginx (`http://127.0.0.1:8080`):
- **75%** `GET /api/timeline?limit=20` (`op:timeline`)
- **20%** `GET /api/search?q=<term>&limit=20` (`op:search`)
- **5%** `POST /api/tweets` (`op:post`)

Two separate scenarios (`warmup` for `5s`, then `measure` starting at `6s` for `15s` at `160 rps`) exclude warm-up samples from all recorded metrics. After each run, Ansible deletes benchmark-created rows (`DELETE FROM tweets WHERE id LIKE 'usr\_%' ESCAPE '\';`) without touching seed data.

### SLA Gate & Measured Benchmark Results

Each operation (`timeline` mandatory; `search` and `post` gated when counts meet `minimum_operation_requests`) is evaluated independently on `p95`, `p99`, and error-rate delta:

```text
allowed_latency = max(baseline_latency * 1.15, baseline_latency + 5ms)
```

Runs with fewer than `1,000` total measured requests, fewer than `100` timeline requests, missing summaries, or non-zero k6 exit codes are marked `INVALID` and **ABORTED** (never `PASS`).

**Recorded local measurements** (against 1,000,000 seeded tweets / 598,851 users, `160 rps`, `15s` measure window, `~2,400` requests/run, `BUGGY_PER_QUERY_DELAY=2ms`):

| Mode | `op:timeline` p95 | `op:timeline` p99 | `op:search` p95 | `op:post` p95 | Outcome |
|---|---:|---:|---:|---:|---|
| `v1` (baseline) | `2.01–2.21 ms` | `2.35–2.60 ms` | `286.97–296.57 ms` | `13.13–14.37 ms` | Baseline |
| `v2_buggy` (N+1 + 2ms) | `54.21–55.88 ms` | `55.68–57.18 ms` | `308.95–318.20 ms` | `14.10–17.03 ms` | `FAIL` -> `ROLLED_BACK` |
| `v2_fast` (prepared + 1s cache) | `0.53–0.69 ms` | `1.76–2.46 ms` | `276.93–310.81 ms` | `12.10–19.98 ms` | `PASS` -> `PROMOTED` |

- **Why per-operation gating matters:** `op:search` takes ~290 ms due to full-dataset `ILIKE` matching. Because SLA gates evaluate `op:timeline` independently, the ~55 ms `v2_buggy` regression is never masked by search latency.
- **A/A calibration note:** Repeated runs of identical builds (`v1` vs `v1` in `dep-20261209T023840Z-4691`, and `v2_fast` vs `v2_fast`) passed SLA with sub-millisecond drift on `timeline` (well within the `5 ms` floor) and ~1–5% variance on `search` (well within `1.15×`). At 5% traffic share (`~120` `op:post` samples per 15s run), a single PostgreSQL WAL checkpoint can skew `post` p99 (the 2nd slowest write in 120 samples), so `sla.minimum_operation_requests` is set to `200`: `op:timeline` (`~1,800` samples) and `op:search` (`~480` samples) are gated on p95/p99 + error rate, while `op:post` is always error-rate gated and recorded (and latency-gated on longer runs with `>= 200` write samples).

### Zero-Downtime Availability Probe (`loadtest/availability_probe.js`)

`playbooks/site.yml` launches `availability_probe.js` (`CANARY_MODE=auto`, `8 rps`, alternating `/health` and `/api/timeline?limit=20`) in `PREFLIGHT` and stops it with `SIGINT` in `always` so `k6_probe.json` is flushed into `/var/lib/chirp-deploy/runs/<deploy_id>/`. Acceptance requires `non_2xx_responses == 0` and `connection_errors == 0`.

---

## Deployment & Rollback Workflows

### 1. Bootstrap Environment (Fresh or Idempotent Re-run)

```bash
ansible-playbook playbooks/00_bootstrap.yml --ask-become-pass --ask-vault-pass
```

Bootstraps PostgreSQL, applies schema and idempotent CSV seed, builds/starts the active stable slot (`chirp-a` running `v1`), configures Nginx at `100/0`, deploys Mission Control (`127.0.0.1:9090`), and atomically initializes `/var/lib/chirp-deploy/state.json` if absent. Re-running `00_bootstrap.yml` preserves live slot state and creates zero duplicate database rows.

### 2. Automated Canary Deployment (`playbooks/site.yml`)

```bash
# Deploy regression canary (expected: SLA FAIL -> automatic ROLLED_BACK)
ansible-playbook playbooks/site.yml -e app_mode=v2_buggy --ask-become-pass --ask-vault-pass

# Deploy optimized canary (expected: SLA PASS -> 10% observation -> progressive ramp -> PROMOTED)
ansible-playbook playbooks/site.yml -e app_mode=v2_fast --ask-become-pass --ask-vault-pass

# A/A calibration (same v1 build in both slots)
ansible-playbook playbooks/site.yml -e app_mode=v1 -e build=v1 --ask-become-pass --ask-vault-pass

# Optional: skip intermediate 30/50/70/90 ramp steps (10% observation -> 100% cutover)
ansible-playbook playbooks/site.yml -e app_mode=v2_fast -e promotion_step=100 --ask-become-pass --ask-vault-pass
```

### State Machine Lifecycle & Recovery Semantics

Shared phase enum across Ansible, `/var/lib/chirp-deploy/events.jsonl`, and Mission Control:

`IDLE` -> `PREFLIGHT` -> `CANARY_DEPLOY` -> `CANARY_HEALTH_CHECK` -> `BASELINE_WARMUP` -> `CANARY_WARMUP` -> `BASELINE_BENCHMARK` -> `CANARY_BENCHMARK` -> `SLA_EVALUATION` -> `CANARY_OBSERVATION` (90/10 + Nginx log 5xx check) -> `PROMOTING` (progressive ramp + 0/100 cutover + atomic `state.json` flip + drain pause) -> `PROMOTED`.

**Failure & Rollback Handling:**
- **Failure before any traffic shift** (e.g., canary health check fails, or k6 fails / misses sample floor -> `INVALID`): transitions directly to `ABORTED` without modifying Nginx or `state.json`.
- **Valid SLA `FAIL` or observation/ramp failure**: enters the resilient `rescue` block (`ROLLING_BACK`), independently attempting each recovery step (`ignore_errors: true` + `register`):
  1. Render stable-only (`100/0`) Nginx config.
  2. Validate with `nginx -t`.
  3. Gracefully reload Nginx.
  4. Verify stable slot `/health` and identity headers (`X-Deploy-Slot`, `X-App-Version`).
  5. Atomically persist resulting traffic state to `state.json`.
- A final `assert` checks all recovery steps: if traffic restoration and stable health both succeed, the outcome is **`ROLLED_BACK`**; if any recovery step fails, Mission Control receives **`FAILED`** and the play fails loudly (never falsely reporting `ROLLED_BACK`).
- The `always` block stops the availability probe cleanly, prints the zero-downtime probe summary, and releases `/var/lock/chirp-deploy.lock`.

---

## Mission Control Dashboard

Open `http://127.0.0.1:9090` in a browser (works fully offline using vendored `dashboard/static/vendor/chart.umd.js`):
- Live deployment phase badge, stable/canary slot cards, build & `APP_MODE`.
- Traffic distribution doughnut chart and baseline vs. canary latency comparison bar chart (`p95`/`p99` per operation).
- Active SLA thresholds and evaluation result.
- Live tweet feed proxied through Nginx (`GET /api/live-feed`) showing the serving `X-App-Version` and `X-Deploy-Slot`.
- Durable audit event history persisted to `/var/lib/chirp-deploy/events.jsonl` and reconstructed alongside `/var/lib/chirp-deploy/state.json` across restarts.
- `POST /api/event` enforces constant-time Bearer token validation (`DASHBOARD_TOKEN`). `notify_dashboard.yml` uses a 3-second timeout and `failed_when: false`, so Mission Control downtime logs a warning and never blocks or rolls back a deployment.

---

## Testing & Full 13-Scenario Validation Matrix

### Unit Tests (Go)

```bash
(cd app && go test -v -race ./...)
(cd dashboard && go test -v -race ./...)
```

### Automated Phase 8 Validation Matrix

Run all 13 scenarios from `AGENT.md` Section 12.4 plus aggregate zero-downtime probe verification:

```bash
./scripts/verify_phase8.sh
```

| # | Scenario | Expected Result |
|---:|---|---|
| 1 | Bootstrap fresh environment | All services operational, `state.json` initialized (`chirp-a` / `v1`, `100/0`) |
| 2 | Deploy `v2_buggy` | Timeline SLA `FAIL` and automatic `ROLLED_BACK` to stable slot |
| 3 | Deploy `v2_fast` | SLA `PASS`, 10% observation, progressive ramp, `PROMOTED`, slot flipped |
| 4 | A/A: same `v1` build in both slots | `PASS`; validates calibrated latency tolerance |
| 5 | Deploy again after promotion | Targets newly inactive slot; active stable slot PID never restarted |
| 6 | Canary health check fails before traffic shift | `ABORTED`; stable traffic unchanged |
| 7 | k6 fails or sample floor is missed | `INVALID` / `ABORTED`; never `PASS` |
| 8 | Nginx configuration invalid | `nginx -t` fails; previous working `chirp.conf` preserved byte-for-byte |
| 9 | Failure during `rescue` | Final outcome `FAILED`, never falsely `ROLLED_BACK` |
| 10 | Mission Control unavailable during deploy | Deployment continues, warning logged, state reconstructed on restart |
| 11 | Concurrent deployment attempt | Second run fails preflight (`flock`) without altering traffic |
| 12 | Continuous availability probe during deploy | `0` non-2xx responses and `0` connection errors across all runs |
| 13 | Re-run bootstrap | Idempotent: identical DB counts, no duplicates, healthy services |

---

## Expected Demonstration Sequence

1. **Initial State:** Run `playbooks/00_bootstrap.yml`. Show PostgreSQL populated with seed tweets, `chirp-a` serving `v1` at `100/0`, and Mission Control at `http://127.0.0.1:9090`.
2. **Deploy Regression Canary (`v2_buggy`):** Run `playbooks/site.yml -e app_mode=v2_buggy`. Observe baseline benchmark, isolated canary benchmark showing ~55 ms timeline p95 regression, SLA `FAIL`, automatic rollback to `100/0`, and 0 probe errors.
3. **Deploy Optimized Canary (`v2_fast`):** Run `playbooks/site.yml -e app_mode=v2_fast`. Observe timeline p95 drop from ~2.1 ms (`v1`) to ~0.6 ms (`v2_fast`), SLA `PASS`, 90/10 observation, progressive ramp, promotion to `100%`, and atomic stable-slot flip in `state.json`.
4. **Deploy Again After Promotion:** Run `playbooks/site.yml -e app_mode=v2_fast -e build=v2_fast_r2`. Observe Ansible targeting the opposite inactive slot without restarting the active stable service.
5. **Zero-Downtime Verification:** Inspect `k6_probe.json` under `/var/lib/chirp-deploy/runs/<deploy_id>/` and confirm `non_2xx_responses: 0`, `connection_errors: 0`, and `zero_downtime_passed: true`.

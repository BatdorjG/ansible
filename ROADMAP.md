# Canary Deployment Project — Roadmap Checklist

> Architecture & requirements reference: [AGENT.md](./AGENT.md)

## Phase 0 — Environment & Repo Scaffolding
- [x] Install `go`, `docker`, `python3`, `ansible`, `nginx`, `k6`
- [x] Initialize git repository and create `.gitignore` (ignore `data/seed_tweets.csv`, `.env`, vault pass files, binaries)
- [x] Create `requirements.yml` and install Ansible collections (`community.docker`, `community.postgresql`)
- [x] Create `ansible.cfg`, `inventory/hosts.yml`, `group_vars/all.yml`, `.env.example`, `data/.gitkeep`
- [x] Write `scripts/extract_seed.py` (reproducible extraction + documented provenance/transforms)
- [x] Create Ansible Vault secrets for `DB_PASSWORD` and `DASHBOARD_TOKEN`

## Phase 1 — PostgreSQL, Schema & Idempotent Seeding
- [x] Create `docker-compose.yml` (Postgres `:5432`, healthcheck, `max_connections >= 100`, volume)
- [x] Create `app/schema.sql` (`users`, `tweets`, baseline indexes)
- [x] Write staging table + idempotent `\copy` import SQL (`docker compose exec -T`)
- [x] Verify double-import produces identical counts and zero duplicates

## Phase 2 — Chirp Go Backend (`app/`)
- [x] Initialize `app/go.mod` and implement `config.go`, `database.go` (explicit pool limits, context-aware)
- [x] Implement `repository.go` with `v1` (JOIN), `v2_buggy` (N+1 + `BUGGY_PER_QUERY_DELAY`), and `v2_fast` (code-only optimization)
- [x] Implement `middleware.go` (`X-App-Version`, `X-Deploy-Slot`, structured logging without secrets)
- [x] Implement `handlers.go` (`/health`, `/api/timeline`, `/api/search`, `POST /api/tweets` with `usr_<uuidv7>`)
- [x] Implement `main.go` (`net/http` timeouts + `SIGTERM` graceful shutdown)
- [x] Write & pass unit/integration tests (`go test ./...`)

## Phase 3 — Nginx Slot-Based Routing (Prototype)
- [x] Configure slot upstreams (`chirp_a` `:8081`, `chirp_b` `:8082`) without ever using `weight=0`
- [x] Add trusted-source-only `X-Canary` (`never` | `always` | `auto`) routing and edge stripping
- [x] Add custom access log format (upstream address, status, request/upstream response times) & `keepalive_timeout 5s`
- [x] Verify `nginx -t`, graceful reload, 100/0, 90/10, and header routing manually

## Phase 4 — Grafana k6 Benchmarks & Availability Probe (`loadtest/`)
- [x] Write `loadtest/chirp_load.js` (75/20/5 mix, `warmup` + `measure` scenarios, `op:*` tags, `handleSummary` JSON)
- [x] Write `loadtest/availability_probe.js` (`CANARY_MODE=auto`, JSON summary of non-2xx & connection errors)
- [x] Run A/A calibration (`v1` vs `v1`) and record calibrated tolerance
- [x] Verify `v2_buggy` regresses clearly on `op:timeline` p95/p99 and `v2_fast` meets SLA

## Phase 5 — Mission Control Dashboard (`dashboard/`)
- [x] Vendor Chart.js locally (`dashboard/static/vendor/chart.umd.js`)
- [x] Implement `dashboard/go.mod`, `main.go` (`127.0.0.1:9090`), `state.go`, `handlers.go`
- [x] Enforce constant-time Bearer auth + strict phase/SLA enum validation on `POST /api/event`
- [x] Persist audit history to `/var/lib/chirp-deploy/events.jsonl` and reconstruct `/api/state` on restart
- [x] Implement `/api/live-feed` proxy through Nginx (`:8080`) with `X-App-Version` & `X-Deploy-Slot`
- [x] Build single-page vanilla JS + Chart.js UI (`dashboard/static/index.html`)
- [x] Write & pass dashboard tests (`go test ./...`)

## Phase 6 — Ansible Roles & Bootstrap (`roles/`, `playbooks/00_bootstrap.yml`)
- [x] Implement `roles/postgres_db` (Compose lifecycle, health wait, schema, idempotent seed)
- [x] Implement `roles/app_deploy` (binary deploy per slot, `0600` `EnvironmentFile`, `no_log: true`, systemd unit)
- [x] Implement `roles/load_balancer` (Jinja2 Nginx config, `nginx -t`, graceful reload, drain wait)
- [x] Implement `roles/mission_control` (binary deploy, `0600` `EnvironmentFile`, systemd unit)
- [x] Write `playbooks/00_bootstrap.yml` with atomic initial `state.json`
- [x] Verify syntax check and idempotent double-run of `00_bootstrap.yml`

## Phase 7 — Ansible Canary State Machine (`playbooks/site.yml` & `playbooks/tasks/`)
- [ ] Implement `acquire_deploy_lock.yml` & `release_deploy_lock.yml` (`flock`)
- [ ] Implement `load_deployment_state.yml` & `persist_deployment_state.yml` (atomic rename)
- [ ] Implement `set_nginx_weights.yml` & `notify_dashboard.yml` (best-effort, `failed_when: false`)
- [ ] Implement `run_benchmark.yml` (non-root k6, benchmark POST cleanup, role-named artifacts)
- [ ] Implement `evaluate_sla.yml` (sample floor validity -> `INVALID`/`ABORTED`, per-op p95/p99 + error delta)
- [ ] Assemble `playbooks/site.yml` (`PREFLIGHT` -> `PROMOTED`, resilient `rescue` with `ROLLED_BACK` vs `FAILED`, `always` cleanup)

## Phase 8 — Full Validation Matrix & Documentation
- [ ] Verify all 13 deployment test scenarios from `AGENT.md` Section 12.4
- [ ] Verify continuous availability probe records 0 non-2xx and 0 connection errors
- [ ] Write `README.md` (setup, env vars, Vault, A/A calibration, `BUGGY_PER_QUERY_DELAY` disclosure, workflows, demo)

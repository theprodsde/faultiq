# Development Guide

Day-to-day workflow for working on FaultIQ. For contribution rules see
[CONTRIBUTING.md](CONTRIBUTING.md); for system design see
[docs/architecture.md](docs/architecture.md); for the full local demo see
[docs/LOCAL_DEMO.md](docs/LOCAL_DEMO.md).

> Commands below are taken from the code, `docker-compose.yml`, and
> `.env.example` as of this writing. The single-service commands were
> cross-checked against each service's env-var defaults but not executed
> end-to-end for this doc — if one drifts, fix it here in the same PR.

## Prerequisites

- Go 1.24+ (each service is its own module under `services/<name>/`)
- Node 18+ (frontend)
- Docker + Docker Compose v2 (infrastructure and the full stack)

```bash
cp .env.example .env   # defaults work for local dev
docker compose up --build
# First build ~6 min (13 images + Keycloak realm import);
# later boots ~60-90s. UI: http://localhost:4001 (super / superpass)
```

## Running a single service locally

Start only the infrastructure in Docker, then run the service you are
changing with `go run .` so you get fast rebuilds and local logs:

```bash
docker compose up -d neo4j postgres redis keycloak graph-manager
```

Host ports differ from container ports (see the service map below):
Postgres is on host `5434`, Redis on host `6380`.

```bash
# detection-engine (no host port; health/metrics on :8084 inside the container)
cd services/detection-engine
PG_DSN="postgres://postgres:postgres@localhost:5434/faultiq?sslmode=disable" \
GRAPH_MANAGER_URL="http://localhost:8086" \
REDIS_ADDR="localhost:6380" \
go run .
```

`GRAPH_MANAGER_URL` is a **base URL** — services append `/api/v1/graphs`
themselves. Do not include the path.

```bash
# graph-manager (Neo4j-backed topology store)
cd services/graph-manager
NEO4J_URI="bolt://localhost:7687" NEO4J_USER="neo4j" NEO4J_PASS="<see .env>" \
go run .

# rca-ranker (stateless scorer)
cd services/rca-ranker
RCA_RANKER_PORT=":8087" go run .
curl localhost:8087/health

# onboarding-worker (needs Postgres, Redis, graph-manager)
cd services/onboarding-worker
PG_DSN="postgres://postgres:postgres@localhost:5434/faultiq?sslmode=disable" \
REDIS_ADDR="localhost:6380" \
GRAPH_MANAGER_URL="http://localhost:8086" \
SERVICE_MAP_FILE="../../scripts/service-map.yaml" \
go run .
# Set ONBOARDING_BOOTSTRAP=false to stop it seeding an empty graph.

# health-poller (polls demo-services, posts signals)
cd services/health-poller
SERVICE_MAP_FILE="../../scripts/service-map.yaml" \
SIGNAL_INGESTION_URL="http://localhost:8085/api/v1/signals" \
POLL_INTERVAL_SECONDS=30 \
go run .

# frontend
cd frontend && npm ci && npm run dev
```

Every other service follows the same pattern: check its `main.go` for the
env vars it reads (they all have compose-network defaults like
`redis:6379` / `http://graph-manager:8086`, which you override with the
host ports above), then `go run .` from its directory.

## Service communication map

Sync = HTTP request/response. Async = Redis pub/sub channels and the
`onboarding_jobs` list.

| Service | Host port | Talks to | How |
|---|---|---|---|
| frontend | 4001 | api-gateway | HTTP (browser) |
| api-gateway | 8080 | Keycloak (8081), Postgres, Redis, graph-manager | HTTP + publishes `signals`, `incident_events`, `deployment_events`; `RPUSH onboarding_jobs` |
| signal-ingestion | 8085 | Redis | publishes `signals`; subscribes `incident_events` + `signals` for SSE |
| detection-engine | — (8084 internal) | graph-manager, rca-ranker, recommendation, code-indexer, Postgres, Redis | subscribes `signals` + `deployment_events`; publishes `incident_events` |
| graph-manager | 8086 | Neo4j (7474/7687) | HTTP API `/api/v1/graphs/...` |
| rca-ranker | 8087 | — | stateless HTTP `POST /rank`, `GET /health` |
| recommendation | 8090 | — | HTTP SOP playbooks |
| onboarding-worker | — | graph-manager, Postgres, Redis | `BLPOP onboarding_jobs`; writes nodes/edges to graph-manager |
| health-poller | — | demo-services, signal-ingestion | polls health URLs, POSTs signals |
| demo-services | 8091 | — | configurable mock health endpoints (demo only) |
| code-indexer | 8092 | graph-manager, Postgres | HTTP; links faults to commits |
| k8s-connector | 8093 | Kubernetes API | HTTP discovery |
| otel-receiver | 4318 | graph-manager, signal-ingestion | OTLP/HTTP traces in |
| keycloak | 8081 (container 8080) | Postgres | OIDC/JWT issuer |
| postgres | 5434 (container 5432) | — | incidents, projects, SOP state |
| redis | 6380 (container 6379) | — | pub/sub + job list + dedup keys |

Key env vars (full list in `.env.example` and
[docs/ENVIRONMENT_VARIABLES.md](docs/ENVIRONMENT_VARIABLES.md)):
`PG_DSN`, `REDIS_ADDR`, `GRAPH_MANAGER_URL`, `RCA_RANKER_URL`,
`SERVICE_MAP_FILE`, `NAMESPACE`, `ONBOARDING_BOOTSTRAP`. Public host
ports are overridable via the `*_PUBLIC_PORT` variables; browser-facing
URLs are derived from them, so change the port variable, not the URL.

## Debugging: tracing a signal through the system

A fault travels: health-poller (or a manual POST) → signal-ingestion →
Redis `signals` → detection-engine (BFS over the graph, evidence
accumulation, SOP phase transitions) → Redis `incident_events` →
api-gateway / signal-ingestion SSE → frontend.

```bash
docker compose ps                       # who is unhealthy?
docker compose logs -f detection-engine # BFS, phase advances, reasoning logs
docker compose logs -f signal-ingestion onboarding-worker
curl localhost:8087/health              # rca-ranker
curl "localhost:8086/api/v1/graphs/namespaces"   # graph-manager: seeded?
curl "localhost:8086/api/v1/graphs?namespace=payments-platform:prod"
```

Where to look when it stalls:

- **No graph / no detection on a fresh stack** — onboarding-worker seeds
  the demo service map only when the graph is empty
  (`bootstrapDemoGraph`); check its logs for "empty graph detected" or
  "bootstrap skipped". `ONBOARDING_BOOTSTRAP=false` disables seeding.
- **Incident stuck in DETECTING/NARROWING** — phases advance on
  accumulated evidence: DETECTING → NARROWING on first evidence,
  NARROWING → CONFIRMED → TRIAGING once the top candidate clears the
  confidence threshold (0.35). Detection-engine logs the score breakdown
  at confirmation. One signal is usually not enough — the health-poller
  sends more every `POLL_INTERVAL_SECONDS` (default 30s).
- **Graph shows no nodes** — onboarding job did not land: check
  onboarding-worker logs, then re-import via the UI or
  `POST /api/v1/projects/onboarding/import` (tenant_admin).
- **401s in the UI** — Keycloak token expiry; refresh / re-login. Realm
  sanity: `curl localhost:8081/realms/faultiq/.well-known/openid-configuration`.
- **rca-ranker crash-looping on Docker/macOS** — known SIGSEGV, see
  [docs/KNOWN_ISSUES.md](docs/KNOWN_ISSUES.md); the `GODEBUG` workaround
  is already set in `docker-compose.yml`.

Logs are stdlib `log` to stdout everywhere — `docker compose logs` is the
whole story, no log files to hunt for.

## Common tasks

### Adding a signal source

Signals are JSON on the Redis `signals` channel, normally via
signal-ingestion (`POST /api/v1/signals`). A new source either POSTs
there (preferred — validation and SSE fan-out come free) or publishes the
same shape directly. The shape is the `Signal` struct in
`services/detection-engine/main.go` (`service`, `statusClass`,
`errorRate`, `latencyP95`, `namespace`/`projectId`, `timestamp`, …).
If the emitter knows the graph namespace, send `namespace` — it is
authoritative and skips the project lookup. Add tests next to the
handler you touch (see `services/signal-ingestion/handler_test.go`).

### Adding a SOP phase

Phases are the `Phase` constants in `services/detection-engine/main.go`
(DETECTING → NARROWING → CONFIRMED → TRIAGING → FIXING → VERIFYING →
RESOLVED). Evidence-driven transitions live in the pure
`nextEvidencePhase` rule — extend it and its table test in
`detection_coverage_test.go`. Transitions must go through
`advancePhase`, which does the compare-and-swap update, audit row,
metrics, and `incident_events` publish in one place; do not update
`incidents.phase` directly. Phases after TRIAGING are driven by SOP step
execution in the api-gateway, so a new phase usually needs a matching
step handler there and a frontend label.

### Adding a graph algorithm

Traversal lives in `services/detection-engine/detection.go`
(`DetectSuspects` BFS, `DetectSuspectsWeighted` Dijkstra over reverse
edges). New algorithms should be pure functions over `*Graph` +
reverse edges — no Redis/Postgres — so they are unit-testable like the
existing ones in `detection_test.go` / `detection_coverage_test.go`.
Watch the two conventions: healthy (`2xx`) nodes prune their subtree
except at depth 0, and weighted-traversal edge cost is the edge's
`successRatio` (unreliable edges are *cheaper* to traverse = more
suspicious, so their callers rank first).

### Adding a service

See "Adding a New Service" in [CONTRIBUTING.md](CONTRIBUTING.md):
`services/<name>/` with `main.go` + `go.mod`, non-root Dockerfile,
compose entry with healthcheck and resource limits. Also add it to the
CI build/test loops — note `.github/workflows/ci.yml` lists services
explicitly, so a new service is not built or tested until it is added
there.

## Testing strategy

- **Unit tests** live beside the code (`*_test.go`, same package) and
  must not need Docker, Redis, or Postgres — use `httptest` fakes for
  neighbouring services (see `services/onboarding-worker/bootstrap_test.go`)
  and pure-function seams for state machines. Run per service:
  ```bash
  cd services/detection-engine && go test ./... -race
  cd services/rca-ranker && go test ./... -race
  cd services/onboarding-worker && go test ./... -race
  cd services/api-gateway && go test ./... -race
  cd services/signal-ingestion && go test ./... -race
  ```
  CI runs build for all Go services, `-race` tests for
  detection-engine, api-gateway, rca-ranker, and signal-ingestion, plus
  a migrations apply/re-apply check and the frontend type check.
- **Integration tests** exercise a real boundary against a fake
  neighbour (e.g. service map → graph-store writes) but still run in
  plain `go test`. Anything needing a live Postgres/Redis/Neo4j belongs
  in the e2e layer, not `go test`.
- **End-to-end** needs the full stack: `bash scripts/test-e2e.sh`
  (see [docs/LOCAL_DEMO.md](docs/LOCAL_DEMO.md) for the manual demo flow
  it automates).
- **Frontend**: `cd frontend && npx tsc --noEmit`.

Write the failing test first for bug fixes, and assert behaviour
(ordering, payload shape, state transition), not just that code ran.

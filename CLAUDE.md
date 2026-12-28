# deploy-core

Server side of **deploy**: a light alternative to Dokploy/Coolify, without Swarm, for ops who run a few servers without high availability.

The UI lives in a separate repository ([deploy-ui](https://github.com/leapso/deploy-ui), cloned as `../ui`) and only calls this API.

## Principles

- **One deploy-core = one server, isolated.** It knows nothing about other servers: no manager, no cluster, no network between servers. High availability, if any, is built by the user (same service on two servers + a load balancer in front).
- **Go**, single static binary, light on RAM/CPU, installed by a script + systemd service.
- Drives **Docker** (official SDK, standalone containers, never Swarm) and **Caddy** (dedicated container, driven through its admin API).
- Local state in **SQLite**.
- **REST API** + WebSocket/SSE for live data (logs, stats). Authentication by **API key**. Any client must be able to use it: this program does not know about the UI.

## API contract

- `api/openapi.yaml` is **the source of truth** between core and ui. The UI generates its client from this file.
- `API.md` summarizes principles and decisions: keep it up to date. Its route list is generated (`make docs`).
- Order of a change: spec, then `internal/api/routes.go`, then `internal/core`. `make test` fails if the spec, the code and `API.md` disagree.
- No template route: templates live in the interface.
- **Contract version** (`info.version` of `openapi.yaml`, "major.minor"): raise the minor when something is added, the major when something is removed or changes meaning. `make contract` checks it; the interface and Deploy refuse to work together from that number.
- Routes marked `stable` in `routes.go` serve to update an incompatible server: never break them.

## Model

- **Project = one `compose.yaml`**. Its services are those of the file; the form and the YAML editor change the same text.
- Settings specific to Deploy live in `x-deploy` (`domains`, `redirects`, `auto`, `git_account`, `strategy`).
- **Nothing hidden**: no nested service, secret alias or start across projects.
- **Saving is not deploying** (table in `API.md`).
- A database is a service like any other, recognized by its image: PostgreSQL, MySQL, MariaDB, MongoDB, Redis.
- Build: `dockerfile` only.
- No accounts or roles here: the key gives access to everything, the interface enforces roles.

## Code rules

- **English everywhere**: names, comments, messages, tests, documentation. The project is open source.
- Every long operation is a job (`StartJob`) with steps, log, locks and cancellation.
- Every change to the compose file goes through `editCompose` / `saveLocked`; do not compare the project revision for a change that only touches one service.
- A failure brings the previous state back online. Volumes are never deleted without being named.
- Error messages can be shown as they are, without jargon; say "server" or "Deploy", never "core". The interface translates them from the English text: after adding or changing one, run `npm run check:i18n` in `../ui`.
- Tests: `make test` (fast) and `make test-integration` (every route, isolated Docker).

## Out of scope
Multi-server on this side, single entry point, Dokploy import, Railpack, notifications (sent by the interface from `/events`).

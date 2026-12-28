# deploy-core

Server side of **deploy**: a single Go binary that drives **Docker** (standalone containers, never Swarm)
and **Caddy** (automatic HTTPS) on **one server**, and exposes a REST + SSE API protected by an API key.

- Summary of the API and decisions: [`API.md`](API.md).
- Full contract: [`api/openapi.yaml`](api/openapi.yaml) (source of truth).
- Interactive documentation (Swagger): `http://localhost:7070/docs`.
- Scope and principles: [`CLAUDE.md`](CLAUDE.md).

## Development

Requirements: Go ≥ 1.27, Docker (Docker Desktop, OrbStack or a Linux daemon),
`git` on the machine (services built from a repository). The `docker compose` plugin is not needed.

```bash
make run          # builds and runs Deploy, data in ./data, API on :7070
make test         # unit tests and API contract (no Docker)
make test-integration   # every route, on an isolated Docker deleted at the end (KEEP=1 to keep it)
make docs         # route list of API.md, from api/openapi.yaml
make build-linux  # bin/deploy-core-linux-{amd64,arm64} (static, no cgo)
```

On first start, Deploy:

1. creates `./data/` (`deploy.db` and `logs.db` in SQLite, `secret.key` encryption key, `api-key`);
2. generates an **API key**, prints it once in the logs and writes it to `./data/api-key` (mode 600);
3. creates the **`deploy-caddy`** container (image `caddy:2-alpine`, host ports 80/443).
   If the ports are taken, the API starts anyway and retries in the background
   (or use `--http-port 8080 --https-port 8443`).

Quick try:

```bash
K=$(cat data/api-key); B=http://localhost:7070/v1
curl -s $B/health
curl -s -H "Authorization: Bearer $K" -X POST "$B/projects?deploy=true" -d '{
  "name": "demo",
  "compose": "services:\n  web:\n    image: nginx:alpine\n    x-deploy:\n      domains: [\"http://test.localhost:80\"]\n"
}'
curl -H 'Host: test.localhost' http://localhost        # nginx page served through Caddy
```

## Installing on a Linux server

```bash
# 1. Docker must be installed and running (https://docs.docker.com/engine/install/).
# 2. Copy the binary
sudo install -m 0755 bin/deploy-core-linux-amd64 /usr/local/bin/deploy-core
# 3. systemd service
sudo cp packaging/deploy-core.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now deploy-core
# 4. Get the API key
sudo cat /var/lib/deploy-core/api-key        # or: journalctl -u deploy-core | grep "API key"
```

Open ports **80/443** (Caddy). Port **7070** (API) must only be reachable by the backend of the
interface: firewall by IP, SSH tunnel or WireGuard. The API is not served over TLS.

Changing the API key: `POST /v1/server/api-key/rotate` (the old one still works for 10 minutes), or on the
server, cutting off the old one immediately:

```bash
sudo deploy-core rotate-key            # --data-dir if not the default
```

## Publishing a version

[`release.yml`](.github/workflows/release.yml) checks each push. A tag also publishes a GitHub release with the
binaries, `checksums.txt` (read by `install.sh`) and `latest.json` (read by the Updates page).

On GitHub: **Releases → Draft a new release**, create the tag `v0.2.0` on `main`, write the notes, publish.
Or from a terminal:

```bash
git tag -a v0.2.0 -m "- New: …
- Fixed: …"
git push origin v0.2.0
```

- Notes: text of the release, otherwise message of the tag, otherwise list of the commits. The Updates page gives a label
  to the lines `- New: …`, `- Added: …`, `- Improved: …`, `- Fixed: …` and `- Security: …`.
- The release stays a pre-release while its files are built. If the build fails, it is never offered to servers.
- Notes changed afterwards do not reach the Updates page: run the workflow of the tag again.
- `v0.2.0-rc1` publishes a pre-release, never offered to servers.
- `scripts/release.sh v0.2.0` prepares the same files in `dist/`, without publishing anything.

### Contract with the interface

The interface is published separately. `info.version` of [`api/openapi.yaml`](api/openapi.yaml) decides whether both can
work together, whatever their own versions:

| Change of the API | Contract | Effect |
|---|---|---|
| none | same | both sides are updated in any order |
| something added | `1.4` → `1.5` | servers are updated first, then the interface |
| something removed or changed | `1.4` → `2.0` | the interface is updated first, then the servers |

- `make contract` compares the file with the last published version and refuses a number that was not raised. The workflow
  runs it at each push: it cannot be forgotten. A change of behavior that the file does not show remains yours to report.
- After a change of contract, publish deploy-core first, then deploy-ui: its workflow refuses the other order.

## Configuration

Flags (or environment variables) of `deploy-core serve`:

| Flag | Env | Default | Purpose |
|---|---|---|---|
| `--listen` | `DEPLOY_LISTEN` | `:7070` | API address |
| `--data-dir` | `DEPLOY_DATA_DIR` | `/var/lib/deploy-core` (Linux), `./data` (elsewhere) | local state |
| `--http-port` / `--https-port` | `DEPLOY_HTTP_PORT` / `DEPLOY_HTTPS_PORT` | `80` / `443` | host ports of Caddy |
| `--acme-email` | `DEPLOY_ACME_EMAIL` | — | e-mail of the Let's Encrypt account |
| `--caddy-image` | `DEPLOY_CADDY_IMAGE` | `caddy:2-alpine` | proxy image |
| `--cors-origins` | `DEPLOY_CORS_ORIGINS` | — | CORS origins (comma separated); empty = off |
| `--public-ip` | `DEPLOY_PUBLIC_IP` | — | public IPs (server behind a NAT) for the DNS check |
| `--public-url` | `DEPLOY_PUBLIC_URL` | — | public URL of the API, to show webhook URLs (otherwise public IP + port) |
| `--proxy-name` | `DEPLOY_PROXY_NAME` | `deploy-caddy` | name of the Caddy container (several instances on one Docker) |
| `--interface-container` | `DEPLOY_INTERFACE_CONTAINER` | `deploy-ui` | container of the interface installed on this server |
| `--update-url` | `DEPLOY_UPDATE_URL` | — | JSON file describing the latest version (format in `API.md`) |
| `--logs-max-mb` | `DEPLOY_LOGS_MAX_MB` | `2048` | maximum size of the logs kept |
| `--docs` | `DEPLOY_DOCS` | `true` | Swagger on `/docs` |
| `--log-level` | `DEPLOY_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

## How it works

- **One project = one `compose.yaml`**, encrypted in SQLite. `docker compose` is not used: containers
  are created through the Docker SDK.
- **Networks**: one Docker network per project. A service answers to its name there. Projects do not see
  each other, except through a shared network.
- **Deployment**: image → new container → check → Caddy switches over → the old one stops.
  On failure, the old one stays or comes back online.
- **Caddy**: configuration regenerated from SQLite. Its admin API only listens inside its container and is
  called through `docker exec`: no service can reconfigure it.
- **Secrets**: AES-256-GCM with `secret.key`. Without this file, the secrets are lost.
- **Encrypted backups**: readable without the API with
  `DEPLOY_BACKUP_PASSPHRASE='…' deploy-core decrypt-backup < archive.enc > archive`. Keep the passphrase
  (`GET /v1/backups/key`) outside the server.

## Layout

```
cmd/deploy-core/     entry point (serve, rotate-key, decrypt-backup, version)
api/                 openapi.yaml and Swagger, embedded in the binary
internal/api/        routes, SSE, terminal, contract and integration tests
internal/core/       engine: projects, deployments, jobs, databases, backups, metrics, updates
internal/compose/    reading, checking and editing the compose file without losing comments
internal/dockerx/    Docker SDK wrapper
internal/proxy/      Caddy container and its configuration
internal/store/      SQLite and schema
internal/s3/         S3 storage
internal/secrets/    encryption
internal/sysinfo/    machine information and metrics
packaging/           systemd services
scripts/             full test run on an isolated Docker, texts to translate, files of a release
```

## License

Copyright 2026 Leapso. Released under the [Apache License 2.0](LICENSE).

# Deploy API

Summary of what the API does and of the decisions made. Keep it up to date with the project.

- **Full contract**: [`api/openapi.yaml`](api/openapi.yaml), the source of truth.
- **Interactive documentation**: `http://<server>:7070/docs` (Swagger, works offline). `--docs=false` turns it off.
- **The route list below is generated** from `openapi.yaml`.

## Changing the API

1. Change `api/openapi.yaml`.
2. Change the code: `internal/api/routes.go` (route, parameters, types), then `internal/core`.
3. `make docs` refreshes the route list below.
4. `make test` fails if the contract, the code and this file disagree.
5. `make test-integration` exercises every route, plus attacks, on an isolated Docker.

## Principles

- **One API per server.** It knows neither the other servers nor the accounts.
- **API key** on every route (`Authorization: Bearer …`), except `/health` and `/hooks/{token}`. On the machine itself, the `deploy.sock` file of the data directory gives the administrator access without a key.
- **Accounts and roles**: handled by the interface alone. For the API, the key gives access to everything.
- **Author**: the `X-Deploy-Actor` header (URL-encoded) gives the name shown in the history.
- **Errors**: `{status, code, message, details}`. `code` is stable, `message` can be shown to people, `details` names the field and the YAML line.
- **Language**: every text returned by the API is in English. The interface translates it.
- **Lists**: `{items, nextCursor}`. `after=<nextCursor>` returns what follows.
- **Jobs**: a long operation answers `202` with a job. `GET /jobs/{id}/stream` follows it live, `POST /jobs/{id}/cancel` cancels it. A service that is already busy answers `409 busy`.

## Project and compose file

- **One project = one `compose.yaml`.** The form and the YAML editor change the same file. Unknown keys are kept, with a warning.
- Settings specific to Deploy live in `x-deploy`: `domains`, `redirects`, `auto`, `git_account`, `strategy`.
- `git_account`: ID of the account that reads a private repository (`GET /git/accounts`). An unknown one is refused. Without it, a deployment tries the connected account named in the address (`github.com/<account>/…`), then public access, then the other accounts of the same Git server; the log names the one used.
- `domains: ["www.example.com:3000"]`: automatic HTTPS. `"http://www.example.com:3000"`: without HTTPS, for a proxy in front that already provides it (Cloudflare tunnel…): the service still receives `X-Forwarded-Proto: https`.
- **Shared variables**: `${NAME}` in the compose file. A single `$` is written `$$`.
- `depends_on` only applies to services of the same project. Two projects talk through a shared network.
- Docker names: container `<project>-<service>-<6 characters>`, volume `deploy-<project>-<volume>`. Inside the project, a service answers to its name.

## Saving and deploying

| Action | Settings used | Code or image |
|---|---|---|
| Save | – | nothing moves |
| `deploy=true` or `POST /projects/{id}/deploy` | saved | the live ones |
| `POST /services/{id}/deploy` | saved | the latest |
| Git push, webhook | live | the latest |
| Going back to a version | live | those of the chosen version |

- The new version is started, checked, then replaces the old one. If it fails, the old one stays online.
- With a server port or a writable volume, the old one is stopped first, then started again on failure.
- Without a health check, a service is considered ready once it holds for 5 seconds.
- A service removed from the compose file is deleted at the next deployment. Its volumes stay.

## Databases

- PostgreSQL, MySQL, MariaDB, MongoDB and Redis, one container per database.
- **Version change**: backup if a routine exists, copy to a new volume, check, switch. Automatic rollback on failure. The old volume is kept.
- MySQL and MongoDB go through versions one by one.

## Backups

- Database (dump), volume, server folder or Deploy configuration, to an S3 storage.
- Encrypted by default. **Keep the passphrase (`GET /backups/key`) outside the server.** Without the API: `deploy-core decrypt-backup`.
- The last successful backup is always kept, even past the chosen retention.
- Before a restore, the current data is backed up (unless `safetyBackup: false`).
- The configuration is restored while Deploy is stopped.

## Ports and firewall

- **ufw is the only reference.** A rule added by hand is read and respected; Deploy only removes what it is asked to close. Its rules carry the comment `deploy`.
- Docker redirects its ports without going through ufw. Deploy therefore applies the same rules to that traffic in its nftables table `inet deploy`, read again by `deploy-firewall.service` before Docker starts.
- **Port of a service**: the rule carries the service id (`deploy svc_…`). It is removed when the service is stopped or deleted, and put back when it starts again.
- **Turning on, closing or limiting is done on trial**: without `POST /firewall/confirm` before `confirmUntil` (45 s), or if Deploy stops, the old setting comes back. Confirming over a new connection proves that access holds. Opening a port is immediate.
- SSH cannot be closed, only limited to some addresses.
- `ufw` and `nftables` are required; otherwise `available` is false and `message` tells what to install.

## Cleanup

- Images, build cache, stopped containers and logs. Never volumes, except those named one by one.
- `images` and `containers` take ids to delete only some of them.
- Versions kept for a rollback are not deleted.

## Updates

- `--update-url` points to a JSON file:

```json
{
  "version": "0.2.0",
  "notes": "…",
  "contract": "1.0",
  "assets": { "linux-amd64": { "url": "…", "sha256": "…", "signature": "…" } }
}
```

- The SHA-256 sum is always checked. The ed25519 signature of `version\nsha256` is checked when a key is compiled into the program.
- If the new version does not start, the old one and its database come back unattended.
- The address of the file and of the downloads must use `https` (except on the machine itself).

## Compatibility

- The interface sends `X-Deploy-Contract`: the `info.version` ("major.minor") of the `openapi.yaml` it was built for. It is compared with the one of this program **at every request**.
- Same major, and a minor not above the one of the server: accepted. Otherwise: `409 incompatible_version`, and nothing is run.
- **Always accepted**, to be able to update: `/health`, `/server`, `/jobs/{id}` and its log, `/updates`, `GET /interface`, `/interface/update`, `/git/push`. These routes never change in an incompatible way.
- A version whose contract the calling interface cannot drive is not installable. Nor is an interface that needs a newer server.
- A client that does not send the header is not checked: it follows the contract on its own.

## Security

- **Without a key, nothing is read or changed.** Adding an open route makes `make test` fail.
- **The key gives full control over the server**, like access to Docker. A compose file can mount any folder or be `privileged`: that is the choice of whoever deploys it.
- **The API speaks plain HTTP on `:7070`.** Restrict it to the interface (firewall, private network) or publish it behind an HTTPS proxy.
- A stored secret (registry, Git account, storage) is never returned, nor used against another address: if the address changes, it must be entered again.
- A Git repository is treated as untrusted: `http` and `https` only, no file outside the repository, nothing is executed besides the image build.
- A webhook is protected by its token, checked before the request is read.
- An internal error does not tell its cause to the client: it is in the logs of Deploy.

## What stays in the interface

- Accounts, invitations, roles (Owner, Admin, Member), activity journal.
- List of servers, encrypted keys, last known state of an unreachable server.
- Alerts and notifications. `GET /events?after=` returns what was missed.
- Project and service templates.
- Original version of shared objects: registries, Git accounts, storage. The interface copies them to each server under the same id.
- Receiving GitHub pushes, then forwarded to `POST /git/push`.
- Actions on several servers.
- Translations: messages come out of the API in English.

## Routes

<!-- routes: generated by `make docs`, do not edit by hand -->

123 routes, prefix `/v1`.

### Server

| Route | Purpose |
|---|---|
| `GET /health` | Deploy responds, version. Without a key. |
| `GET /server` | Name, system, public IP, uptime, version, disks (with the estimated date they fill up), number of projects, services and containers, settings. |
| `PATCH /server/settings` | Days of logs and metrics kept, concurrent deployments, versions kept, time zone. |
| `POST /server/restart` | Restarts Deploy, not the services. |
| `POST /server/api-key/rotate` | Creates a new API key; the old one stays valid for 10 min. |
| `GET /server/metrics` | History of CPU, memory, disk, traffic (from, to, step). |
| `GET /metrics/stream` | SSE: live metrics of the server and all services, in a single stream. `event: recent` first: `data` lists the last 30 seconds of the server (`LivePoint`), kept in memory only. Then `event: metrics` every second; `data` is a `Live`. |
| `GET /events` | Event journal from a cursor (after). Nothing is lost if the interface was down. |
| `GET /events/stream` | SSE: the same events live (states, deployments, backups, certificates, restart loops). `event: event`; `data` is an `Event`, `id` its number. After an interruption, `Last-Event-ID` (or `after`) returns what was missed. |

### Projects

| Route | Purpose |
|---|---|
| `GET /projects` | List with the number of services and a summarized state. |
| `POST /projects` | Creates a project, empty or from a compose file. |
| `GET /projects/{id}` | Description, groups, summary of undeployed changes and Git differences. |
| `PATCH /projects/{id}` | Name, description, link to the compose file of a repository. |
| `DELETE /projects/{id}` | Deletes the project. volumes=true also deletes the data. |
| `PUT /projects/{id}/groups` | Visual groups, their order and services. |
| `POST /projects/{id}/start` | Starts the stopped services, in dependency order. |
| `POST /projects/{id}/stop` | Stops everything, in reverse order. |
| `POST /projects/{id}/restart` | Restarts everything. |
| `POST /projects/{id}/deploy` | Deploys the changed services, or those listed. Without a body: applies the saved changes of the changed services, with the code and images already live. `refresh: true` also fetches the latest code and images. |
| `GET /projects/{id}/changes` | Differences between saved and deployed, services concerned. |
| `POST /projects/{id}/changes/revert` | Goes back to the deployed state (compose file and variables). |
| `GET /projects/{id}/env` | Shared variables, masked unless reveal=true. |
| `PUT /projects/{id}/env` | Replaces the shared variables. |

### Compose

| Route | Purpose |
|---|---|
| `GET /projects/{id}/compose` | The YAML and its revision number. |
| `PUT /projects/{id}/compose` | Saves without deploying. Rejected if the revision changed in the meantime. |
| `POST /compose/validate` | Checks a YAML and gives the line of each error. |
| `POST /projects/{id}/import/preview` | Duplicates, suggested new names and each replacement (DB_HOST=db → db-2). |
| `POST /projects/{id}/import` | Imports with the confirmed names and replacements, in a group, then starts. |
| `GET /projects/{id}/git-changes` | Differences between the compose file of the repository and the one of Deploy. |
| `POST /projects/{id}/git-changes/resolve` | Applies or ignores each difference. |

### Services

| Route | Purpose |
|---|---|
| `GET /services` | All services of the server (project, state): state, what they wait for, addresses, CPU, memory, last deployment. |
| `POST /projects/{id}/services` | Creates one or more services: Git, image or database. Each service takes the same fields as `PATCH /services/{id}`, plus `backup` to create its backup routine. `deploy: true` brings them live right away. `dryRun=true` checks names, ports and domains without creating anything. |
| `GET /services/{id}` | Details: configuration, addresses, restarts, available image update, services depending on it. |
| `PATCH /services/{id}` | Changes the settings, the name or the group. Only the fields sent are changed; `null` removes a setting. Renaming updates the `depends_on` of the other services. `deploy=true` applies right away, with the code already live. |
| `DELETE /services/{id}` | Deletes the service. Its volumes stay in the project. |
| `GET /services/{id}/compose` | The YAML block of the service. |
| `PUT /services/{id}/compose` | Replaces this block. Same options as PATCH. |
| `GET /services/{id}/env` | Variables of the service, masked unless reveal=true, with those inherited from the project. |
| `PUT /services/{id}/env` | Replaces the variables of the service. |
| `POST /services/{id}/deploy` | Redeploys with the latest code or image. Also applies the saved settings. Dependencies that are stopped or were never deployed are started first. |
| `POST /services/{id}/start` | Starts. |
| `POST /services/{id}/stop` | Stops. |
| `POST /services/{id}/restart` | Restarts. |
| `GET /services/{id}/metrics` | History of CPU, memory, traffic, requests per minute and 5xx errors. |
| `GET /services/{id}/terminal` | WebSocket: terminal in the container (shell, replica). Binary messages: keyboard to the server, screen to the client. Text message `{"type":"resize","cols":120,"rows":40}`: window size. |
| `GET /services/{id}/webhook` | Token of the deployment webhook. |
| `POST /services/{id}/webhook/rotate` | Changes this token. Useful if the address leaks. |

### Deployments and jobs

| Route | Purpose |
|---|---|
| `GET /deployments` | History of the server, filterable by service or project. |
| `GET /deployments/{id}` | Commit, author, duration, state, live version, related job. |
| `POST /deployments/{id}/rollback` | Brings this version back live with the live settings. |
| `GET /jobs` | Current and past jobs, by type: history of cleanups and updates. |
| `GET /jobs/{id}` | State, steps, duration, result, author. |
| `POST /jobs/{id}/cancel` | Cancels. The live version is not touched. |
| `GET /jobs/{id}/logs` | Full logs. |
| `GET /jobs/{id}/stream` | SSE: live logs and steps. `event: job` on every state change (`Job`), `event: log` for each line (`JobLog`), then `event: end`. Lines already written are sent at the start. |

### Sources: Git and images

| Route | Purpose |
|---|---|
| `GET /git/accounts` | Git accounts known by the server and their state. |
| `PUT /git/accounts/{id}` | Adds or updates an account (GitHub, GitLab, Gitea). The id is chosen by the client. |
| `DELETE /git/accounts/{id}` | Removes the account. |
| `GET /git/accounts/{id}/repositories` | Repositories: search, private or public, last activity. |
| `POST /git/inspect` | Repository of an account or public link: accessible or not, branches, Dockerfile(s), targets, ports, compose file found. |
| `POST /git/push` | Push received by the interface: redeploys all services following this repository and branch. Received by the interface then forwarded to each server. The redeployment keeps the live settings. |
| `POST /hooks/{token}` | Webhook of a single service. Without an API key: the token in the address is enough. Accepts pushes from GitHub, GitLab and Gitea, or an empty body from a CI. A push on another branch is ignored. |
| `POST /images/inspect` | Does the image exist? Deduced name and port. |
| `GET /images/pulls` | Last images pulled and result. |
| `GET /registries` | Registries of the server and shared ones: state, token expiry, quota, services using them. The quota and token expiry are empty when the registry does not provide them. |
| `PUT /registries/{id}` | Adds or updates. The id is chosen by the client. For the same address, the registry of the server goes before the shared one. |
| `DELETE /registries/{id}` | Deletes. Rejected if it is in use. |
| `POST /registries/test` | Tests a form or a registry already saved. |

### Databases

| Route | Purpose |
|---|---|
| `GET /databases/engines` | Engines and versions offered (PostgreSQL, MySQL, MariaDB, MongoDB, Redis). |
| `GET /services/{id}/database` | Host, database, data size, next version. Full URL with reveal=true. |
| `GET /services/{id}/database/upgrade` | Estimated downtime, services affected, space needed. |
| `POST /services/{id}/database/upgrade` | Backup, copy to a new volume, check, switch. Automatic rollback on failure. |

### Domains, volumes, networks

| Route | Purpose |
|---|---|
| `GET /domains` | All domains of the server, state and expiry of the certificate. |
| `POST /domains/{domain}/check` | Checks port 80, DNS and Let's Encrypt, gives the record to create. |
| `GET /projects/{id}/volumes` | Volumes, size, services using them. |
| `POST /projects/{id}/volumes` | Adds a volume to the compose file. |
| `DELETE /projects/{id}/volumes/{name}` | Deletes the volume and its data. Rejected if it is in use. |
| `GET /projects/{id}/networks` | Networks of the project and connected services. |
| `POST /projects/{id}/networks` | Adds an own network or a shared one. |
| `DELETE /projects/{id}/networks/{name}` | Removes the network. Rejected if it is in use. |
| `GET /networks` | Shared networks of the server, with the address of each service (api:8080). |
| `POST /networks` | Creates a shared network. |
| `DELETE /networks/{name}` | Deletes. Rejected if it is in use. |

### Containers

| Route | Purpose |
|---|---|
| `GET /containers` | All containers: origin, image, state, CPU, memory. |
| `GET /containers/{id}` | Image, date, command, ports, volumes, network. |
| `DELETE /containers/{id}` | Deletes a container outside Deploy, volumes kept. |
| `POST /containers/{id}/start` | Starts (outside Deploy). |
| `POST /containers/{id}/stop` | Stops (outside Deploy). Rejected for Caddy and Deploy. |
| `POST /containers/{id}/restart` | Restarts Caddy. Deploy goes through /server/restart. |

### Logs

| Route | Purpose |
|---|---|
| `GET /logs` | Lines paginated by cursor. From newest to oldest, returned in chronological order. `before` and `after` take the `cursor` of a line. |
| `GET /logs/histogram` | Number of lines per time slice and per level. |
| `GET /logs/stream` | SSE: live logs. `event: lines`; `data` is a list of `LogLine`, `id` the cursor of the last one. |
| `GET /logs/download` | Text file of the filtered lines. |

### Backups

| Route | Purpose |
|---|---|
| `GET /backups/summary` | Success rate, stored space, next run. |
| `GET /backups/sources` | Databases and volumes, backed up or not, services to stop for a restore. |
| `POST /backups/sources/ignore` | No longer report these items. |
| `GET /backups/plans` | Routines, last result, space used. |
| `POST /backups/plans` | Creates one or more routines (database, volume, folder, configuration). |
| `PATCH /backups/plans/{id}` | Changes frequency, retention, destination, stopping of the service. |
| `DELETE /backups/plans/{id}` | Deletes the routine. runs=true also deletes its backups. |
| `GET /backups/runs` | Backups made, filterable by service, routine, result. |
| `POST /backups/runs` | Runs now: one routine, several, all, or a service. |
| `POST /backups/runs/{id}/restore` | Restores, backing up the current data first by default. |
| `GET /backups/runs/{id}/download` | Downloads the archive. |
| `GET /backups/destinations` | S3 destinations and space used. |
| `PUT /backups/destinations/{id}` | Adds or updates. The id is chosen by the client. |
| `DELETE /backups/destinations/{id}` | Deletes. Rejected if a routine uses it. |
| `POST /backups/destinations/test` | Tests writing and reading. |
| `GET /backups/key` | Passphrase of the archives. Keep it outside the server: without it, encrypted backups cannot be read if the server is lost. |

### Cleanup and updates

| Route | Purpose |
|---|---|
| `GET /cleanup` | Last scan: images, cache, stopped containers, orphan volumes, logs, by age. |
| `POST /cleanup` | Cleans the chosen items. `items` cleans whole categories; `images`, `containers` and `volumes` name what to delete one by one. An image or a container used again since the scan is kept. |
| `POST /cleanup/scan` | Runs the scan again. |
| `PUT /cleanup/schedule` | Automatic cleanup: frequency, time, items (never volumes). Runs even when the interface is down. |
| `GET /updates` | Installed version, available version, notes. refresh=true checks now. |
| `POST /updates` | Installs a version, goes back to the previous one by itself on failure. |

### Ports and firewall

| Route | Purpose |
|---|---|
| `GET /firewall` | Ports used on the server, by whom, and who can reach them. |
| `PUT /firewall` | Turns ufw on or off. SSH always stays open. Applied on trial: without `POST /firewall/confirm` before `confirmUntil`, the old setting comes back. |
| `PUT /firewall/ports` | Opens a port, limits it to some addresses or closes it. A port published by a service closes when the service is stopped or deleted, and reopens when it starts again. Closing or limiting is applied on trial (`confirmUntil`); opening is immediate. |
| `POST /firewall/confirm` | Keeps the setting on trial. Reaching it proves that access was not cut. |
| `POST /ports/test` | Tries TCP ports of a machine, from this server. |

### Interface installed on the same machine

| Route | Purpose |
|---|---|
| `GET /interface` | Domain, HTTPS and DNS state, version. |
| `PUT /interface` | Changes the domain of the interface. |
| `POST /interface/update` | Replaces the container of the interface with the new version. |

<!-- end of routes -->

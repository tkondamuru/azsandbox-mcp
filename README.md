# azsandbox-mcp
Go MCP server that lets AI agents safely build, deploy and manage containers in a scoped Azure sandbox.
Runs on Azure Container Apps; the image is built in Azure with ACR Tasks (`az acr build`), so no local Docker is needed.

**Status:** milestone 1 — container tools implemented (`list_apps`, `get_app`, `get_app_images`, `swap_image`, `create_app`, `import_public_image`, `tag_image`, `build_image_from_repo`, `get_job`, `get_image`, `get_logs`, plus `echo`/`wait`) and custom-domain tools (`get_domain_verification_id`, `bind_custom_domain`, `get_domain_status`). Implemented and compile-tested locally Dec 9–10, 2026 (`go vet` + `go build` pass, local MCP smoke test lists all 15 tools). Live-verified against TJ's deployed server Dec 10, 2026 via Marley: `echo` (server version `3def9af`), `list_apps` (sandbox RG `rg-azsbx-sandbox`, 0 apps), `build_image_from_repo` + `wait_job` (pata-website `initial-concept`, job `ca3`, Succeeded in ~20s). `create_app`, `swap_image`, `tag_image`, `get_logs` and the domain tools are not yet verified live. See [docs/design.md](docs/design.md).

**Tag rule:** every image, first or new, must always have a tag so it can be tracked. Builds require a versioned tag (`latest` is rejected), swaps are always digest-pinned, and a digest with no tag cannot be deployed until `tag_image` names it.

## Prerequisites
- **Deploying** (Azure Cloud Shell recommended): Azure CLI + PowerShell only. Cloud Shell has both.
- **Running locally** (optional): Go 1.25+ (official build from go.dev).
- A **personal** Azure subscription.

## 1. Build and run locally (optional)
```powershell
go mod tidy
go build ./...
$env:MCP_TOKEN = "local-dev-token-at-least-32-characters-long"
go run ./cmd/server
# in a second terminal:
./deploy/test.ps1 -Url http://localhost:8080 -Token "local-dev-token-at-least-32-characters-long"
```

## 2. One-time Azure setup
```powershell
./deploy/setup.ps1 -AcrName <globally-unique-lowercase-name>
```
Creates the host and sandbox resource groups, ACR, Container Apps environment and a managed
identity, and saves names + a generated bearer token to `.azsandbox.local.json` (gitignored).

## 3. Deploy and test
```powershell
./deploy/deploy.ps1   # az acr build (in Azure) -> Container App (scale to zero), deployed by digest
./deploy/test.ps1     # wake, initialize, tools/list, echo, auth check
```

## Milestone 1 — container tools: configure, deploy, test
One-time (existing setups — new setups get this from `setup.ps1`): grant the
server's identity the narrow roles the container tools need (registry tasks
+ import, the Container Apps environment, the Log Analytics workspace):

```powershell
./deploy/grant-roles.ps1     # safe to re-run
```

`deploy.ps1` sets all the Azure config the tools need as Container App env
vars on every deploy (`AZURE_SUBSCRIPTION_ID`, `AZURE_SANDBOX_RESOURCE_GROUP`,
`AZURE_ACR_NAME`, `AZURE_ACR_RESOURCE_GROUP`, `AZURE_CLIENT_ID`,
`AZURE_LOG_ANALYTICS_WORKSPACE_ID`, `AZURE_CONTAINERAPPS_ENVIRONMENT`,
`AZURE_APPS_IDENTITY_ID`, `AZURE_CONTAINERAPPS_ENVIRONMENT_RESOURCE_GROUP`,
`AZURE_PROTECTED_REPOSITORIES`) — no manual step. Then test:

1. `tools/call list_apps` — should list the sandbox apps (empty is fine if none exist yet).
2. `build_image_from_repo` on a small public repo with a versioned tag, then poll `get_job` until `Succeeded` — it reports the digest.
3. `create_app` from the built image (`app`, `image` repo:tag, `target_port` for the container) — returns the app URL once the first revision is healthy.
4. `swap_image` on a test app to a new `repo:tag` — new revision goes healthy, old revision stays listed in `get_app_images`.
5. `tag_image` to give a digest a new tag; `get_logs` against a real app.

Locally (no Azure): the server still runs with just `MCP_TOKEN`, and the
container tools return a clear error naming the missing env var(s).

## Apps talking to each other (web + Redis + database)
All apps share the Container Apps environment's private network, so they
reach each other **by app name** — no VNet setup, no Azure permissions.

| App | create_app | Others connect with |
|---|---|---|
| Website / API | `transport: http` (default), `target_port` = container port | its `internal_url`, e.g. `https://<app>.internal.<env-domain>` (HTTPS; public apps: `https://<app>.<env-domain>`) |
| Redis | `transport: tcp`, `target_port: 6379` | `<app>:6379` |
| PostgreSQL | `transport: tcp`, `target_port: 5432`, `secrets: {POSTGRES_PASSWORD: ...}` | `<app>:5432` |

Public images come in through `import_public_image` (e.g. `redis:7.4` →
`redis:7.4` in this ACR), then `create_app` runs them. **HTTPS everywhere**:
every HTTP app, public or internal, is HTTPS-only (http:// redirects), and
`create_app` returns the HTTPS `internal_url` other apps should use. Many
HTTP apps can coexist — each has its own name, all on 443. `EXPOSE` in a Dockerfile is only
documentation; the port that matters is `target_port`.

Configuration: Dockerfile `ENV` = image defaults; `create_app` `env_vars` =
per-app settings (override the defaults); `create_app` `secrets` =
passwords (stored as Container Apps secrets, never returned).

Sandbox defaults: 0.25 vCPU / 0.5Gi, scale to zero (min 0, max 1); caps
1 vCPU, 3 replicas. Container disks are temporary: a Redis or database app
loses its data on restart or scale to zero — fine for experiments.

Every app runs with the **pull-only** identity `id-<prefix>-apps` (AcrPull
on the registry, nothing else), never the MCP server's identity.

## Custom domains — map a subdomain to an app
1. `get_domain_verification_id` for the app + subdomain — it returns the
   verification id and the exact DNS records: TXT `asuid.<domain>` with
   the verification id, and CNAME `<domain>` → the app's generated FQDN
   (apex domains use an A record to the environment's static IP instead).
2. Create those records at your DNS provider and wait for propagation.
3. `bind_custom_domain` for the app + subdomain — it checks Azure can
   see the DNS, creates a free managed certificate in the environment,
   and binds it. The certificate takes minutes to issue, so the call
   returns immediately (`bound_pending_certificate`) unless you pass
   `wait_seconds`.
4. Poll `get_domain_status` until it reports `secured` (or `failed`).
   It is read-only — call `bind_custom_domain` again to flip a pending
   binding to SNI once the certificate is ready.

Permissions for the domain tools (Contributor on the managed environment)
come from `grant-roles.ps1`. Any DNS provider works, including Cloudflare,
as long as the CNAME is **DNS only** (grey cloud), not proxied.

## Connect a client
- **URL:** `https://<app-fqdn>/mcp`
- **Header:** `Authorization: Bearer <mcpToken from .azsandbox.local.json>`
- Wake it first with `https://<app-fqdn>/healthz` if it has scaled to zero.

## Security
- Never commit `.azsandbox.local.json` or tokens.
- The server identity has **Contributor on the sandbox resource group only**.

## Persistent SQLite for an app (`attach_storage`)
Your app just opens a local SQLite file — no storage code:

```
DATABASE_PATH=/data/app.db
DATABASE_URL=sqlite:////data/app.db
```

`attach_storage(app)` creates a storage account for that app
and adds Litestream to it: a restore step before the app starts and a sidecar
that streams every change to Blob (~1 second). Restarts, redeploys and
scale-to-zero keep the data. The Litestream image is platform-managed:
`deploy.ps1` imports a pinned version (`$LitestreamVersion`, 0.5.2) into the ACR
once and sets `AZURE_LITESTREAM_IMAGE`; agents cannot overwrite it (protected
repository).

Like the other tools it never waits: the first call may answer
`storage_provisioning` (call it again in ~30s); then it starts the update and
returns the new revision — poll `get_app_images`.

- `max_replicas` becomes 1 (SQLite has one writer).
- Use `journal_mode=WAL` and `busy_timeout=5000`.
- ~1s of writes can be lost on a hard crash; writes to the old revision during a
  `swap_image` overlap can be lost.
- The storage key is given only to the Litestream containers, never to your app.
- Cleanup: delete the app's storage account (`stsbx…`, tagged `app=<name>`).

# azsandbox-mcp — design notes

## Goal
Let an AI agent (Foundry Agent Service first, Antigravity second) build, deploy and manage
containers in a **personal** Azure subscription, scoped to one sandbox resource group,
with captured output and reliable waiting on long-running operations.

## Decisions so far

| Area | Decision | Why |
|---|---|---|
| Subscription | Personal only. Never corporate. | Keep work and personal fully separate. |
| Language | Go | Single static binary, fast cold start, Azure SDK pollers fit long-running ops. |
| MCP | Official Go SDK, Streamable HTTP, **stateless** + JSON responses | Survives restarts and scale-to-zero with no session state. |
| Image build | **ACR Tasks** + multi-stage Dockerfile (official `golang` → `gcr.io/distroless/static:nonroot`) | Builds in Azure: no local Docker/Go/ko. `az acr build` for the server's own image; the Azure SDK (`scheduleRun`) for agent-triggered builds in Milestone 1. Same mechanism the agent uses to build images on the fly. Free tier: 6,000 build-seconds/month. |
| Registry | ACR Basic (~$5/mo) | Managed-identity pulls (AcrPull), no registry secrets. |
| Runtime | Container Apps, consumption, scale to zero, 0.25 vCPU / 0.5 GiB | Effectively $0 within the monthly free grant. |
| Identity | User-assigned managed identity | AcrPull on ACR; Contributor on `rg-<prefix>-sandbox` only (never Owner, never on the host RG). |
| Auth (v0) | Bearer token in a Container Apps secret | Simple start; revisit OAuth/Entra if a client needs it. |
| Agent / UI | Foundry Agent Service + playground (primary); Antigravity (secondary); Chainlit only if the playground falls short | Only the MCP server is custom code. |
| Azure calls | Azure SDK for Go, not the `az` CLI | Typed results, managed identity, LRO pollers; keeps the image tiny. Implemented in Milestone 1 (armappcontainers, armcontainerregistry, azcontainerregistry, azquery). One exception: `build_image_from_repo` schedules the run with a direct ARM `scheduleRun` POST via the SDK pipeline, because the generated poller hides the initial response and the run ID is needed synchronously to return a `job_id`. |
| Budget | $75/month total for the playground; LLM client costs are separate | Set a subscription budget with alerts at 50/80/100% + forecast. |

## Resource layout
```
rg-<prefix>-host                 rg-<prefix>-sandbox
├─ ACR (Basic)                   └─ everything the agent creates
├─ Container Apps environment
├─ Log Analytics (auto)
├─ id-<prefix>-mcp  ──── Contributor ───►
└─ ca-<prefix>-mcp (this server)
```

## Milestone 0 — hello (current)
Tools: `echo`, `wait`. Checks:
1. Deploys via `az acr build` → ACR → Container Apps (by digest).
2. `deploy/test.ps1` passes (wake, initialize, tools/list, echo, 401 without token).
3. Foundry agent with this server as an MCP tool calls `echo` from the playground.
4. Approval: with approval required, the playground prompts before `wait` runs.
5. Cold start: first call after scale-to-zero succeeds (or retry is clean).

## Milestone 1 — container tools (implemented, not yet live-verified)
Implemented in code (uncommitted working tree, Dec 9, 2026); `go vet` + `go build`
pass and the server was smoke-tested locally. Live Azure verification still
needs TJ's deployed env — see "Still to verify" below.

Detached-steps pattern for every long-running operation (TJ's design,
Dec 11, 2026): a write tool makes one Azure call and returns an indicator
immediately; a read tool reports status; the caller polls. No tool blocks
on a hard-coded wait, and the server never undoes an operation on its own.
`build_image_from_repo` → `job_id` → poll `get_job` (backed by the ACR run
resource in Azure, not in-memory state, so it survives scale-to-zero).
`swap_image` / `create_app` → revision name → poll `get_app_images`.
`tag_image` / `import_public_image` → target `repo:tag` → poll `get_image`.
Rollback is not a special case: it is a swap to the previous image's tag.

### Tools added

| Tool | Inputs | Outputs / behaviour |
|---|---|---|
| `list_apps` | — | All Container Apps in the sandbox RG only: name, URL, provisioning state, current image, latest revision, replicas, CPU/memory, min/max replicas |
| `get_app` | `app` | One app's status, URL, current revision/image, ingress, replicas, scale, env var **names only** (never values) |
| `get_app_images` | `app` | Current image (tag + digest) + previous images from revision history, newest first, with revision name, active/traffic weight, health, created time |
| `swap_image` | `app`, `image` (repo:tag or repo@sha256:…) | Resolves tag → digest via ACR, PATCHes the live template with the digest-pinned image + new revision suffix, shifts 100% traffic in Multiple-revisions mode, and returns immediately with the new revision name as the indicator. No health wait, no automatic rollback: the caller polls `get_app_images`; rollback is a swap to the previous tag. Old revision is kept. |
| `create_app` | `app`, `image` (repo:tag or repo@sha256:…), `transport` (`http` default / `tcp`), `target_port` (default 8080 for http; required for tcp), `exposed_port` (tcp; default = target_port), `external_ingress` (http; default true; tcp always internal), `cpu_cores` (0.25 default … 1.0; memory = 2× CPU), `min_replicas` (default 0), `max_replicas` (default 1, max 3), `env_vars`, `secrets` | Creates a new Container App in the sandbox RG from an image in ACR, joined to the shared environment, running with the **pull-only** apps identity (`AZURE_APPS_IDENTITY_ID`). Created with a direct ARM PUT (api-version 2024-03-01) because the SDK in go.mod predates TCP ingress. Tagged `createdBy=azsandbox-mcp`. Public http apps force HTTPS; internal http apps allow plain HTTP so `http://<app>` works between apps. Refuses if the app exists. Returns immediately with the app + first revision names (suffix generated by the server); the caller polls `get_app_images` until the revision is healthy. |
| `import_public_image` | `source` (e.g. `redis:7.4`), `target_repository?`, `target_tag?` | Starts copying a public image from docker.io / mcr.microsoft.com / ghcr.io / quay.io into this ACR under an explicit version tag (`:latest` refused, existing tags never overwritten). Returns the target `repo:tag` immediately; poll `get_image` until it exists. |
| `tag_image` | `repository`, `source_tag` or `source_digest`, `new_tag` | Starts a server-side retag in ACR (ARM ImportImage, no Docker). Returns the target `repo:tag` immediately; poll `get_image` until it exists. |
| `get_image` | `repository`, `tag` | Read-only: whether `repo:tag` exists in ACR yet, and the digest it points at. Poll target after `tag_image` / `import_public_image`. |
| `build_image_from_repo` | `repo_url` (public GitHub), `ref` (default `main`), `dockerfile` (default `Dockerfile`), `context` (must be `.`), `repository`, `tag` (**required**) | Schedules an ACR Task build via the Azure SDK (direct ARM `scheduleRun` call, so the run ID is returned synchronously). Returns `job_id` + image immediately; digest appears in `get_job` once the build succeeds |
| `get_job` | `job_id` | ACR run status, terminal or not, output images (tag + digest), created/finished times |
| `get_logs` | `app`, `revision?`, `tail` (default 50), `since_minutes` (default 60) | Console lines from `ContainerAppConsoleLogs_CL` in Log Analytics, chronological order. Needs `AZURE_LOG_ANALYTICS_WORKSPACE_ID` |

### Tag rule (TJ, Dec 9, 2026 — hard rule)
Every image, first or new, must always have a tag so it can be tracked.
- `build_image_from_repo` requires a non-empty, versioned tag; `latest` is rejected.
- `tag_image` rejects `latest` as the new tag.
- `swap_image` rejects the `latest` tag, and a digest-only image is looked up
  in ACR first: if it has no tag, the swap is refused with "run tag_image first".
- `create_app` enforces the same rule: a tag resolves to a digest, a
  digest-only image must already have a tag or the create is refused.
- What actually runs is always digest-pinned; the tag is what makes it trackable.

### Custom domains (added Dec 10, 2026 — implemented, not yet live-verified)
Three tools in `cmd/server/tools_domains.go`, following the same
job/status pattern as the build tools: the mutating call returns
immediately, the status tool is what you poll, because certificate
issuance takes minutes.

| Tool | Inputs | Outputs / behaviour |
|---|---|---|
| `get_domain_verification_id` | `app`, `domain` | The app's `properties.customDomainVerificationId` (per-app, same value `az containerapp show --query properties.customDomainVerificationId` returns) plus the exact DNS records to create: TXT `asuid.<domain>` = verification id, and CNAME `<domain>` -> app FQDN (subdomain) or A `@` -> environment static IP (apex). Also reports whether Azure already sees the DNS (`ListCustomHostNameAnalysis`) and whether ingress is external. Read-only. |
| `bind_custom_domain` | `app`, `domain`, `certificate_mode` (`managed` default / `byo` / `none`), `certificate_id` (byo only), `validation_method` (CNAME default for subdomains, HTTP for apex), `wait_seconds` (0–300, default 0) | Fails fast if Azure cannot see the DNS records yet, naming the exact records to create. `managed`: creates a free managed certificate in the environment, then PATCHes the app's ingress customDomains (SNI if the cert is already Succeeded, otherwise Disabled for now). `byo`: verifies the given environment certificate exists, then binds it SNI. `none`: Disabled binding, no TLS. Returns immediately by default (`bound_pending_certificate`); with `wait_seconds` it waits for the cert to finish issuing and flips the binding to SNI. Idempotent — call it again to attach a certificate that has since been issued. |
| `get_domain_status` | `app`, `domain`, `wait_seconds` (0–300, default 0) | Read-only: `not_bound` / `dns_pending` / `certificate_pending` / `secured` / `failed` / `bound_no_tls`, with binding type, certificate kind (managed/byo), provisioning state, subject/expiry, and the DNS verification Azure can see. With `wait_seconds` it polls until `secured` or `failed` (it does not wait on `not_bound`/`dns_pending`/`bound_no_tls` — those need the agent to act). It never mutates anything. |

SDK limits (armappcontainers v1.1.0, ARM api-version 2022-03-01):
- `BindingType` is only `Disabled` / `SniEnabled` — no `Auto`
  (2025-07-01). This SDK also has no typed ManagedCertificate
  client, so the managed certificate is created with a direct ARM REST
  call (PUT `.../managedEnvironments/{env}/managedCertificates/{name}`,
  api-version `2024-03-01`, same direct-pipeline pattern as
  `scheduleRun` in `tools_images.go`). If live Azure rejects that
  api-version, `bind_custom_domain` leaves the hostname bound with
  TLS disabled and returns the exact `az containerapp hostname bind`
  fallback instead of failing silently.
- The hostname analysis (`ListCustomHostNameAnalysis`) is also a
  direct ARM call at api-version `2024-03-01`, not the SDK: the
  SDK's 2022-03-01 analysis disagreed with the portal on Dec 10,
  2026 (see item 6b under "Still to verify").
- Container App writes are direct ARM at `2024-03-01` too, not the
  SDK's `BeginUpdate` (2022-03-01): Azure rejects writes at that
  version for apps carrying workload-profile configuration
  (`WorkloadProfilePropertyNotSupportedInApiVersion`) — which is
  what `swap_image` hit on Dec 11, 2026 for pata-website
  (rich-v1). `rolloutImage` PATCHes only the template and
  `ensureRevisionTraffic` PATCHes only the traffic weights, both
  via `armDo` at `containerAppsAPIVersion`; reads (GET) still go
  through the SDK and work fine at 2022-03-01.
- Permissions: the MCP identity has Contributor on the sandbox RG
  only (setup.ps1). Reading the app and PATCHing its ingress works
  there, but the environment and its managed certificates live in the
  HOST RG, so creating a managed certificate or reading the
  environment's static IP needs the identity to also have access
  there. A 403 on those calls means: grant the identity a role on the
  managed environment (e.g. Contributor on the environment resource)
  and retry. `get_domain_verification_id` still returns the
  verification id and DNS records when the environment read fails —
  only the static IP (apex A record) is missing.

Approval required (Foundry playground) on: `swap_image`, `create_app`,
`tag_image`, `build_image_from_repo`, `bind_custom_domain` (all mutating).
Read-only: `list_apps`, `get_app`, `get_app_images`, `get_job`,
`get_image`, `get_logs`, `get_domain_verification_id`,
`get_domain_status`.

### Config (env vars, no hardcoded subscription/RG/registry)
Required: `AZURE_SUBSCRIPTION_ID`, `AZURE_SANDBOX_RESOURCE_GROUP`,
`AZURE_ACR_NAME`, `AZURE_ACR_RESOURCE_GROUP` (host RG — the registry lives
there, not in the sandbox RG), and inside Container Apps `AZURE_CLIENT_ID`
(the user-assigned identity's client ID; without it DefaultAzureCredential
cannot find the identity). All are set by `deploy.ps1`. Optional:
`AZURE_PROTECTED_REPOSITORIES` (comma-separated ACR repos the agent may not
tag or build into; default `azsandbox-mcp`, the server's own image —
one registry is shared by the server and the sandbox, so this guards it),
`AZURE_LOG_ANALYTICS_WORKSPACE_ID` (`get_logs` only),
`AZURE_CONTAINERAPPS_ENVIRONMENT` (+ `_RESOURCE_GROUP`; the shared
environment `create_app` joins) and `AZURE_APPS_IDENTITY_ID` (the
**pull-only** identity `create_app` gives every new app).
If Azure env is missing, the new tools return an error naming the missing
variable(s); `echo`/`wait`/`healthz` keep working without any Azure config.
Auth is `DefaultAzureCredential` (managed identity in Azure; Azure CLI /
env credentials locally).

### Not yet done (deliberately out of this change)
- `delete_app` / `scale_app` / `list_images` — next slice.
- Private GitHub repos for `build_image_from_repo` (needs a stored token).
- `create_app` still blocks (up to ~8 min worst case); `swap_image` no longer blocks — it returns the new revision name and the caller polls `get_app_images`
  inside one tool call; making them async (job_id + poll, like builds)
  is the next improvement. A client with a short timeout should treat
  a timeout as "check `get_app`", not as "it failed".

### Still to verify (needs TJ's deployed env)
1. Set the env vars on `ca-<prefix>-mcp` (see README), redeploy.
2. `tools/call list_apps` returns the sandbox apps (empty list is fine if none exist yet). **Verified live Dec 10, 2026 via Marley: `rg-azsbx-sandbox`, 0 apps.**
3. `build_image_from_repo` on a small public repo → `wait_job` → `Succeeded` with a digest. **Verified live Dec 10, 2026 via Marley: pata-website `initial-concept`, job `ca3`, Succeeded in ~20s, digest `sha256:5d82d583…`.**
4. `create_app` from the built image → app URL serving traffic, first revision healthy. (Needs a redeploy of the MCP server first — `create_app` was added Dec 10, after the live `3def9af` deploy — plus `grant-roles.ps1` for Managed Identity Operator on the identity.)
5. `swap_image` on a test app → new revision healthy, old revision still listed by `get_app_images`.
6. `tag_image` + `get_logs` against a real app.
6. Custom domains, on a test app with a subdomain you control:
   a. `get_domain_verification_id` returns a verification id and the
      CNAME + TXT records; create them at your DNS provider.
   b. `bind_custom_domain` (managed) — check it fails fast with the
      exact records before DNS propagates, then succeeds after; if
      the managed-certificate PUT (api-version 2024-03-01) is
      rejected, note Azure's error — the next version to try is
      2025-07-01, and the CLI fallback is in the error message.
      **Dec 10, 2026 (pata.kondulabs.app): the SDK's 2022-03-01
      hostname analysis kept reporting "not verified" ~45 min after
      the records were created, while the Azure portal's validation
      passed instantly for the same records and public resolvers
      confirmed them — so the analysis now goes direct over ARM at
      api-version 2024-03-01 (see the fix in tools_domains.go), and
      a failed check surfaces Azure's failure detail. Second fix
      (Dec 11, 2026, still to redeploy + retest): the 2024-03-01
      analysis response is FLAT, not nested under "properties", so
      unmarshalling it into the SDK type silently yielded nil
      Properties and the bind still failed bare — the tool now
      parses the flat shape and maps it onto the SDK type.** Third
      issue (Dec 11, 2026, still to redeploy + retest): with the DNS
      gate passing, the bind's final PATCH sent Disabled + the managed
      certificate id, which Azure rejects ("CertificateId is not
      allowed when binding is disabled") — the hostname was already
      registered Disabled and the cert was already Pending, so the
      fix drops certificateId from Disabled entries (and waits
      without it); a later bind flips to SNI once the cert is
      Succeeded.
   c. `get_domain_status` → `certificate_pending` while DigiCert
      issues, then `secured`; `https://<domain>` serves the app.
   d. If any environment/managed-certificate call comes back 403,
      grant the MCP identity a role on the managed environment (see
      "Permissions" under Custom domains above) and retry — that is
      expected, not a code bug, until setup.ps1 grants it.

## Lessons learned (milestone 0)
- **ko in Cloud Shell was abandoned.** Cloud Shell ships *Microsoft's* build of Go (`/usr/lib/golang`,
  `microsoft_systemcrypto=1`), which links OpenSSL dynamically even with `CGO_ENABLED=0`. The binary
  needed `/lib64/ld-linux-x86-64.so.2`, which distroless lacks → `exec /ko-app/server: no such file or directory`.
  Cloud Shell also sets `GOROOT` to that toolchain. Building in Azure with the official `golang` image avoids all of it.
- **Chainguard's free base image returned 403** on layer downloads; switched to `gcr.io/distroless/static:nonroot`.
- **Cloud Shell storage**: use persistent storage; shell profiles can reset, and interrupted writes zero-filled
  `go.mod`/`go.sum` once. Commit and push often; GitHub is the source of truth.
- **Debugging a crash-looping app**: `az containerapp logs show --type system` (platform events) and
  `--type console` (app output); exit code 1 = our `log.Fatal`, exit 2 = Go panic.

## Review fixes (milestone 1)
- **Permissions:** `deploy/grant-roles.ps1` grants the identity, each scoped
  to one resource: *Container Registry Tasks Contributor* + *Container
  Registry Data Importer and Data Reader* on the registry (falls back to
  Contributor on the registry if those roles are missing), *Contributor* on
  the Container Apps environment, *Log Analytics Reader* on the workspace.
  Narrow roles on purpose: Contributor on the registry could delete it.
- **One shared registry**, not two: the server image and sandbox images are
  separate repositories in `<acr>`; `AZURE_PROTECTED_REPOSITORIES` stops the
  agent from tagging/building into the server's repository.
- **tag_image** imports from this registry's resource id (without it the
  import source defaults to Docker Hub).
- **get_logs** queries `ContainerAppConsoleLogs_CL` (the `_s` columns belong
  to that table, not `ContainerAppConsoleLogs`).
- **swap_image**: updating a container is two detached steps (TJ's design,
  Dec 11, 2026, after two silent rollbacks): `build_image_from_repo`
  returns a job_id to poll with `get_job`, and `swap_image` returns the
  new revision name to poll with `get_app_images`. The caller checks
  status between steps and only swaps on build success; if the new
  revision is unhealthy, the caller rolls back explicitly by swapping
  to the previous tag. No step blocks on a hard-coded wait, and the
  server never undoes a swap on its own. The blocking design it replaced
  waited on Azure's app provisioning state, which lags the revision
  itself (the revision serves while the app still reports Updating);
  the wait timed out and its restore path reactivated the old revision
  minutes after a verified-good swap — pata-website rich-v2 and rich-v3,
  Dec 11, 2026. A detached-context fix (9bebbcc) and a
  restore-only-on-positive-failure fix (d2290db) came first; the split
  removes the waits entirely. Shorter revision suffix
  (tag ≤16 chars + base-36 time); the revision name is
  `<app>--<suffix>`, known without polling. (The original design also
  had a `rollback_to_revision` mode that reactivated a previous
  revision; removed Dec 11, 2026 — rollback is a swap to the old tag.
  Note from that era: ActivateRevision DOES make an old revision serve
  again, so reactivation was never traffic-neutral.)
- **bind_custom_domain** adds the hostname (TLS disabled) before requesting
  the managed certificate, matching `az containerapp hostname bind`.

## create_app (Dec 10, 2026)
- New tool in `cmd/server/tools_create.go`, following the `swap_image`
  patterns (tag → digest resolution, `waitRevisionHealthy`, `BeginCreateOrUpdate`
  poller). It creates the app with the MCP server's own user-assigned
  identity as app identity and registry identity, so no password is
  involved. External ingress on, HTTP → HTTPS, scale to zero by default.
- Two deploy-side changes come with it: `deploy.ps1` now sets
  `AZURE_IDENTITY_ID` (the identity's resource id, from
  `.azsandbox.local.json`), and `grant-roles.ps1` now grants Managed
  Identity Operator on the identity itself, which `create_app` needs
  to attach the identity to a new app. Without that role the create
  fails with a 403 on the identity assignment — re-run
  `grant-roles.ps1` and retry. The identity cannot look the identity
  id up by itself: it has no role on the host RG, so the id has to
  come from an env var.
- First live use will be the PATA site: `pata-website:initial-concept`
  is already built in ACR; `create_app` with `target_port` 80 will
  run it once the MCP server is redeployed with this tool.

## create_app v2 + import_public_image (Dec 10, 2026)
- **Security fix:** sandbox apps no longer run with the MCP server's
  identity. App code can request tokens for whatever identity it runs
  with, and apps are built from arbitrary public repos, so a shared
  identity would hand untrusted code Contributor on the sandbox and the
  environment. `grant-roles.ps1` now creates `id-<prefix>-apps` with
  AcrPull on the registry only; the MCP identity gets Managed Identity
  Operator on *that* identity (to attach it), and its old Managed
  Identity Operator on itself is removed.
- **TCP apps** (Redis, PostgreSQL): `transport tcp` + `exposed_port`,
  always internal (external TCP needs a custom VNet). Apps reach each
  other by name: `http://<app>` (port 80) or `<app>:<exposed_port>`.
- **Secrets** for passwords: stored as Container Apps secrets, referenced
  with `secretRef`, never returned by any tool.
- **Sandbox defaults/caps:** 0.25 vCPU / 0.5Gi (memory always 2× CPU),
  min 0 / max 1 replicas; caps 1 vCPU, 3 replicas.
- **Health:** `waitRevisionHealthy` accepts `None` (provisioned, scaled to
  zero) — otherwise every scale-to-zero create/swap would falsely fail.
- **swap_image** now PATCHes only the template, so it cannot clobber
  ingress settings (e.g. TCP `exposedPort`) the older SDK cannot represent.
- `import_public_image`: allowlisted public registries, explicit version
  tags, `NoForce` import (never overwrites a tag).
- Still to do: volumes (persistent data), `delete_app` (only apps tagged
  `createdBy=azsandbox-mcp`), async job pattern for `create_app` /
  `swap_image`, custom role instead of Contributor on the environment.

## list_apps / get_app endpoints (Dec 10, 2026)
Each app now reports how to reach it: `transport` (http/tcp/none),
`public_url` (empty = internal-only), `internal_url` (what other apps use:
`https://<fqdn>` for http, `<name>:<port>` for tcp), `custom_domains`
(domain, url, `tls`: secured / no_tls). Read with a direct ARM call at
api-version 2024-03-01 (`tools_endpoints.go`) because the SDK in go.mod
cannot see TCP `exposedPort`; one paged list call for `list_apps`. If that
read fails, the tools fall back to the SDK view and say so in
`endpoints_note`. The old ambiguous `url` field is removed.

## Custom-domain bind over REST (Dec 11, 2026)
`patchCustomDomain` no longer uses the SDK (pinned to api-version
2022-03-01). It GETs the app at 2024-03-01, takes the FULL ingress object,
replaces only `customDomains` (other domains kept, name match
case-insensitive), drops read-only `fqdn`, and PATCHes the whole ingress
back. This keeps fields the old SDK cannot see — tcp transport,
`exposedPort`, additional ports, IP restrictions — exactly as they were;
secrets and registries are never sent. Completion is confirmed by polling
until provisioning is `Succeeded` **and** the domain shows the requested
binding/certificate, so it cannot return early on the app's previous state.
With the hostname analysis (also direct REST at 2024-03-01), the whole
domain flow — verify, bind, managed certificate, status — now bypasses the
old SDK.

## Lean detached round (Dec 11, 2026)
TJ approved extending the detached-steps design to every tool, so the
whole server follows one contract: a write makes one Azure call and
returns an indicator immediately; a read reports status; the caller
polls. Changes:
- `create_app` no longer waits for provisioning/health (~8 min block
  removed, with `waitAppProvisioned` and `waitRevisionHealthy`). It sets
  the template revision suffix itself, so the first revision name is
  known in the response; the caller polls `get_app_images`. The
  expected FQDN is computed from the environment's default domain and
  confirmed via `get_app`.
- `tag_image` / `import_public_image` start the ACR import and return
  the target `repo:tag` instead of polling the import to completion.
- New read-only `get_image` (repository + tag → exists + digest) is
  their poll target.
- `wait_job` removed: poll `get_job`. `rollback_to_revision` removed
  from `swap_image`: rollback is a swap to the previous tag (old tags
  stay in ACR, so the tag is always there to swap to).
- Net: still 16 tools, ~160 fewer lines, and no wait/timeout/restore
  logic left in the server. The one remaining opt-in wait is
  `wait_seconds` on the domain tools (default 0 = single read).

## attach_storage: persistent SQLite via Litestream (Dec 12, 2026)
- **Option A, one storage account per app** (`stsbx` + 16 hex of
  sha256(subscription/app), tagged `createdBy`, `app`, `purpose=litestream`).
  Litestream's Azure auth is the account key or managed identity (v0.5+), no
  SAS; a per-app account makes the key app-scoped. The key is a Container App
  secret referenced ONLY by the Litestream containers — managed identity would
  have been reachable from the app container too. No new roles: the MCP
  identity's Contributor on the sandbox RG covers account create, listKeys,
  listSecrets and the app PATCH. `grant-roles.ps1` registers Microsoft.Storage.
- **Wiring** (direct ARM, api 2024-03-01): EmptyDir volume `litestream-data`
  at `/data` shared by an init container (`litestream-restore`: restore if a
  replica exists, then `touch` + chmod so non-root apps can write) and a
  sidecar (`litestream replicate`, `umask 000`), each 0.25 vCPU / 0.5Gi. The
  app container gets `DATABASE_PATH` / `DATABASE_URL` and the mount; nothing
  else in its template changes. `max_replicas` forced to 1. Secrets are read
  with `listSecrets` and sent back in full (a PATCH replaces the array). A
  fresh `revisionSuffix` makes the new revision name known up front.
- **Detached, like every other tool:** no waits. A new storage account
  answers `storage_provisioning` (call again, idempotent); otherwise the tool
  starts the PATCH and returns `new_revision` to poll with `get_app_images`.
  An app that already has the volume is left unchanged.
- **Merge fix in swap_image:** `startRollout` now reads the template as RAW
  JSON at 2024-03-01 and changes only the first container's image and the
  suffix. It used to round-trip the template through the SDK's 2022-03-01
  `Template` type, which has no `initContainers` — a swap on an app with
  storage would have dropped the Litestream restore step (and any other
  newer template field). Test: `TestSwappedTemplateKeepsEverythingElse`.
- **Limits:** ~1s data-loss window on a hard crash; brief old/new revision
  overlap during `swap_image`; database bounded by ephemeral disk; the
  Litestream image must have `/bin/sh` (the official image is Alpine-based —
  verify on first run). Restore flags (`-if-replica-exists`, `-o`) need
  Litestream ≥ 0.5.1 (0.5.0 dropped `-if-replica-exists`).
- Not yet: `detach_storage` / cleanup tool, `files` kind (Azure Files mount).
- **Litestream image is platform-managed** (follow-up, Dec 12, 2026):
  `deploy.ps1` pins `$LitestreamVersion` (0.5.2), imports
  `litestream/litestream:<version>` into the ACR once (skipped if present),
  sets `AZURE_LITESTREAM_IMAGE`, and adds `litestream/litestream` to
  `AZURE_PROTECTED_REPOSITORIES` so agents cannot tag/build/import over it.
  `attach_storage` needs only `app`; `litestream_image` is an optional
  override. 0.5.0 is avoided: it dropped `restore -if-replica-exists`
  (restored in 0.5.1) and had restore bugs fixed in 0.5.2.

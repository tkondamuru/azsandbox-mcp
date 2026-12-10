# azsandbox-mcp
Go MCP server that lets AI agents safely build, deploy and manage containers in a scoped Azure sandbox.
Runs on Azure Container Apps; the image is built in Azure with ACR Tasks (`az acr build`), so no local Docker is needed.

**Status:** milestone 1 — container tools implemented (`list_apps`, `get_app`, `get_app_images`, `swap_image`, `tag_image`, `build_image_from_repo`, `get_job`, `wait_job`, `get_logs`, plus `echo`/`wait`) and custom-domain tools (`get_domain_verification_id`, `bind_custom_domain`, `get_domain_status`). Implemented and compile-tested locally Dec 9–10, 2026 (`go vet` + `go build` pass, local MCP smoke test lists all 14 tools); **not yet verified against live Azure**. See [docs/design.md](docs/design.md).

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
The container tools need Azure config as Container App env vars (in addition
to `MCP_TOKEN`). `deploy.ps1` does not set these yet — set them once from
`.azsandbox.local.json` (values in brackets are its field names):

```powershell
az containerapp update -g <hostRg> -n <appName> --set-env-vars `
  "AZURE_SUBSCRIPTION_ID=<subscriptionId>" `
  "AZURE_SANDBOX_RESOURCE_GROUP=<sandboxRg>" `
  "AZURE_ACR_NAME=<acrName>" `
  "AZURE_ACR_RESOURCE_GROUP=<hostRg>" `
  "AZURE_CLIENT_ID=$(az identity show --ids <identityId> --query clientId -o tsv)" `
  "AZURE_LOG_ANALYTICS_WORKSPACE_ID=$(az containerapp env show -g <hostRg> -n <envName> --query properties.appLogsConfiguration.logAnalyticsConfiguration.customerId -o tsv)"
```
`AZURE_CLIENT_ID` is the managed identity's client ID (needed for
`DefaultAzureCredential` to pick the user-assigned identity);
`AZURE_LOG_ANALYTICS_WORKSPACE_ID` is only needed for `get_logs`.
Then redeploy as usual (`./deploy/deploy.ps1`) and test:

1. `tools/call list_apps` — should list the sandbox apps (empty is fine if none exist yet).
2. `build_image_from_repo` on a small public repo with a versioned tag, then `wait_job` until `Succeeded` — `get_job` reports the digest.
3. `swap_image` on a test app to the new `repo:tag` — new revision goes healthy, old revision stays listed in `get_app_images`.
4. `tag_image` to give a digest a new tag; `get_logs` against a real app.

Locally (no Azure): the server still runs with just `MCP_TOKEN`, and the
container tools return a clear error naming the missing env var(s).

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

One permission gotcha: the MCP identity only has Contributor on the
sandbox resource group, but the environment and its managed certificates
live in the host resource group. If a domain call comes back 403, grant
the identity a role on the managed environment and retry — see
[docs/design.md](docs/design.md) ("Custom domains").

## Connect a client
- **URL:** `https://<app-fqdn>/mcp`
- **Header:** `Authorization: Bearer <mcpToken from .azsandbox.local.json>`
- Wake it first with `https://<app-fqdn>/healthz` if it has scaled to zero.

## Security
- Never commit `.azsandbox.local.json` or tokens.
- The server identity has **Contributor on the sandbox resource group only**.

# azsandbox-mcp
Go MCP server that lets AI agents safely build, deploy and manage containers in a scoped Azure sandbox.
Runs on Azure Container Apps, built with [ko](https://ko.build) (no Docker).

**Status:** milestone 0 — hello world (`echo`, `wait` tools). See [docs/design.md](docs/design.md).

## Prerequisites (Windows)
- Go 1.24+ — `winget install GoLang.Go`
- Azure CLI — `winget install Microsoft.AzureCLI`, then `az login`
- ko — `go install github.com/google/ko@latest`
- A **personal** Azure subscription

## 1. Build and run locally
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
./deploy/deploy.ps1   # ko build -> ACR -> Container App (scale to zero)
./deploy/test.ps1     # wake, initialize, tools/list, echo, auth check
```

## Connect a client
- **URL:** `https://<app-fqdn>/mcp`
- **Header:** `Authorization: Bearer <mcpToken from .azsandbox.local.json>`
- Wake it first with `https://<app-fqdn>/healthz` if it has scaled to zero.

## Security
- Never commit `.azsandbox.local.json` or tokens.
- The server identity has **Contributor on the sandbox resource group only**.

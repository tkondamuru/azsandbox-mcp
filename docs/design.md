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
| Image build | **ACR Tasks (`az acr build`)** + multi-stage Dockerfile (official `golang` → `gcr.io/distroless/static:nonroot`) | Builds in Azure: no local Docker/Go/ko. Same mechanism the agent can use later to build images on the fly. Free tier: 6,000 build-seconds/month. |
| Registry | ACR Basic (~$5/mo) | Managed-identity pulls (AcrPull), no registry secrets. |
| Runtime | Container Apps, consumption, scale to zero, 0.25 vCPU / 0.5 GiB | Effectively $0 within the monthly free grant. |
| Identity | User-assigned managed identity | AcrPull on ACR; Contributor on `rg-<prefix>-sandbox` only (never Owner, never on the host RG). |
| Auth (v0) | Bearer token in a Container Apps secret | Simple start; revisit OAuth/Entra if a client needs it. |
| Agent / UI | Foundry Agent Service + playground (primary); Antigravity (secondary); Chainlit only if the playground falls short | Only the MCP server is custom code. |
| Azure calls (later) | Azure SDK for Go, not the `az` CLI | Typed results, managed identity, LRO pollers; keeps the image tiny. |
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

## Milestone 1 — container tools (next)
Job pattern for long-running operations:
`start_job` → `wait_job(job_id, 45s)` → `get_job`, backed by Azure SDK pollers and ARM state
so a job survives the server scaling to zero.

Candidate tools: `list_apps`, `list_images`, `deploy_app(image@digest)`, `list_revisions`,
`get_logs`, `scale_app`, `delete_app`. Approval required on `deploy_app`, `scale_app`, `delete_app`.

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

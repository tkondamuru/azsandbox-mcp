<#
.SYNOPSIS
  Wake the server, then call it over MCP: initialize -> tools/list -> echo.

.EXAMPLE
  ./deploy/test.ps1                                  # deployed app (reads .azsandbox.local.json)
  ./deploy/test.ps1 -Url http://localhost:8080 -Token <token>   # local run
#>
param([string]$Url, [string]$Token)
$ErrorActionPreference = 'Stop'

if (-not $Url -or -not $Token) {
  $cfg = Get-Content (Join-Path $PSScriptRoot '../.azsandbox.local.json') -Raw | ConvertFrom-Json
  if (-not $Token) { $Token = $cfg.mcpToken }
  if (-not $Url) {
    $fqdn = az containerapp show -g $cfg.hostRg -n $cfg.appName --query properties.configuration.ingress.fqdn -o tsv
    $Url = "https://$fqdn"
  }
}

# --- 1. wake from scale-to-zero ----------------------------------------------
Write-Host "> waking $Url/healthz" -ForegroundColor Yellow
$sw = [Diagnostics.Stopwatch]::StartNew()
while ($true) {
  try {
    $r = Invoke-WebRequest "$Url/healthz" -UseBasicParsing -TimeoutSec 10
    if ($r.StatusCode -eq 200) { break }
  } catch { }
  if ($sw.Elapsed.TotalSeconds -gt 120) { throw 'Server did not wake within 120s' }
  Start-Sleep -Seconds 2
}
Write-Host ("  awake after {0:N1}s: {1}" -f $sw.Elapsed.TotalSeconds, $r.Content.Trim()) -ForegroundColor Green

# --- 2. MCP calls ------------------------------------------------------------
$headers = @{
  Authorization          = "Bearer $Token"
  Accept                 = 'application/json, text/event-stream'
  'MCP-Protocol-Version' = '2025-06-18'
}
$id = 0
function Invoke-Mcp([string]$method, $params) {
  $script:id++
  $body = @{ jsonrpc = '2.0'; id = $script:id; method = $method; params = $params } | ConvertTo-Json -Depth 10
  Invoke-RestMethod "$Url/mcp" -Method Post -Headers $headers -ContentType 'application/json' -Body $body
}

Write-Host '> initialize' -ForegroundColor Yellow
$init = Invoke-Mcp 'initialize' @{ protocolVersion = '2025-06-18'; capabilities = @{}; clientInfo = @{ name = 'test.ps1'; version = '1' } }
Write-Host "  server: $($init.result.serverInfo.name) $($init.result.serverInfo.version)"

Write-Host '> tools/list' -ForegroundColor Yellow
(Invoke-Mcp 'tools/list' @{}).result.tools | ForEach-Object { Write-Host "  - $($_.name): $($_.description)" }

Write-Host '> tools/call echo' -ForegroundColor Yellow
$call = Invoke-Mcp 'tools/call' @{ name = 'echo'; arguments = @{ message = 'hello from test.ps1' } }
$call.result.structuredContent | Format-List

Write-Host '> auth check (expect 401)' -ForegroundColor Yellow
try {
  Invoke-WebRequest "$Url/mcp" -Method Post -UseBasicParsing -ContentType 'application/json' -Body '{}' | Out-Null
  Write-Host '  WARNING: request without token was accepted' -ForegroundColor Red
} catch { Write-Host "  rejected as expected: $($_.Exception.Response.StatusCode.value__)" -ForegroundColor Green }

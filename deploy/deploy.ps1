<#
.SYNOPSIS
  Build with ko (no Docker), push to ACR, create or update the Container App.

.EXAMPLE
  ./deploy/deploy.ps1
#>

# make ko from 'go install' / release download usable without shell profile setup
$env:PATH = "$HOME/go/bin" + [IO.Path]::PathSeparator + $env:PATH
if (-not (Get-Command ko -ErrorAction SilentlyContinue)) { throw 'ko not found. Install it into ~/go/bin first (see README).' }

$ErrorActionPreference = 'Stop'
$root = Resolve-Path (Join-Path $PSScriptRoot '..')
$cfg = Get-Content (Join-Path $root '.azsandbox.local.json') -Raw | ConvertFrom-Json

function Invoke-Az {
  $out = & az @args
  if ($LASTEXITCODE -ne 0) { throw "az $($args -join ' ') failed (exit $LASTEXITCODE)" }
  return $out
}

Push-Location $root
try {
  # --- 1. version from git ----------------------------------------------------
  $env:VERSION = (git describe --tags --always --dirty 2>$null)
  if (-not $env:VERSION) { $env:VERSION = 'dev' }

  # --- 2. log ko in to ACR with a short-lived token (no Docker needed) ------
  Write-Host "> ACR login ($($cfg.acrName))" -ForegroundColor Yellow
  $registry = "$($cfg.acrName).azurecr.io"
  $acrToken = Invoke-Az acr login -n $cfg.acrName --expose-token --query accessToken -o tsv
  $acrToken | ko login $registry -u 00000000-0000-0000-0000-000000000000 --password-stdin
  if ($LASTEXITCODE -ne 0) { throw 'ko login failed' }

  # --- 3. build + push ---------------------------------------------------------
  Write-Host "> ko build (version $env:VERSION)" -ForegroundColor Yellow
  $env:KO_DOCKER_REPO = "$registry/azsandbox-mcp"
  $image = ko build ./cmd/server --bare | Select-Object -Last 1
  if ($LASTEXITCODE -ne 0 -or -not $image) { throw 'ko build failed' }
  Write-Host "  image: $image"

  # --- 4. create or update the app -----------------------------------------
  & az containerapp show -g $cfg.hostRg -n $cfg.appName -o none 2>$null
  if ($LASTEXITCODE -ne 0) {
    Write-Host "> creating $($cfg.appName)" -ForegroundColor Yellow
    Invoke-Az containerapp create -g $cfg.hostRg -n $cfg.appName `
      --environment $cfg.envName `
      --image $image `
      --user-assigned $cfg.identityId `
      --registry-server $registry --registry-identity $cfg.identityId `
      --ingress external --target-port 8080 `
      --secrets "mcp-token=$($cfg.mcpToken)" `
      --env-vars "MCP_TOKEN=secretref:mcp-token" `
      --cpu 0.25 --memory 0.5Gi `
      --min-replicas 0 --max-replicas 1 `
      -o none
  } else {
    Write-Host "> updating $($cfg.appName)" -ForegroundColor Yellow
    Invoke-Az containerapp update -g $cfg.hostRg -n $cfg.appName --image $image -o none
  }

  $fqdn = Invoke-Az containerapp show -g $cfg.hostRg -n $cfg.appName --query properties.configuration.ingress.fqdn -o tsv
  Write-Host "`nDeployed." -ForegroundColor Green
  Write-Host "  Health: https://$fqdn/healthz"
  Write-Host "  MCP:    https://$fqdn/mcp"
  Write-Host "Next: ./deploy/test.ps1"
}
finally { Pop-Location }

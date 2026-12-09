<#
.SYNOPSIS
  Build the image in Azure (ACR Tasks: az acr build), then create or update the Container App.
  Needs only the az CLI and PowerShell - no Docker, Go or ko on this machine.

.EXAMPLE
  ./deploy/deploy.ps1
#>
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
  $version = (git describe --tags --always --dirty 2>$null)
  if (-not $version) { $version = 'dev' }
  $repo = 'azsandbox-mcp'
  $registry = "$($cfg.acrName).azurecr.io"

  # --- 1. build in Azure (build log streams here) ----------------------------
  Write-Host "> az acr build ${repo}:$version" -ForegroundColor Yellow
  & az acr build -r $cfg.acrName -t "${repo}:$version" --build-arg "VERSION=$version" .
  if ($LASTEXITCODE -ne 0) { throw 'az acr build failed' }

  # deploy by digest (exact image fingerprint), not by tag
  $digest = Invoke-Az acr repository show -n $cfg.acrName --image "${repo}:$version" --query digest -o tsv
  $image = "$registry/$repo@$digest"
  Write-Host "  image: $image"

  # --- 2. create or update the app -------------------------------------------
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
  Write-Host "`nDeployed $version." -ForegroundColor Green
  Write-Host "  Health: https://$fqdn/healthz"
  Write-Host "  MCP:    https://$fqdn/mcp"
  Write-Host "Next: ./deploy/test.ps1"
}
finally { Pop-Location }

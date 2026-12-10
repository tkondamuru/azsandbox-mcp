<#
.SYNOPSIS
  One-time Azure setup for azsandbox-mcp (personal subscription only).

.DESCRIPTION
  Creates:
    rg-<prefix>-host     ACR (Basic), Container Apps environment, managed identity, the MCP app
    rg-<prefix>-sandbox  empty group the server will manage later (identity gets Contributor here only)
  Generates a bearer token and saves names + token to .azsandbox.local.json (gitignored).

.EXAMPLE
  ./deploy/setup.ps1 -AcrName tkazsbx01
#>
param(
  [Parameter(Mandatory)][ValidatePattern('^[a-z0-9]{5,50}$')][string]$AcrName,
  [string]$Location = 'eastus',
  [string]$Prefix = 'azsbx'
)
$ErrorActionPreference = 'Stop'

function Invoke-Az {
  $out = & az @args
  if ($LASTEXITCODE -ne 0) { throw "az $($args -join ' ') failed (exit $LASTEXITCODE)" }
  return $out
}

$HostRg  = "rg-$Prefix-host"
$SbxRg   = "rg-$Prefix-sandbox"
$EnvName = "cae-$Prefix"
$IdName  = "id-$Prefix-mcp"
$AppName = "ca-$Prefix-mcp"

# --- 1. confirm subscription -------------------------------------------------
$sub = Invoke-Az account show --query "{name:name, id:id, user:user.name}" -o json | ConvertFrom-Json
Write-Host "Subscription: $($sub.name) ($($sub.id)) as $($sub.user)" -ForegroundColor Cyan
if ((Read-Host "Is this your PERSONAL subscription? [y/N]") -ne 'y') { throw 'Aborted. Use: az account set -s <id>' }

# --- 2. CLI extension + resource providers (subscription-level, one time) -----
Write-Host '> containerapp extension + resource providers' -ForegroundColor Yellow
Invoke-Az extension add --name containerapp --upgrade --yes | Out-Null
foreach ($ns in 'Microsoft.App', 'Microsoft.OperationalInsights', 'Microsoft.ContainerRegistry', 'Microsoft.ManagedIdentity') {
  Invoke-Az provider register --namespace $ns --wait | Out-Null
}

# --- 3. resource groups ------------------------------------------------------
Write-Host "> resource groups $HostRg, $SbxRg" -ForegroundColor Yellow
Invoke-Az group create -n $HostRg -l $Location -o none
Invoke-Az group create -n $SbxRg  -l $Location -o none

# --- 4. container registry ---------------------------------------------------
Write-Host "> ACR $AcrName (Basic, admin user disabled)" -ForegroundColor Yellow
Invoke-Az acr create -g $HostRg -n $AcrName --sku Basic --admin-enabled false -o none
$acrId = Invoke-Az acr show -n $AcrName --query id -o tsv

# --- 5. managed identity + roles ---------------------------------------------
Write-Host "> identity $IdName" -ForegroundColor Yellow
Invoke-Az identity create -g $HostRg -n $IdName -o none
$identity = Invoke-Az identity show -g $HostRg -n $IdName -o json | ConvertFrom-Json
Start-Sleep -Seconds 20   # let the new identity propagate before assigning roles

$sbxRgId = Invoke-Az group show -n $SbxRg --query id -o tsv
Invoke-Az role assignment create --assignee-object-id $identity.principalId --assignee-principal-type ServicePrincipal `
  --role AcrPull --scope $acrId -o none
Invoke-Az role assignment create --assignee-object-id $identity.principalId --assignee-principal-type ServicePrincipal `
  --role Contributor --scope $sbxRgId -o none

# --- 6. Container Apps environment (auto-creates a Log Analytics workspace) --
Write-Host "> Container Apps environment $EnvName (takes a few minutes)" -ForegroundColor Yellow
Invoke-Az containerapp env create -g $HostRg -n $EnvName -l $Location -o none

# --- 7. bearer token + local config ------------------------------------------
$bytes = New-Object byte[] 32
[System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
$token = ([Convert]::ToBase64String($bytes)) -replace '[+/=]', ''

$config = [ordered]@{
  subscriptionId = $sub.id
  location       = $Location
  hostRg         = $HostRg
  sandboxRg      = $SbxRg
  acrName        = $AcrName
  envName        = $EnvName
  identityId     = $identity.id
  appName        = $AppName
  mcpToken       = $token
}
$configPath = Join-Path $PSScriptRoot '../.azsandbox.local.json'
$config | ConvertTo-Json | Set-Content -Path $configPath -Encoding utf8

# --- 8. narrow roles for the container tools (registry, environment, logs) --
& (Join-Path $PSScriptRoot 'grant-roles.ps1')

Write-Host "`nSetup complete. Config + token saved to .azsandbox.local.json (gitignored)." -ForegroundColor Green
Write-Host 'Next: ./deploy/deploy.ps1'

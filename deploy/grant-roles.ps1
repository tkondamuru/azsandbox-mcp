<#
.SYNOPSIS
  Grant the MCP server's managed identity the narrow permissions the container tools need.
  Safe to re-run: existing assignments are skipped.

.DESCRIPTION
  setup.ps1 gave the identity AcrPull on the registry and Contributor on the sandbox RG.
  The Milestone 1 tools also need, each scoped to ONE resource (never the whole host RG):
    Registry   : Container Registry Tasks Contributor          (build_image_from_repo, get_job, wait_job)
                 Container Registry Data Importer and Data Reader (tag_image)
    Environment: Contributor                                   (custom domains + managed certificates,
                                                                and letting sandbox apps join it later)
    Workspace  : Log Analytics Reader                          (get_logs)
    Apps identity id-<prefix>-apps (created here): AcrPull on the registry ONLY - every sandbox app runs with it.
    Apps identity : Managed Identity Operator for the MCP identity  (create_app attaches it to new apps)
  If a narrow registry role does not exist in your tenant, it falls back to Contributor
  on the registry and says so.

.EXAMPLE
  ./deploy/grant-roles.ps1
#>
$ErrorActionPreference = 'Stop'
$cfg = Get-Content (Join-Path $PSScriptRoot '../.azsandbox.local.json') -Raw | ConvertFrom-Json

function Invoke-Az {
  $out = & az @args
  if ($LASTEXITCODE -ne 0) { throw "az $($args -join ' ') failed (exit $LASTEXITCODE)" }
  return $out
}

$principalId = Invoke-Az identity show --ids $cfg.identityId --query principalId -o tsv

function Grant-Role([string]$Role, [string]$Scope, [string]$Label, [string]$Fallback = '') {
  $exists = & az role definition list --name $Role --query "length(@)" -o tsv 2>$null
  if ($LASTEXITCODE -ne 0 -or $exists -eq '0') {
    if (-not $Fallback) { throw "Role '$Role' not found" }
    Write-Host "  role '$Role' not found in this tenant - using '$Fallback' on $Label instead" -ForegroundColor DarkYellow
    $Role = $Fallback
  }
  $have = Invoke-Az role assignment list --assignee $principalId --scope $Scope --role $Role --query "length(@)" -o tsv
  if ($have -ne '0') { Write-Host "  = $Role on $Label (already assigned)"; return }
  Invoke-Az role assignment create --assignee-object-id $principalId --assignee-principal-type ServicePrincipal `
    --role $Role --scope $Scope -o none
  Write-Host "  + $Role on $Label" -ForegroundColor Green
}

# --- pull-only identity for sandbox apps (create_app) ------------------------
# Sandbox apps run untrusted code, and code can request tokens for whatever
# identity it runs with, so apps NEVER get the MCP server's identity. They get
# id-<prefix>-apps, which can only pull images. The MCP identity is allowed to
# ATTACH it to new apps (Managed Identity Operator on it) and nothing more.
$mcpIdentityName = ($cfg.identityId -split '/')[-1]
$appsIdentityName = if ($cfg.PSObject.Properties['appsIdentityName']) { $cfg.appsIdentityName }
                    elseif ($mcpIdentityName -match '-mcp$') { $mcpIdentityName -replace '-mcp$', '-apps' }
                    else { "$mcpIdentityName-apps" }
Write-Host "> pull-only identity for sandbox apps ($appsIdentityName)" -ForegroundColor Yellow
& az identity show -g $cfg.hostRg -n $appsIdentityName -o none 2>$null
if ($LASTEXITCODE -ne 0) {
  Invoke-Az identity create -g $cfg.hostRg -n $appsIdentityName -o none
  Write-Host "  + created $appsIdentityName" -ForegroundColor Green
  Start-Sleep -Seconds 20   # let the new identity propagate before assigning roles
}
$appsIdentity = Invoke-Az identity show -g $cfg.hostRg -n $appsIdentityName -o json | ConvertFrom-Json

# Remove the old self-assignment (MCP identity operating on itself), if present.
$selfOp = Invoke-Az role assignment list --assignee $principalId --scope $cfg.identityId --role 'Managed Identity Operator' --query "[].id" -o tsv
foreach ($id in ($selfOp -split "`n" | Where-Object { $_ })) {
  Invoke-Az role assignment delete --ids $id -o none
  Write-Host '  - removed Managed Identity Operator of the MCP identity on itself' -ForegroundColor Green
}
Grant-Role 'Managed Identity Operator' $appsIdentity.id $appsIdentityName

Write-Host '> resource providers' -ForegroundColor Yellow
# attach_storage creates a storage account per app
$state = Invoke-Az provider show --namespace Microsoft.Storage --query registrationState -o tsv
if ($state -ne 'Registered') { Invoke-Az provider register --namespace Microsoft.Storage --wait | Out-Null; Write-Host '  + Microsoft.Storage registered' -ForegroundColor Green }
else { Write-Host '  = Microsoft.Storage (already registered)' }

Write-Host '> registry' -ForegroundColor Yellow
$acrId = Invoke-Az acr show -n $cfg.acrName --query id -o tsv
# sandbox apps: pull only
$have = Invoke-Az role assignment list --assignee $appsIdentity.principalId --scope $acrId --role AcrPull --query "length(@)" -o tsv
if ($have -eq '0') {
  Invoke-Az role assignment create --assignee-object-id $appsIdentity.principalId --assignee-principal-type ServicePrincipal `
    --role AcrPull --scope $acrId -o none
  Write-Host "  + AcrPull for $appsIdentityName on $($cfg.acrName)" -ForegroundColor Green
} else { Write-Host "  = AcrPull for $appsIdentityName on $($cfg.acrName) (already assigned)" }
# MCP server
Grant-Role 'AcrPull' $acrId $cfg.acrName
Grant-Role 'Container Registry Tasks Contributor' $acrId $cfg.acrName 'Contributor'
Grant-Role 'Container Registry Data Importer and Data Reader' $acrId $cfg.acrName 'Contributor'

Write-Host '> Container Apps environment' -ForegroundColor Yellow
$envId = Invoke-Az containerapp env show -g $cfg.hostRg -n $cfg.envName --query id -o tsv
Grant-Role 'Contributor' $envId $cfg.envName

Write-Host '> Log Analytics workspace' -ForegroundColor Yellow
$customerId = Invoke-Az containerapp env show -g $cfg.hostRg -n $cfg.envName `
  --query properties.appLogsConfiguration.logAnalyticsConfiguration.customerId -o tsv
$wsId = Invoke-Az monitor log-analytics workspace list --query "[?customerId=='$customerId'].id | [0]" -o tsv
if ($wsId) { Grant-Role 'Log Analytics Reader' $wsId 'workspace' }
else { Write-Host "  could not find the workspace with customerId $customerId - get_logs will return 403" -ForegroundColor DarkYellow }

Write-Host "`nRoles granted. New role assignments can take a few minutes to take effect." -ForegroundColor Green

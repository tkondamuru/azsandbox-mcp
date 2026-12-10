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
    Identity   : Managed Identity Operator on itself           (create_app assigns it to new apps)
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

Write-Host '> identity (self-assign, so create_app can attach it to a new app)' -ForegroundColor Yellow
Grant-Role 'Managed Identity Operator' $cfg.identityId 'identity'

Write-Host '> registry' -ForegroundColor Yellow
$acrId = Invoke-Az acr show -n $cfg.acrName --query id -o tsv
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

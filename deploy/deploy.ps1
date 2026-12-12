<#
.SYNOPSIS
  Build the image in Azure (ACR Tasks: az acr build), then create or update the Container App.
  Needs only the az CLI and PowerShell - no Docker, Go or ko on this machine.

.EXAMPLE
  ./deploy/deploy.ps1
#>
$ErrorActionPreference = 'Stop'

# Litestream image used by attach_storage (imported into the ACR once, below).
# Pinned on purpose: 0.5.0 dropped `restore -if-replica-exists` (back in 0.5.1)
# and had restore bugs; 0.5.2 fixed them. Bump here to upgrade every NEW
# attach_storage; apps already attached keep the digest they were given.
$LitestreamVersion = '0.5.2'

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

  # --- 1b. platform images: Litestream for attach_storage (one-time import) --
  $lsRepo = 'litestream/litestream'
  $lsImage = "${lsRepo}:$LitestreamVersion"
  $haveLs = & az acr repository show -n $cfg.acrName --image $lsImage --query digest -o tsv 2>$null
  if ($LASTEXITCODE -ne 0 -or -not $haveLs) {
    Write-Host "> importing $lsImage into $($cfg.acrName) (one time)" -ForegroundColor Yellow
    Invoke-Az acr import -n $cfg.acrName --source "docker.io/$lsImage" --image $lsImage -o none
  } else {
    Write-Host "  $lsImage already in $($cfg.acrName)"
  }

  # --- 2. Azure config for the container tools (env vars, no secrets) --------
  $clientId = Invoke-Az identity show --ids $cfg.identityId --query clientId -o tsv
  $workspaceId = Invoke-Az containerapp env show -g $cfg.hostRg -n $cfg.envName `
    --query properties.appLogsConfiguration.logAnalyticsConfiguration.customerId -o tsv
  # pull-only identity create_app gives sandbox apps (created by grant-roles.ps1)
  $mcpIdentityName = ($cfg.identityId -split '/')[-1]
  $appsIdentityName = if ($cfg.PSObject.Properties['appsIdentityName']) { $cfg.appsIdentityName }
                      elseif ($mcpIdentityName -match '-mcp$') { $mcpIdentityName -replace '-mcp$', '-apps' }
                      else { "$mcpIdentityName-apps" }
  $appsIdentityId = & az identity show -g $cfg.hostRg -n $appsIdentityName --query id -o tsv 2>$null
  if (-not $appsIdentityId) {
    Write-Host "  note: $appsIdentityName not found - run ./deploy/grant-roles.ps1 first; create_app will refuse until then" -ForegroundColor DarkYellow
    $appsIdentityId = ''
  }
  $azureEnv = @(
    "AZURE_SUBSCRIPTION_ID=$($cfg.subscriptionId)",
    "AZURE_SANDBOX_RESOURCE_GROUP=$($cfg.sandboxRg)",
    "AZURE_ACR_NAME=$($cfg.acrName)",
    "AZURE_ACR_RESOURCE_GROUP=$($cfg.hostRg)",
    "AZURE_CLIENT_ID=$clientId",
    "AZURE_LOG_ANALYTICS_WORKSPACE_ID=$workspaceId",
    "AZURE_CONTAINERAPPS_ENVIRONMENT=$($cfg.envName)",
    "AZURE_APPS_IDENTITY_ID=$appsIdentityId",
    "AZURE_CONTAINERAPPS_ENVIRONMENT_RESOURCE_GROUP=$($cfg.hostRg)",
    "AZURE_LITESTREAM_IMAGE=$lsImage",
    # agents may not tag/build/import into the server's own image or the platform Litestream image
    "AZURE_PROTECTED_REPOSITORIES=$repo,$lsRepo"
  )

  # --- 3. create or update the app -------------------------------------------
  & az containerapp show -g $cfg.hostRg -n $cfg.appName -o none 2>$null
  if ($LASTEXITCODE -ne 0) {
    Write-Host "> creating $($cfg.appName)" -ForegroundColor Yellow
    $createArgs = @(
      'containerapp', 'create', '-g', $cfg.hostRg, '-n', $cfg.appName,
      '--environment', $cfg.envName,
      '--image', $image,
      '--user-assigned', $cfg.identityId,
      '--registry-server', $registry, '--registry-identity', $cfg.identityId,
      '--ingress', 'external', '--target-port', '8080',
      '--secrets', "mcp-token=$($cfg.mcpToken)",
      '--cpu', '0.25', '--memory', '0.5Gi',
      '--min-replicas', '0', '--max-replicas', '1',
      '--env-vars', 'MCP_TOKEN=secretref:mcp-token'
    ) + $azureEnv + @('-o', 'none')
    Invoke-Az @createArgs
  } else {
    Write-Host "> updating $($cfg.appName)" -ForegroundColor Yellow
    # --set-env-vars merges: MCP_TOKEN and anything else already set is kept
    $updateArgs = @('containerapp', 'update', '-g', $cfg.hostRg, '-n', $cfg.appName,
      '--image', $image, '--set-env-vars') + $azureEnv + @('-o', 'none')
    Invoke-Az @updateArgs
  }

  $fqdn = Invoke-Az containerapp show -g $cfg.hostRg -n $cfg.appName --query properties.configuration.ingress.fqdn -o tsv
  Write-Host "`nDeployed $version." -ForegroundColor Green
  Write-Host "  Health: https://$fqdn/healthz"
  Write-Host "  MCP:    https://$fqdn/mcp"
  Write-Host "Next: ./deploy/test.ps1"
}
finally { Pop-Location }

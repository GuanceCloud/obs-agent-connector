param(
  [string]$Version = "latest",
  [string]$InstallDir = "",
  [string]$ConfigDir = "",
  [string]$DownloadBaseUrl = "",
  [string]$PluginSource = "",
  [string]$PluginBaseUrl = "",
  [string]$Endpoint = "",
  [string]$XToken = "",
  [string[]]$Tag = @(),
  [switch]$BinaryOnly,
  [switch]$NoPathUpdate
)

$ErrorActionPreference = "Stop"

$AppName = "obs-agent-connector"
$ScriptPath = $MyInvocation.MyCommand.Path
$EndpointWasProvided = [bool]$Endpoint

function Assert-TagAssignments {
  param([AllowEmptyCollection()][string[]]$Assignments)

  foreach ($Assignment in @($Assignments)) {
    if ((-not $Assignment) -or (-not $Assignment.Contains("=")) -or ($Assignment.IndexOf("=") -le 0)) {
      throw "tag must use KEY=VALUE format"
    }

    $ValueStart = $Assignment.IndexOf("=") + 1
    $Value = $Assignment.Substring($ValueStart)
    if ($Value -match ',\s*[^,=\s]+\s*=') {
      throw "comma-separated tag assignments are ambiguous; pass one value per tag, for example -Tag @('user_id=user-123', 'user_name=Guance'). A comma remains valid inside a single tag value when the text after it is not another KEY=VALUE assignment."
    }
  }
}

function Get-DownloadBaseFromEndpoint {
  param([string]$Value)

  if ([string]::IsNullOrWhiteSpace($Value)) {
    return ""
  }
  $Uri = $null
  if (-not [System.Uri]::TryCreate($Value, [System.UriKind]::Absolute, [ref]$Uri)) {
    return ""
  }
  if (($Uri.Scheme -ne "http") -and ($Uri.Scheme -ne "https")) {
    return ""
  }
  if ([string]::IsNullOrWhiteSpace($Uri.DnsSafeHost) -or
      ([System.Uri]::CheckHostName($Uri.DnsSafeHost) -ne [System.UriHostNameType]::Dns)) {
    return ""
  }
  $Parts = $Uri.DnsSafeHost.TrimEnd(".").Split(".")
  if ($Parts.Count -lt 2) {
    return ""
  }
  $RootDomain = "$($Parts[$Parts.Count - 2]).$($Parts[$Parts.Count - 1])"
  return "https://static.$RootDomain/obs-agent-connector"
}

function Get-PluginBaseFromDownloadBase {
  param([string]$Value)

  if (-not $Value) {
    return ""
  }
  $Trimmed = $Value.TrimEnd("/")
  if ($Trimmed -match '^https?://github\.com/[^/]+/[^/]+/releases/download/[^/]+$') {
    return ""
  }
  $SlashIndex = $Trimmed.LastIndexOf("/")
  if ($SlashIndex -lt 0) {
    return $Trimmed
  }
  return "$($Trimmed.Substring(0, $SlashIndex))/agent_plugins"
}

function Get-NormalizedOssPluginBase {
  param([string]$Value)

  $Trimmed = $Value.TrimEnd("/")
  if ($Trimmed.EndsWith("/agent_plugins", [System.StringComparison]::OrdinalIgnoreCase)) {
    return $Trimmed
  }
  return "$Trimmed/agent_plugins"
}

# Dot-sourcing exposes validation and URL helpers to the Windows contract test
# without downloading or installing release assets.
if ($MyInvocation.InvocationName -eq ".") {
  return
}

if ((-not $PSBoundParameters.ContainsKey("ConfigDir")) -and $env:OBS_AGENT_CONNECTOR_CONFIG) {
  $ConfigDir = Split-Path -Parent $env:OBS_AGENT_CONNECTOR_CONFIG
}
if (-not $ConfigDir) {
  $ConfigDir = Join-Path $HOME ".obs-agent-connector"
}
$ConfigPath = Join-Path $ConfigDir "config.json"
if ((-not $PSBoundParameters.ContainsKey("ConfigDir")) -and $env:OBS_AGENT_CONNECTOR_CONFIG) {
  $ConfigPath = $env:OBS_AGENT_CONNECTOR_CONFIG
}
$ReceiverConfigPath = Join-Path (Join-Path (Split-Path -Parent $ConfigPath) "receiver") "config.json"

if (-not $DownloadBaseUrl) {
  $DownloadBaseUrl = $env:DOWNLOAD_BASE_URL
}
if (-not $DownloadBaseUrl) {
  $DownloadBaseUrl = $env:OBS_AGENT_CONNECTOR_OSS_ENDPOINT
}

if (-not $DownloadBaseUrl) {
  if ($EndpointWasProvided) {
    $DownloadBaseUrl = Get-DownloadBaseFromEndpoint -Value $Endpoint
  }
  else {
    $DownloadBaseUrl = Get-DownloadBaseFromEndpoint -Value $Endpoint
  }
}
if (-not $PluginSource) {
  $PluginSource = "oss"
}
if ((-not $PluginBaseUrl) -and ($PluginSource -eq "oss")) {
  $PluginBaseUrl = Get-PluginBaseFromDownloadBase -Value $DownloadBaseUrl
  if (-not $PluginBaseUrl) {
    $PluginBaseUrl = Get-PluginBaseFromDownloadBase -Value (Get-DownloadBaseFromEndpoint -Value $Endpoint)
  }
  if (-not $PluginBaseUrl) {
    $PluginBaseUrl = "https://static.guance.com/agent_plugins"
  }
}
if (-not $DownloadBaseUrl) {
  throw "download_base_url is required; pass -DownloadBaseUrl <url> or set DOWNLOAD_BASE_URL / OBS_AGENT_CONNECTOR_OSS_ENDPOINT"
}
if (($PluginSource -eq "github") -and (-not $PluginBaseUrl)) {
  throw "plugin_base_url is required when plugin_source=github; pass -PluginBaseUrl <url>"
}
if ($PluginSource -eq "oss") {
  $PluginBaseUrl = Get-NormalizedOssPluginBase -Value $PluginBaseUrl
}
Assert-TagAssignments -Assignments $Tag
if ((-not $BinaryOnly) -and (-not $Endpoint)) {
  throw "endpoint is required; pass -Endpoint <url>"
}
if ((-not $BinaryOnly) -and (-not $XToken)) {
  throw "x-token is required; pass -XToken <token>"
}
$DownloadBaseUrl = $DownloadBaseUrl.TrimEnd("/")
$PluginBaseUrl = $PluginBaseUrl.TrimEnd("/")

if (-not $InstallDir) {
  $InstallDir = Join-Path ([Environment]::GetFolderPath("LocalApplicationData")) "Programs\obs-agent-connector\bin"
}

function Get-LatestVersion {
  $latestUrl = "$DownloadBaseUrl/latest.txt?v=$([DateTimeOffset]::UtcNow.ToUnixTimeSeconds())"
  return (Invoke-RestMethod -Uri $latestUrl).ToString().Trim()
}

function Add-CacheKey {
  param(
    [string]$Url,
    [string]$Key
  )

  $Uri = [System.Uri]$Url
  if (($Uri.Scheme -ne "http") -and ($Uri.Scheme -ne "https")) {
    return $Url
  }
  return "${Url}?v=$([System.Uri]::EscapeDataString($Key))"
}

if ($Version -eq "latest") {
  $Version = Get-LatestVersion
  if (-not $Version) {
    throw "Failed to resolve latest version from $DownloadBaseUrl/latest.txt"
  }
}

$processorArchitecture = $env:PROCESSOR_ARCHITECTURE
if ($env:PROCESSOR_ARCHITEW6432) {
  $processorArchitecture = $env:PROCESSOR_ARCHITEW6432
}

switch ($processorArchitecture.ToUpperInvariant()) {
  "AMD64" { $GoArch = "amd64" }
  "ARM64" { $GoArch = "arm64" }
  default { throw "Unsupported architecture: $processorArchitecture" }
}

$AssetBaseName = "$AppName-windows-$GoArch"
$AssetName = "$AssetBaseName.zip"
$BinaryName = "$AssetBaseName.exe"
$DownloadUrl = Add-CacheKey -Url "$DownloadBaseUrl/$AssetName" -Key $Version
$ChecksumsUrl = Add-CacheKey -Url "$DownloadBaseUrl/SHA256SUMS" -Key $Version
$TempDir = Join-Path ([System.IO.Path]::GetTempPath()) ([System.Guid]::NewGuid().ToString("N"))
$ReceiverUpgradePending = $false
$ReceiverBinaryChanged = $false
$ReceiverOldCapable = $false
$ReceiverNewCapable = $false
$ReceiverResumeOwned = $false
$ConnectorPath = Join-Path $InstallDir "$AppName.exe"
$StagedBinary = $null

try {
  New-Item -ItemType Directory -Path $TempDir | Out-Null
  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  New-Item -ItemType Directory -Force -Path $ConfigDir | Out-Null

  $ZipPath = Join-Path $TempDir $AssetName
  $ChecksumsPath = Join-Path $TempDir "SHA256SUMS"
  Invoke-WebRequest -Uri $DownloadUrl -OutFile $ZipPath
  Invoke-WebRequest -Uri $ChecksumsUrl -OutFile $ChecksumsPath

  $ExpectedHash = $null
  foreach ($Line in Get-Content -LiteralPath $ChecksumsPath) {
    $Parts = $Line.Trim() -split "\s+"
    if (($Parts.Count -ge 2) -and ($Parts[1].TrimStart("*") -eq $AssetName)) {
      $ExpectedHash = $Parts[0].ToLowerInvariant()
      break
    }
  }
  if (-not $ExpectedHash) {
    throw "Checksum entry not found for $AssetName"
  }
  $ActualHash = (Get-FileHash -LiteralPath $ZipPath -Algorithm SHA256).Hash.ToLowerInvariant()
  if ($ActualHash -ne $ExpectedHash) {
    throw "Checksum verification failed for $AssetName"
  }
  Write-Host "Verified SHA-256 for $AssetName"

  Expand-Archive -LiteralPath $ZipPath -DestinationPath $TempDir -Force

  if (-not $BinaryOnly) {
    $ExtractedConnectorPath = Join-Path $TempDir $BinaryName
    $ProbeConfigPath = Join-Path $TempDir "capability-probe-config.json"
    $ProbeArgs = @(
      "internal", "merge-config",
      "--path", $ProbeConfigPath,
      "--download-base-url", "https://example.invalid/obs-agent-connector",
      "--plugin-source", "oss",
      "--plugin-base-url", "https://example.invalid",
      "--endpoint", "https://example.invalid",
      "--x-token", "capability-probe"
    )
    & $ExtractedConnectorPath @ProbeArgs *> $null
    if ($LASTEXITCODE -ne 0) {
      throw "Downloaded $AppName $Version is incompatible with this installer (missing internal merge-config support). Use the installer from the same published release, or build the current source tree for development validation."
    }
    Remove-Item -LiteralPath $ProbeConfigPath -Force
  }

  $ExtractedConnectorPath = Join-Path $TempDir $BinaryName
  & $ExtractedConnectorPath receiver --help *> $null
  $ReceiverNewCapable = ($LASTEXITCODE -eq 0)
  $ReceiverOwnerPath = Join-Path (Join-Path (Join-Path $HOME ".obs-agent-connector") "receiver") "service-owner.json"
  $ReceiverResumeOwned = Test-Path -LiteralPath $ReceiverOwnerPath
  if ($ReceiverResumeOwned -and (-not $ReceiverNewCapable)) {
    throw "The downloaded release cannot preserve the installed shared receiver service."
  }
  $StagedBinary = Join-Path $InstallDir (".$AppName-new-" + [guid]::NewGuid().ToString("N") + ".exe")
  Copy-Item -LiteralPath $ExtractedConnectorPath -Destination $StagedBinary -Force
  if (Test-Path -LiteralPath $ConnectorPath) {
    Copy-Item -LiteralPath $ConnectorPath -Destination (Join-Path $TempDir "previous-binary.exe") -Force
    & $ConnectorPath receiver --help *> $null
    $ReceiverOldCapable = ($LASTEXITCODE -eq 0)
    if ($ReceiverOldCapable) {
      $ReceiverUpgradePending = $true
      & $ConnectorPath receiver prepare-upgrade
      if ($LASTEXITCODE -ne 0) { throw "Failed to stop the shared receiver before replacing its executable." }
    }
    elseif ($ReceiverResumeOwned) {
      # The verified candidate can validate a paused owner left by a different
      # receiver-capable binary. The core guard refuses active or uncertain state.
      & $ExtractedConnectorPath receiver prepare-upgrade
      if ($LASTEXITCODE -ne 0) {
        throw "The installed binary cannot safely stop the registered receiver service."
      }
      $ReceiverUpgradePending = $true
    }
    [System.IO.File]::Replace($StagedBinary, $ConnectorPath, [NullString]::Value)
  }
  else {
    [System.IO.File]::Move($StagedBinary, $ConnectorPath)
  }
  $StagedBinary = $null
  $ReceiverBinaryChanged = $true

  if (-not $BinaryOnly) {
    $ConnectorPath = Join-Path $InstallDir "$AppName.exe"
    $GlobalTagsValue = @($Tag) -join "`n"
    $MergeArgs = @(
      "internal", "merge-config",
      "--path", $ConfigPath,
      "--download-base-url", $DownloadBaseUrl,
      "--plugin-source", $PluginSource,
      "--plugin-base-url", $PluginBaseUrl,
      "--endpoint", $Endpoint,
      "--x-token", $XToken
    )
    if ($GlobalTagsValue) {
      $MergeArgs += @("--global-tags", $GlobalTagsValue)
    }
    & $ConnectorPath @MergeArgs
    if ($LASTEXITCODE -ne 0) {
      throw "Failed to merge connector config"
    }
  }

  # Reconcile for binary-only updates too. Disabled or absent configuration does
  # not register a scheduled task or start a process.
  if ($ReceiverNewCapable) {
    $ReceiverUpgradePending = $true
    if ($ReceiverResumeOwned) {
      & $ConnectorPath receiver reconcile
    }
    else {
      & $ConnectorPath receiver reconcile --config $ReceiverConfigPath
    }
    if ($LASTEXITCODE -ne 0) { throw "Failed to reconcile the shared receiver service." }
  }
  $ReceiverUpgradePending = $false

  if (-not $NoPathUpdate) {
    $UserPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $PathItems = @()
    if ($UserPath) {
      $PathItems = $UserPath -split ";"
    }
    if ($PathItems -notcontains $InstallDir) {
      $NextUserPath = if ($UserPath) { "$UserPath;$InstallDir" } else { $InstallDir }
      [Environment]::SetEnvironmentVariable("Path", $NextUserPath, "User")
    }
    $CurrentPathItems = $env:Path -split ";"
    if ($CurrentPathItems -notcontains $InstallDir) {
      $env:Path = "$InstallDir;$env:Path"
    }
  }

  Write-Host "Installed $AppName $Version to $(Join-Path $InstallDir "$AppName.exe")"
  if (-not $BinaryOnly) {
    Write-Host "Wrote config to $ConfigPath"
  }
  if ($NoPathUpdate) {
    Write-Host "PATH update skipped."
  }
}
catch {
  $InstallError = $_
  if ($ReceiverUpgradePending) {
    if ($ReceiverBinaryChanged -and $ReceiverNewCapable) {
      & $ConnectorPath receiver prepare-upgrade
      if ($LASTEXITCODE -ne 0) {
        Write-Warning "Could not stop the new receiver; the executable was not rolled back."
        throw $InstallError
      }
    }
    $PreviousBinary = Join-Path $TempDir "previous-binary.exe"
    if ($ReceiverBinaryChanged -and (Test-Path -LiteralPath $PreviousBinary)) {
      Copy-Item -LiteralPath $PreviousBinary -Destination $ConnectorPath -Force
      Write-Warning "Restored the previous connector binary after installation failed."
    }
    if ($ReceiverOldCapable) {
      if ($ReceiverResumeOwned) { & $ConnectorPath receiver reconcile }
      else { & $ConnectorPath receiver reconcile --config $ReceiverConfigPath }
      if ($LASTEXITCODE -ne 0) { Write-Warning "Failed to restore the previous receiver service." }
    }
  }
  throw $InstallError
}
finally {
  if ($StagedBinary -and (Test-Path -LiteralPath $StagedBinary)) {
    Remove-Item -LiteralPath $StagedBinary -Force
  }
  if (Test-Path -LiteralPath $TempDir) {
    Remove-Item -LiteralPath $TempDir -Recurse -Force
  }
}

if ($ScriptPath -and (Test-Path -LiteralPath $ScriptPath)) {
  Start-Process -FilePath "cmd.exe" -ArgumentList "/c ping 127.0.0.1 -n 2 > nul & del /f /q `"$ScriptPath`"" -WindowStyle Hidden | Out-Null
}

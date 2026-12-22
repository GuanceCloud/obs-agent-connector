$ErrorActionPreference = "Stop"

. (Join-Path $PSScriptRoot "install.ps1")

function Assert-ThrowsWithMessage {
  param(
    [scriptblock]$Action,
    [string]$ExpectedMessage
  )

  try {
    & $Action
  }
  catch {
    if ($_.Exception.Message -notlike "*$ExpectedMessage*") {
      throw "Expected error containing '$ExpectedMessage', got '$($_.Exception.Message)'"
    }
    return
  }
  throw "Expected action to fail with an error containing '$ExpectedMessage'"
}

$UnicodeUserName = -join [char[]](0x6D4B, 0x8BD5, 0x7528, 0x6237)

Assert-TagAssignments -Assignments @(
  "user_id=user-redacted",
  "user_name=$UnicodeUserName",
  "env=prod"
)
Assert-TagAssignments -Assignments @("regions=us-east,us-west")

Assert-ThrowsWithMessage {
  Assert-TagAssignments -Assignments @("user_id=user-redacted,user_name=$UnicodeUserName,env=prod")
} "comma-separated tag assignments are ambiguous"

Assert-ThrowsWithMessage {
  Assert-TagAssignments -Assignments @("missing-value-separator")
} "tag must use KEY=VALUE format"

foreach ($Value in @($null, "", "   ", "relative/path", "//example.com/path", "https://", "https://bad host/path", "file:///tmp/example.com", "ftp://example.com", "mailto:user@example.com", "http://localhost", "http://127.0.0.1", "http://[::1]")) {
  $Actual = Get-DownloadBaseFromEndpoint -Value $Value
  if ($Actual -ne "") {
    throw "Expected no derived download base for '$Value', got '$Actual'"
  }
}

foreach ($Value in @("https://llm-openway.guance.com", "http://llm-openway.guance.com:8080/path", "https://llm-openway.guance.com./path")) {
  $Actual = Get-DownloadBaseFromEndpoint -Value $Value
  if ($Actual -ne "https://static.guance.com/obs-agent-connector") {
    throw "Unexpected derived download base for '$Value': '$Actual'"
  }
}

# Reproduce BinaryOnly RC installation without Endpoint or PluginBaseUrl.
# Evaluate only the installer's actual URL-resolution block: no network or writes.
$InstallerText = Get-Content -LiteralPath (Join-Path $PSScriptRoot "install.ps1") -Raw
$Start = $InstallerText.IndexOf('if (-not $DownloadBaseUrl) {', $InstallerText.IndexOf('function Get-NormalizedOssPluginBase'))
$End = $InstallerText.IndexOf('Assert-TagAssignments -Assignments $Tag', $Start)
if (($Start -lt 0) -or ($End -le $Start)) {
  throw "Installer URL-resolution block not found"
}
& {
  $DownloadBaseUrl = "https://github.com/GuanceCloud/obs-agent-connector/releases/download/v0.1.31-rc1"
  $Endpoint = ""
  $EndpointWasProvided = $false
  $PluginSource = ""
  $PluginBaseUrl = ""
  . ([scriptblock]::Create($InstallerText.Substring($Start, $End - $Start)))
  if ($DownloadBaseUrl -ne "https://github.com/GuanceCloud/obs-agent-connector/releases/download/v0.1.31-rc1") {
    throw "Explicit RC download base changed"
  }
  if (($PluginSource -ne "oss") -or ($PluginBaseUrl -ne "https://static.guance.com/agent_plugins")) {
    throw "Expected default OSS plugin fallback without an endpoint"
  }
}

# Exercise the actual pre-replacement receiver guard without downloading assets,
# starting services or replacing files. Native exit codes remain explicit.
$GuardStart = $InstallerText.IndexOf('    & $ConnectorPath receiver --help')
$GuardEnd = $InstallerText.IndexOf('    [System.IO.File]::Replace(', $GuardStart)
if (($GuardStart -lt 0) -or ($GuardEnd -le $GuardStart)) {
  throw "Installer receiver upgrade guard not found"
}
$ReceiverGuard = [scriptblock]::Create($InstallerText.Substring($GuardStart, $GuardEnd - $GuardStart))

function Invoke-FixtureInstalledConnector {
  $script:ReceiverCalls.Add("old $($args -join ' ')")
  if (($args.Count -ne 2) -or ($args[0] -ne "receiver")) {
    throw "Unexpected installed connector arguments"
  }
  switch ($args[1]) {
    "--help" { $global:LASTEXITCODE = if ($script:FixtureOldCapable) { 0 } else { 1 } }
    "prepare-upgrade" { $global:LASTEXITCODE = $script:FixtureOldPrepareExit }
    default { throw "Unexpected installed connector operation" }
  }
}

function Invoke-FixtureCandidateConnector {
  $script:ReceiverCalls.Add("candidate $($args -join ' ')")
  if (($args.Count -ne 2) -or ($args[0] -ne "receiver") -or ($args[1] -ne "prepare-upgrade")) {
    throw "Unexpected candidate connector arguments"
  }
  $global:LASTEXITCODE = $script:FixtureCandidatePrepareExit
}

$PreviousNativeExit = Get-Variable -Name LASTEXITCODE -Scope Global -ErrorAction SilentlyContinue
$HadNativeExit = $null -ne $PreviousNativeExit
$PreviousNativeExitValue = if ($HadNativeExit) { $PreviousNativeExit.Value } else { $null }
try {
  foreach ($Case in @(
    @{ Name = "legacy without owner"; OldCapable = $false; Owned = $false; OldExit = 0; CandidateExit = 9; Pending = $false; Error = ""; Calls = @("old receiver --help") },
    @{ Name = "legacy with confirmed paused owner"; OldCapable = $false; Owned = $true; OldExit = 0; CandidateExit = 0; Pending = $true; Error = ""; Calls = @("old receiver --help", "candidate receiver prepare-upgrade") },
    @{ Name = "legacy with unsafe owner"; OldCapable = $false; Owned = $true; OldExit = 0; CandidateExit = 1; Pending = $false; Error = "cannot safely stop"; Calls = @("old receiver --help", "candidate receiver prepare-upgrade") },
    @{ Name = "legacy with uncertain owner"; OldCapable = $false; Owned = $true; OldExit = 0; CandidateExit = 2; Pending = $false; Error = "cannot safely stop"; Calls = @("old receiver --help", "candidate receiver prepare-upgrade") },
    @{ Name = "receiver-capable installed binary"; OldCapable = $true; Owned = $true; OldExit = 0; CandidateExit = 9; Pending = $true; Error = ""; Calls = @("old receiver --help", "old receiver prepare-upgrade") },
    @{ Name = "installed receiver stop failed"; OldCapable = $true; Owned = $true; OldExit = 1; CandidateExit = 0; Pending = $true; Error = "Failed to stop"; Calls = @("old receiver --help", "old receiver prepare-upgrade") }
  )) {
    $script:ReceiverCalls = [System.Collections.Generic.List[string]]::new()
    $script:FixtureOldCapable = $Case.OldCapable
    $script:FixtureOldPrepareExit = $Case.OldExit
    $script:FixtureCandidatePrepareExit = $Case.CandidateExit
    $ConnectorPath = "Invoke-FixtureInstalledConnector"
    $ExtractedConnectorPath = "Invoke-FixtureCandidateConnector"
    $ReceiverResumeOwned = $Case.Owned
    $ReceiverUpgradePending = $false
    $ReceiverOldCapable = $false
    $ReachedReplacement = $false
    $Failure = ""
    try {
      . $ReceiverGuard
      $ReachedReplacement = $true
    }
    catch {
      $Failure = $_.Exception.Message
    }
    if ($Case.Error) {
      if ($ReachedReplacement -or ($Failure -notlike "*$($Case.Error)*")) {
        throw "Expected receiver guard refusal for '$($Case.Name)', got '$Failure'"
      }
    }
    elseif ((-not $ReachedReplacement) -or $Failure) {
      throw "Unexpected receiver guard refusal for '$($Case.Name)': '$Failure'"
    }
    if (($ReceiverCalls -join "|") -ne ($Case.Calls -join "|")) {
      throw "Unexpected receiver operations for '$($Case.Name)': $($ReceiverCalls -join ', ')"
    }
    if (($ReceiverUpgradePending -ne $Case.Pending) -or ($ReceiverOldCapable -ne $Case.OldCapable)) {
      throw "Unexpected receiver rollback flags for '$($Case.Name)'"
    }
  }
}
finally {
  if ($HadNativeExit) {
    $global:LASTEXITCODE = $PreviousNativeExitValue
  }
  else {
    Remove-Variable -Name LASTEXITCODE -Scope Global -ErrorAction SilentlyContinue
  }
}

# Execute the installer's actual replacement statement against disposable files.
# On Windows PowerShell 5.1, an untyped $null becomes an empty backup path;
# a CLR null must replace the destination without creating a backup file.
$ReplaceLines = @($InstallerText -split "`r?`n" | Where-Object { $_ -match '^\s*\[System\.IO\.File\]::Replace\(' })
if ($ReplaceLines.Count -ne 1) {
  throw "Installer atomic replacement statement not found or ambiguous"
}
$Replacement = [scriptblock]::Create($ReplaceLines[0])
$ReplacementDirectory = Join-Path ([System.IO.Path]::GetTempPath()) ([System.Guid]::NewGuid().ToString("N"))
try {
  [System.IO.Directory]::CreateDirectory($ReplacementDirectory) | Out-Null
  $StagedBinary = Join-Path $ReplacementDirectory "staged.exe"
  $ConnectorPath = Join-Path $ReplacementDirectory "installed.exe"
  [System.IO.File]::WriteAllText($StagedBinary, "candidate fixture")
  [System.IO.File]::WriteAllText($ConnectorPath, "installed fixture")
  . $Replacement
  if (([System.IO.File]::ReadAllText($ConnectorPath) -ne "candidate fixture") -or (Test-Path -LiteralPath $StagedBinary)) {
    throw "Installer atomic replacement did not consume the candidate and replace the destination"
  }
  if (@(Get-ChildItem -LiteralPath $ReplacementDirectory -File).Count -ne 1) {
    throw "Installer replacement unexpectedly retained a backup file"
  }
}
finally {
  if (Test-Path -LiteralPath $ReplacementDirectory) {
    Remove-Item -LiteralPath $ReplacementDirectory -Recurse -Force
  }
}

Write-Host "PowerShell installer contract tests passed."

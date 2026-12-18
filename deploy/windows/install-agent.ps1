#Requires -RunAsAdministrator
# Run with a trusted binary and a dedicated, administrator-controlled local data directory.
# First install: set DUOBEI_ENROLL_TOKEN in this PowerShell process only, then run
# .\install-agent.ps1 -ServerUrl https://panel.example.com
# Reuse an enrolled identity by leaving DUOBEI_ENROLL_TOKEN unset.
param(
  [string]$BinaryPath = "C:\Program Files\Duobei\duobei.exe",
  [string]$StateDir = "C:\ProgramData\Duobei\agent",
  [Parameter(Mandatory = $true)][uri]$ServerUrl,
  [switch]$EnableLongPaths
)

$ErrorActionPreference = "Stop"
if (-not $ServerUrl.IsAbsoluteUri -or $ServerUrl.Scheme -notin @('https', 'wss', 'http', 'ws') -or
    -not $ServerUrl.Host -or $ServerUrl.UserInfo -or $ServerUrl.Fragment -or $ServerUrl.Query -or
    ($ServerUrl.Scheme -in @('http', 'ws') -and -not $ServerUrl.IsLoopback)) {
  throw 'Provide the HTTPS control plane base URL without credentials, query or fragment.'
}
# Enrollment uses HTTP(S); the agent converts it to WS(S) and appends the connect path.
$base = $ServerUrl.AbsoluteUri.TrimEnd('/') -replace '^wss:', 'https:' -replace '^ws:', 'http:'
$base = $base -replace '/agent/v1/connect$', ''
if ($base -match '["%\s]') { throw 'Use a base URL without escaped characters or whitespace.' }
if (Get-Service -Name DuobeiAgent -ErrorAction SilentlyContinue) {
  throw 'DuobeiAgent is already installed. Stop and remove the old service before reinstalling.'
}
foreach ($path in @($BinaryPath, $StateDir)) {
  if ($path -notmatch '^[A-Za-z]:\\' -or $path -match '["%\r\n]') { throw 'Use absolute local paths.' }
}
$BinaryPath = [IO.Path]::GetFullPath($BinaryPath)
$StateDir = [IO.Path]::GetFullPath($StateDir).TrimEnd('\')
if (-not (Test-Path -LiteralPath $BinaryPath -PathType Leaf)) { throw 'Agent binary not found.' }
if ($StateDir.Length -le 3) { throw 'Do not use a drive root for agent state.' }
if ([Environment]::GetEnvironmentVariable('DUOBEI_ENROLL_TOKEN', 'Machine')) {
  throw 'Remove the machine-wide enrollment token. Set it only in this installer process.'
}

# Validate existing parents before creating a directory as administrator.
for ($parent = [IO.DirectoryInfo]::new($StateDir); $null -ne $parent; $parent = $parent.Parent) {
  if ($parent.Exists -and ($parent.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    throw 'State directory must not traverse a reparse point.'
  }
}
$dir = [IO.Directory]::CreateDirectory($StateDir)
$identity = Join-Path $StateDir 'identity.json'
if (Test-Path -LiteralPath $identity -PathType Leaf) {
  if ((Get-Item -LiteralPath $identity -Force).Attributes -band [IO.FileAttributes]::ReparsePoint) {
    throw 'Agent identity must be a regular file.'
  }
} elseif ($dir.GetFileSystemInfos().Length) {
  throw 'Use an empty directory or an existing Duobei agent state directory.'
}
# Well-known SIDs work on localized Windows systems as well.
$acl = [Security.AccessControl.DirectorySecurity]::new()
$acl.SetAccessRuleProtection($true, $false)
foreach ($sid in @('S-1-5-18', 'S-1-5-32-544')) {
  $principal = [Security.Principal.SecurityIdentifier]::new($sid)
  $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new(
    $principal, 'FullControl', 'ContainerInherit, ObjectInherit', 'None', 'Allow'))
}
Set-Acl -LiteralPath $StateDir -AclObject $acl

if ($env:DUOBEI_ENROLL_TOKEN) {
  try {
    & $BinaryPath agent --server $base --state-dir $StateDir --probe
    if ($LASTEXITCODE -ne 0) { throw 'Agent enrollment failed.' }
  } finally {
    Remove-Item Env:DUOBEI_ENROLL_TOKEN -ErrorAction SilentlyContinue
  }
}
if (-not (Test-Path -LiteralPath $identity -PathType Leaf) -or
    -not (Get-Content -LiteralPath $identity -Raw | ConvertFrom-Json).deviceId) {
  throw 'Agent not enrolled. Set DUOBEI_ENROLL_TOKEN in this process and retry.'
}
if ($EnableLongPaths) {
  Set-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\FileSystem' -Name LongPathsEnabled -Value 1 -Type DWord
}

# New-Service preserves quotes around paths with spaces on Windows PowerShell 5.1.
$binCmd = '"{0}" agent --server "{1}" --state-dir "{2}"' -f $BinaryPath, $base, $StateDir
New-Service -Name DuobeiAgent -BinaryPathName $binCmd -StartupType Automatic -DisplayName 'Duobei Backup Agent' | Out-Null
& "$env:SystemRoot\System32\sc.exe" failure DuobeiAgent reset= 86400 actions= restart/5000/restart/15000/restart/60000
if ($LASTEXITCODE -ne 0) { throw 'Could not configure service recovery.' }
Start-Service -Name DuobeiAgent

Write-Host "DuobeiAgent service installed and started. StateDir: $StateDir"

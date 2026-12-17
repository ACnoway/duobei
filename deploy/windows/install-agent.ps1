# Duobei Windows Desktop Agent Installer (Task 6.02)
# Run in an elevated PowerShell prompt to register the Windows Service and enable long paths.
param(
  [string]$BinaryPath = "C:\Program Files\Duobei\duobei.exe",
  [string]$StateDir = "C:\ProgramData\Duobei\agent",
  [string]$ServerUrl = "wss://panel.example/agent/v1/connect"
)

$ErrorActionPreference = "Stop"
New-Item -ItemType Directory -Force -Path $StateDir | Out-Null

# Enable Windows LongPathsEnabled (>260 char CJK/nested paths)
$fsKey = "HKLM:\SYSTEM\CurrentControlSet\Control\FileSystem"
if (Test-Path $fsKey) {
  Set-ItemProperty -Path $fsKey -Name "LongPathsEnabled" -Value 1 -Type DWord -ErrorAction SilentlyContinue
}

# Restrict state directory ACL to SYSTEM & Administrators
icacls $StateDir /inheritance:r /grant:r "SYSTEM:(OI)(CI)F" "Administrators:(OI)(CI)F" | Out-Null

# Register Windows Service
$binCmd = "`"$BinaryPath`" agent --server `"$ServerUrl`" --state-dir `"$StateDir`""
sc.exe create DuobeiAgent binPath= $binCmd start= auto DisplayName= "Duobei Backup Agent"
sc.exe failure DuobeiAgent reset= 86400 actions= restart/5000/restart/15000/restart/60000
sc.exe start DuobeiAgent

Write-Host "DuobeiAgent service installed and started. StateDir: $StateDir"

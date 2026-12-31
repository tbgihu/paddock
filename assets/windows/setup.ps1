# First-logon provisioning of the Paddock Windows base image. Runs once, then restarts into
# update.ps1, which brings Windows' updates, seals the image and powers off.
# Installs only what GitHub's own steps need and the hosted image provides by default:
# OpenSSH (for the controller), PowerShell 7 (`shell: pwsh`), Git + Git Bash (`shell: bash`,
# actions/checkout). Everything else (node, python, uv, ...) the workflow's setup-* actions fetch.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
# What it says is on its window, which the build's screenshots show, and in
# C:\paddock-setup.log. A failure powers off too, without C:\paddock-setup.done: the
# build's smoke test then says so, rather than the VM sitting at the desktop for good.
# The failure stays on the screen for two minutes first, so a screenshot shows it.
Start-Transcript -Force -Path C:\paddock-setup.log | Out-Null
trap {
  Write-Host -ForegroundColor Red "setup failed: $_"
  Start-Sleep 120; Stop-Transcript | Out-Null; Stop-Computer -Force; break
}

# --- network (virtio-net driver from virtio-win, arm64)
Write-Host 'Paddock: network'
# The network coming up is an outside event, not work that may be slow: it gets 360
# tries 5 s apart (30 minutes or more, each try taking as long as it takes).
pnputil /add-driver "$here\drivers\*.inf" /subdirs /install | Out-Null
for ($i = 0; -not (Test-NetConnection github.com -Port 443 -InformationLevel Quiet); $i++) {
  if ($i -gt 360) { throw 'no network' }; Start-Sleep 5
}
[Net.ServicePointManager]::SecurityProtocol = 'Tls12'
# The newest release asset matching $pattern, checked against the SHA-256 the project
# publishes ($hashOf: release -> asset name -> hex digest); nothing unverified is run.
function Get-Release($repo, $pattern, $hashOf) {
  $r = Invoke-RestMethod "https://api.github.com/repos/$repo/releases/latest" -Headers @{ 'User-Agent' = 'paddock' }
  $a = $r.assets | Where-Object name -Match $pattern | Select-Object -First 1
  if (-not $a) { throw "no asset $pattern in $repo" }
  $out = Join-Path $env:TEMP $a.name
  Invoke-WebRequest $a.browser_download_url -OutFile $out -UseBasicParsing
  if ($hashOf) {
    $want = & $hashOf $r $a.name
    $got = (Get-FileHash -Algorithm SHA256 $out).Hash
    if (-not $want -or $got -ne $want) { throw "checksum mismatch for $($a.name)" }
  }
  $out
}
# PowerShell publishes hashes.sha256 (UTF-16, "<hex> *<file>"); Git for Windows, a table in
# its release notes ("<file> | <hex>").
$pwshHash = { param($r, $name)
  $f = Join-Path $env:TEMP 'hashes.sha256'
  Invoke-WebRequest ($r.assets | Where-Object name -EQ 'hashes.sha256').browser_download_url -OutFile $f -UseBasicParsing
  (Get-Content -Encoding Unicode $f | Where-Object { $_ -match " \*$([regex]::Escape($name))$" }) -replace ' .*' }
$gitHash = { param($r, $name)
  if ($r.body -match "$([regex]::Escape($name)) \| ([0-9a-f]{64})") { $Matches[1] } }

# --- OpenSSH server, key-only, PowerShell as the shell
Write-Host 'Paddock: OpenSSH server'
$cap = Get-WindowsCapability -Online -Name 'OpenSSH.Server*' | Select-Object -First 1
if ($cap.State -ne 'Installed') {
  try { Add-WindowsCapability -Online -Name $cap.Name | Out-Null }
  catch { Start-Process msiexec -Wait -ArgumentList '/i', (Get-Release 'PowerShell/Win32-OpenSSH' 'OpenSSH-ARM64.*\.msi$'), '/qn' }
}
$sshd = "$env:ProgramData\ssh"
New-Item -ItemType Directory -Force $sshd | Out-Null
# Written, not copied: files on the setup disc are read-only, and a copy would stay so.
Set-Content -Force -Encoding ascii -Path "$sshd\administrators_authorized_keys" -Value (Get-Content -Raw "$here\authorized_keys")
icacls "$sshd\administrators_authorized_keys" /inheritance:r /grant 'Administrators:F' /grant 'SYSTEM:F' | Out-Null
Start-Service sshd; Stop-Service sshd   # generates host keys and the default config
$conf = Get-Content "$sshd\sshd_config"
$conf = $conf -replace '^#?PasswordAuthentication .*', 'PasswordAuthentication no'
$conf = $conf -replace '^#?PubkeyAuthentication .*', 'PubkeyAuthentication yes'
Set-Content "$sshd\sshd_config" $conf
Set-Service sshd -StartupType Automatic
New-NetFirewallRule -Name paddock-sshd -DisplayName 'Paddock sshd' -Protocol TCP -LocalPort 22 -Action Allow -ErrorAction SilentlyContinue | Out-Null

# --- PowerShell 7 and Git for Windows (arm64 builds)
# PowerShell ships no installer for Windows on Arm any more, only a zip: unpack it where the
# installer would put it, and on the machine PATH.
Write-Host 'Paddock: PowerShell 7 and Git'
$pw = "$env:ProgramFiles\PowerShell\7"
Expand-Archive -Force (Get-Release 'PowerShell/PowerShell' 'win-arm64\.zip$' $pwshHash) $pw
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if ($path -notlike "*$pw*") { [Environment]::SetEnvironmentVariable('Path', "$path;$pw", 'Machine') }
Start-Process (Get-Release 'git-for-windows/git' '^Git-.*-arm64\.exe$' $gitHash) -Wait -ArgumentList '/VERYSILENT', '/NORESTART',
  '/NOCANCEL', '/SP-', '/COMPONENTS="gitlfs,assoc,assoc_sh"', '/o:PathOption=CmdTools'
New-ItemProperty 'HKLM:\SOFTWARE\OpenSSH' -Name DefaultShell -Force -PropertyType String `
  -Value "$env:ProgramFiles\PowerShell\7\pwsh.exe" | Out-Null

# --- behave like a CI machine: long paths, no sleep, no updates by itself or reboots mid-job,
#     Defender kept off the runner's work tree (hosted images do the same)
Write-Host 'Paddock: CI settings'
New-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\FileSystem' -Name LongPathsEnabled -Value 1 -PropertyType DWord -Force | Out-Null
& "$env:ProgramFiles\Git\cmd\git.exe" config --system core.longpaths true
powercfg /change standby-timeout-ac 0; powercfg /change monitor-timeout-ac 0; powercfg /hibernate off
New-Item 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU' -Force | Out-Null
Set-ItemProperty 'HKLM:\SOFTWARE\Policies\Microsoft\Windows\WindowsUpdate\AU' NoAutoUpdate 1
Add-MpPreference -ExclusionPath 'C:\r', $env:TEMP, "$env:USERPROFILE\AppData\Local\Temp" -ErrorAction SilentlyContinue

# --- no autologon any more; update.ps1 goes on at the next start, as SYSTEM: Windows takes
#     updates from no remote session, and needs nobody logged in for them.
Write-Host 'Paddock: restarting, for Windows updates'
Remove-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon' -Name DefaultPassword -ErrorAction SilentlyContinue
Set-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon' AutoAdminLogon 0
Remove-Item "$env:TEMP\*" -Recurse -Force -ErrorAction SilentlyContinue
Set-Content -Force -Path C:\paddock-update.ps1 -Value (Get-Content -Raw "$here\update.ps1")
Register-ScheduledTask -TaskName paddock-update -User SYSTEM -RunLevel Highest `
  -Trigger (New-ScheduledTaskTrigger -AtStartup) `
  -Settings (New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero)) `
  -Action (New-ScheduledTaskAction -Execute powershell.exe -Argument '-NoProfile -ExecutionPolicy Bypass -File C:\paddock-update.ps1') | Out-Null
Stop-Transcript | Out-Null
Restart-Computer -Force

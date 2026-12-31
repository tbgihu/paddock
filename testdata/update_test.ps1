# Runs assets/windows/update.ps1 through its restarts with stand-ins for everything of Windows it
# uses, and checks what it says of the image. Run by TestWindowsUpdates, in any PowerShell.
param([string]$Script, [string]$Dir)
$ErrorActionPreference = 'Stop'
$code = (Get-Content -Raw $Script).Replace('C:\', "$Dir/")
Set-Content -Path "$Dir/update.ps1" -Value $code
$env:TEMP = "$Dir/temp"

$security = '0fa1201d-4330-4fa8-8ae9-b877473b6441'
$definitions = 'e0789628-ce08-4437-be74-2495b842f43b'
$upgrades = '3689bdc8-b205-4af4-8d4d-a63924c5e9d5'
# An update, and how it goes: installs holds what each try ends in, the last one for good. "in":
# installed; "back": reports success, and is taken back at the restart; "again": installed, and
# offered all the same; "fails".
function New-Update($title, $class, $installs) {
  [pscustomobject]@{ Title = $title; Identity = [pscustomobject]@{ UpdateID = $title }; EulaAccepted = $true
    Categories = @([pscustomobject]@{ CategoryID = $class }); Goes = @($installs); Tries = 0; Offered = $true; Now = '' }
}
$cumulative = '2026-12 Security Update (KB1000001) (26300.200)'
$dotnet = '2026-12 .NET Framework Security Update (KB1000002)'
$defender = 'Security Intelligence Update for Microsoft Defender Antivirus - KB1000003'
$cases = @(
  @{ Name = 'all install'; Updates = @((New-Update $cumulative $security 'in'), (New-Update $dotnet $security 'in')); Missing = ''; Installs = 2 }
  @{ Name = 'nothing offered'; Updates = @(); Missing = ''; Installs = 0 }
  @{ Name = 'a cumulative update taken back each time'; Updates = @(New-Update $cumulative $security 'back'); Missing = $cumulative; Installs = 2 }
  @{ Name = 'a cumulative update taken back once'; Updates = @(New-Update $cumulative $security 'back', 'in'); Missing = ''; Installs = 2 }
  @{ Name = 'a cumulative update that is in, and offered again'; Updates = @(New-Update $cumulative $security 'again'); Missing = ''; Installs = 1 }
  @{ Name = 'another update taken back each time'; Updates = @(New-Update $dotnet $security 'back'); Missing = $dotnet; Installs = 2 }
  @{ Name = 'another update that is in, and offered again'; Updates = @(New-Update $dotnet $security 'again'); Missing = ''; Installs = 1 }
  @{ Name = 'one of two taken back'; Updates = @((New-Update $cumulative $security 'back'), (New-Update $dotnet $security 'in')); Missing = $cumulative; Installs = 3 }
  @{ Name = 'definitions offered again'; Updates = @(New-Update $defender $definitions 'again'); Missing = ''; Installs = 1 }
  @{ Name = 'definitions that fail'; Updates = @(New-Update $defender $definitions 'fails'); Missing = ''; Installs = 3 }
  @{ Name = 'an update that fails each time'; Updates = @((New-Update $cumulative $security 'fails'), (New-Update $dotnet $security 'in')); Missing = $cumulative; Installs = 4 }
  @{ Name = 'an update that fails twice'; Updates = @(New-Update $cumulative $security 'fails', 'fails', 'in'); Missing = ''; Installs = 3 }
  @{ Name = 'the next version of Windows'; Updates = @(New-Update 'Windows 11, version 27H2' $upgrades 'in'); Missing = ''; Installs = 0 }
  @{ Name = 'a search that fails each time'; Updates = @(); Broken = $true; Missing = 'Exception calling "Search" with "1" argument(s): "no answer"'; Installs = 0 }
)

# --- the stand-ins. Functions come before commands, so the script finds these.
function Remove-Item { }
function Start-Transcript { }
function Stop-Transcript { }
function Start-Sleep { }
function Unregister-ScheduledTask { }
function Set-Service { }
function Stop-Service { }
function Optimize-Volume { }
function Dism { }
function shutdown.exe { }
function Test-NetConnection { $true }
function Get-HotFix { $global:w.HotFixes | ForEach-Object { [pscustomobject]@{ HotFixID = $_ } } }
function Get-ItemProperty { [pscustomobject]@{ DisplayVersion = '26H2'; CurrentBuild = '26300'; UBR = $global:w.UBR } }
function Restart-Computer {
  foreach ($u in $global:w.Updates) {
    if ($u.Now -in 'in', 'again') {
      if ($u.Title -match '\(26300\.(\d+)\)') { $global:w.UBR = [int]$Matches[1] }
      elseif ($u.Title -match 'KB\d+') { $global:w.HotFixes += $Matches[0] }
    }
    if ($u.Now -eq 'in') { $u.Offered = $false }
    $u.Now = ''
  }
}
function Stop-Computer { $global:w.Off = $true }
function New-Object($ComObject) {
  if ($ComObject -eq 'Microsoft.Update.UpdateColl') { return , [Collections.ArrayList]::new() }
  $session = [pscustomobject]@{}
  $session | Add-Member ScriptMethod CreateUpdateSearcher {
    $searcher = [pscustomobject]@{}
    $searcher | Add-Member ScriptMethod Search {
      if ($global:w.Broken) { throw 'no answer' }
      [pscustomobject]@{ Updates = @($global:w.Updates | Where-Object Offered) }
    } -PassThru
  }
  $session | Add-Member ScriptMethod CreateUpdateDownloader {
    [pscustomobject]@{ Updates = $null } | Add-Member ScriptMethod Download { [pscustomobject]@{ ResultCode = 2 } } -PassThru
  }
  $session | Add-Member ScriptMethod CreateUpdateInstaller {
    [pscustomobject]@{ Updates = $null } | Add-Member ScriptMethod Install {
      $results = @(foreach ($u in $this.Updates) {
        $u.Now = $u.Goes[[Math]::Min($u.Tries, $u.Goes.Count - 1)]; $u.Tries++; $global:w.Installs++
        [pscustomobject]@{ ResultCode = $(if ($u.Now -eq 'fails') { 4 } else { 2 }); HResult = 0 }
      })
      [pscustomobject]@{ All = $results } | Add-Member ScriptMethod GetUpdateResult { param($i) $this.All[$i] } -PassThru
    } -PassThru
  }
  $session
}

$bad = 0
foreach ($c in $cases) {
  $global:w = @{ Updates = $c.Updates; Broken = $c.Broken; UBR = 100; HotFixes = @(); Installs = 0; Off = $false }
  foreach ($f in 'paddock-update.json', 'paddock-image.json', 'paddock-setup.done') { [IO.File]::Delete("$Dir/$f") }
  for ($starts = 0; -not $global:w.Off -and $starts -lt 20; $starts++) { & "$Dir/update.ps1" }
  $image = if (Test-Path "$Dir/paddock-image.json") { Get-Content -Raw "$Dir/paddock-image.json" | ConvertFrom-Json }
  if ($image -and $image.missing -eq $c.Missing -and $global:w.Installs -eq $c.Installs -and (Test-Path "$Dir/paddock-setup.done")) {
    Write-Host "ok: $($c.Name), $starts starts"
  } else {
    Write-Host "BAD: $($c.Name): missing '$($image.missing)', not '$($c.Missing)'; $($global:w.Installs) installs, not $($c.Installs); $starts starts"
    $bad++
  }
}
Write-Host "$($cases.Count) cases, $bad bad"
exit $bad

# Brings Windows' updates into the Paddock Windows base image, then seals it and powers off.
# setup.ps1 has it run as SYSTEM at every start of the image's build: each round installs what
# Windows Update offers and restarts, until it offers nothing more. C:\paddock-image.json says
# what the image holds, and what it could not get.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Start-Transcript -Append -Path C:\paddock-setup.log | Out-Null
# A round that hangs ends too: the VM powers off after 6 hours, without C:\paddock-setup.done.
shutdown.exe /s /t 21600
$file = 'C:\paddock-update.json'
$s = if (Test-Path $file) { Get-Content -Raw $file | ConvertFrom-Json } else { [pscustomobject]@{ round = 0; failed = 0; done = @() } }
$s.round++

# Of Windows' classes of updates (WSUS Classification GUIDs): Defender's, which come several
# times a day and don't make an image incomplete, and the next version of Windows, which
# comes with a new ISO.
$definitions = 'e0789628-ce08-4437-be74-2495b842f43b'
$upgrades = '3689bdc8-b205-4af4-8d4d-a63924c5e9d5'
function Test-Class($update, $class) { @($update.Categories | Where-Object CategoryID -EQ $class).Count -gt 0 }
# Whether an update that reported success, and is offered again after the restart, is in. Windows
# may have taken it back as it restarted, or only offer it again. A cumulative update names the
# build it makes; Windows lists the others it holds by their KB number.
function Test-Installed($update) {
  if (Test-Class $update $definitions) { return $true }
  if ($update.Title -match '\(\d{5}\.(\d+)\)') {
    return (Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion').UBR -ge [int]$Matches[1]
  }
  $update.Title -match 'KB\d+' -and @(Get-HotFix | ForEach-Object HotFixID) -contains $Matches[0]
}

$missing = ''
$more = $false
# What fails is tried three times; ten rounds are more than any set of updates takes. Then one
# more start only looks, so that what is missing is what Windows lacks after its last restart.
$last = $s.failed -ge 3 -or $s.round -gt 10
try {
  for ($i = 0; -not (Test-NetConnection github.com -Port 443 -InformationLevel Quiet); $i++) {
    if ($i -gt 360) { throw 'no network' }; Start-Sleep 5
  }
  $session = New-Object -ComObject Microsoft.Update.Session
  # No previews (BrowseOnly) and no drivers.
  $found = $session.CreateUpdateSearcher().Search("IsInstalled=0 and IsHidden=0 and BrowseOnly=0 and Type='Software'").Updates
  $todo = New-Object -ComObject Microsoft.Update.UpdateColl
  $lacks = @()
  foreach ($u in $found) {
    if (Test-Class $u $upgrades) { continue }
    $tries = @($s.done | Where-Object { $_ -eq $u.Identity.UpdateID }).Count
    if ($tries -and (Test-Installed $u)) { Write-Host "Paddock: offered again, but it is in: $($u.Title)"; continue }
    if ($last -or $tries -ge 2) {
      Write-Host "Paddock: not in: $($u.Title)"
      if (-not (Test-Class $u $definitions)) { $lacks += $u.Title }
      continue
    }
    if ($tries) { Write-Host 'Paddock: it reported success, but is not in; once more:' }
    if (-not $u.EulaAccepted) { $u.AcceptEula() }
    Write-Host "Paddock: round $($s.round): $($u.Title)"
    [void]$todo.Add($u)
  }
  $missing = $lacks -join '; '
  if ($todo.Count) {
    $d = $session.CreateUpdateDownloader(); $d.Updates = $todo
    Write-Host "Paddock: downloaded, result $($d.Download().ResultCode)"
    $in = $session.CreateUpdateInstaller(); $in.Updates = $todo
    $r = $in.Install()
    $ok = 0
    for ($i = 0; $i -lt $todo.Count; $i++) {
      $one = $r.GetUpdateResult($i)
      Write-Host ('Paddock: result {0} (0x{1:X8}): {2}' -f $one.ResultCode, $one.HResult, $todo.Item($i).Title)
      if ($one.ResultCode -in 2, 3) { $s.done += $todo.Item($i).Identity.UpdateID; $ok++ }
    }
    if ($ok -lt $todo.Count) { $s.failed++ }
    $more = $true
  }
} catch {
  Write-Host "Paddock: updates failed: $_"
  $missing = "$_"; $s.failed++; $more = -not $last
}
if ($more) {
  $s | ConvertTo-Json | Set-Content $file
  Write-Host 'Paddock: restarting'
  Stop-Transcript | Out-Null
  shutdown.exe /a
  Restart-Computer -Force
  exit
}

# --- seal: Windows Update off, nothing of the setup left, compact, power off
Write-Host 'Paddock: sealing the image'
trap { Write-Host "sealing failed: $_"; Stop-Transcript | Out-Null; shutdown.exe /a; Stop-Computer -Force; break }
Unregister-ScheduledTask -TaskName paddock-update -Confirm:$false
Set-Service wuauserv -StartupType Disabled; Stop-Service wuauserv, bits -Force -ErrorAction SilentlyContinue
Remove-Item C:\Windows\SoftwareDistribution\Download\*, C:\Users\runner\AppData\Local\Temp\*, "$env:TEMP\*" -Recurse -Force -ErrorAction SilentlyContinue
Dism /Online /Cleanup-Image /StartComponentCleanup /ResetBase | Out-Null
Optimize-Volume -DriveLetter C -ReTrim -ErrorAction SilentlyContinue
$v = Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion'
@{ version = $v.DisplayVersion; build = "$($v.CurrentBuild).$($v.UBR)"; missing = $missing } | ConvertTo-Json -Compress | Set-Content -Encoding ascii C:\paddock-image.json
Remove-Item $file, C:\paddock-update.ps1 -Force -ErrorAction SilentlyContinue
'ok' | Set-Content C:\paddock-setup.done
Write-Host 'Paddock: done, powering off'
Stop-Transcript | Out-Null
shutdown.exe /a
Stop-Computer -Force

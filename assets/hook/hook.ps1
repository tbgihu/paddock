# The job-started hook on Windows, in PowerShell 7, or the 5.1 that the runner takes if it finds no 7: the guard, which alone may fail the job, then Paddock's
# lines in the job's log and summary.
$node = (Get-ChildItem (Join-Path $PSScriptRoot 'externals\node[0-9][0-9]\bin\node.exe') | Select-Object -Last 1).FullName
if (-not $node) { Write-Output '::error title=Paddock::The runner has no Node to check this job with.'; exit 1 }
& $node (Join-Path $PSScriptRoot paddock-guard.js)
if ($LASTEXITCODE -ne 0) { exit 1 }
Get-Content (Join-Path $PSScriptRoot paddock-notice.md)
if ($env:GITHUB_STEP_SUMMARY) { Get-Content (Join-Path $PSScriptRoot paddock-notice.md) | Add-Content $env:GITHUB_STEP_SUMMARY }
exit 0

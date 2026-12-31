# Changelog

All notable changes to Paddock are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and Paddock uses
[Semantic Versioning](https://semver.org/).

## 0.1.0 - 2026-12-31

### Added

- GitHub Actions jobs of your private repositories on your own Macs: Ubuntu 24.04, macOS with Xcode and Windows 11, each
  job in a virtual machine of its own, deleted when the job ends.
- One command to set up a Mac, which also repairs it: `paddock setup`. Each Mac gets a GitHub App of its own, in two
  clicks.
- One pool of all your Macs: each job goes to the Mac that would finish it soonest, by its measured speed and how busy
  it is.
- GitHub's own runners while no Mac has room, or while none serves the repository: new jobs go there, and come back once
  a Mac has room. Jobs GitHub refuses run again on your Macs. Each job's log and commit say where it ran and why.
- `paddock route`, to send a repository's jobs to one Mac first, and `paddock available`, to take a Mac out of the pool
  and back.
- `paddock status` and `paddock capacity`, for what runs, what waits and why, and how busy each system was.
- macOS and Ubuntu images refreshed every week, and a Windows image built anew every fourth week with the newest updates
  of Windows, PowerShell and Git. A new image is tried out before jobs get it, and the previous one comes back by itself
  if they can't start on it.
- `paddock downloads off`, and `paddock setup --no-downloads`, for a Mac on a connection that costs.
- A notification when Paddock needs you, and when all is well again. `paddock alerts off` turns them off.
- Running jobs survive a crash of Paddock's service, which takes them over when it is back.
- Private repositories only, checked again before each job's runner is registered, and no job of a fork.
- Virtual machines that reach the internet, but not your Mac or your network, also while a VPN is on.
- The programs that run on the Mac itself, fixed by version and SHA-256 in Paddock's signed source.
- `paddock update`, which installs only releases signed by a key pinned when Paddock was first installed, and never an
  older one. It watches the new version for a minute, and brings the previous one back if the new one doesn't work on
  your Mac.
- `paddock uninstall`.

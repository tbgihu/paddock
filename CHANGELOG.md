# Changelog

All notable changes to Paddock are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-21

### Fixed

- An update on a Mac where Paddock's services are switched off (`launchctl disable`) no longer fails with "Bootstrap
  failed: 5". It installs the new version and leaves them off.

## 2026-12-20

### Security

- Tart, Softnet and gvproxy are fixed in Paddock's signed source by version and SHA-256, and new ones arrive only with
  a signed update. Before, each install took the newest release, checked against a checksum from that same release, so
  someone who took over its publisher could have run a program of theirs as root. A Mac with another version gets the
  fixed one at its next update.
- Tart must carry its developer's signature.
- The Go that builds Paddock is fixed by version and SHA-256 too.
- Homebrew's installer, run for Windows jobs on a Mac without Homebrew, is fixed by commit and SHA-256.
- An update that can't be checked no longer suggests the one-line install, which checks no signature.

### Added

- How to check Paddock's signature before installing it, in the README.
- SECURITY.md, with what Paddock downloads and whom that trusts, and this changelog.

## 0.1.0 - 2026-11-24

### Added

- GitHub Actions jobs of an account's private repositories on its own Macs: Ubuntu 24.04, macOS with Xcode and
  Windows 11, each job in a virtual machine of its own.
- One command to set up a Mac, `paddock setup`, which also repairs it, and a GitHub App of its own for each Mac.
- One pool of all your Macs: each job goes to the Mac that would finish it soonest, or to GitHub's own runners while
  none has room.
- `paddock route`, to send a repository's jobs to one Mac first, and `paddock available`, to take a Mac out of the
  pool and back.
- `paddock status` and `paddock capacity`, for what runs, what waits and why, and how busy each system was.
- Job networks kept off your Mac and local network, also while a VPN is on.
- `paddock update`, which installs only commits signed by a key pinned when Paddock was first installed.
- `paddock uninstall`.

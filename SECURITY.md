# Security

## Reporting a vulnerability

Please report a vulnerability privately through
[GitHub's security advisories](https://github.com/tbgihu/paddock/security/advisories/new), not in a public issue.
Include what you found, how to reproduce it, and the commit you tested.

## Supported versions

Only the newest commit on `main`, which `paddock update` installs.

## How your Mac is protected

- Only private repositories are served, never a public one or a fork, checked when a repository is found and again
  before each job is taken.
- Each job runs in a virtual machine of its own, deleted when the job ends. It reaches the internet, but not your
  local network or your Mac's own services, name lookups aside.
- The service runs as `paddock`, a hidden standard user without a login shell. Softnet alone is setuid root, for
  macOS's virtual network.
- The GitHub App's key is in `/Users/paddock/secrets`, readable by that user alone, and never in an environment
  variable or on a command line. The App can't read your code.

[DESIGN.md](DESIGN.md#security) says how each of these works, and where its limits are.

## Updates

`paddock update` installs only commits signed by a key pinned on your Mac when Paddock was first installed, in
`/opt/paddock/allowed_signers`, which only root can change. It checks every commit since the installed one with
`ssh-keygen`, and that the source it downloaded is exactly the newest commit's, before any of it runs. Anything else
is refused with `Update not installed`. No update changes the pinned keys: only uninstalling Paddock and installing
it again pins others.

So someone who takes over this repository's GitHub account, without the key, can't update a Mac that has Paddock.
They can change what a new Mac installs: the one-line install trusts what GitHub serves at the time. The README says
how to [check the download first](README.md#check-the-download-first).

## What Paddock downloads

Fixed in Paddock's signed source by version and SHA-256, so that only a signed update changes them:

- **Tart**, **Softnet** and **gvproxy**, which run the virtual machines and their network. Tart's signature must also
  be that of its developer's Apple team.
- **Homebrew's installer**, for Windows jobs, on a Mac without Homebrew.
- **Go**, which builds Paddock, part of which runs as root.
- The **Go modules** Paddock is built with, by `go.sum`.

The newest at the time, so you trust their publishers:

- **Homebrew** and its **QEMU**, for Windows jobs. Homebrew runs as you, QEMU as the `paddock` user.
- The **macOS and Ubuntu images** of Cirrus Labs, every week, by tags that move. They run only in the virtual
  machines, but every job runs in them: whoever controls them could read your jobs' code and secrets.
  [DESIGN.md](DESIGN.md#images) says why they aren't fixed, and how to fix one.
- **GitHub's runner software**, **PowerShell** and **Git for Windows**, checked against the SHA-256 in their releases,
  and Fedora's **virtio drivers**, which come without one, as does Microsoft's **OpenSSH** where Windows can't add its
  own. These too run only in the virtual machines.
- **Windows**, which you download from Microsoft yourself.

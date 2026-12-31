# Security

## Reporting a vulnerability

Please report a vulnerability privately through
[GitHub's security advisories](https://github.com/tbgihu/paddock/security/advisories/new), not in a public issue.
Include what you found, how to reproduce it, and the version you tested (`paddock version`).

## Supported versions

Only the newest release, which `paddock update` installs.

## How your Mac is protected

- Only private repositories are served, never a public one or a fork, checked when a repository is found and again
  before each job's runner is registered.
- A job of a pull request, or of a workflow run, that comes from another repository is refused before its first step,
  even if the repository's settings let forks run workflows.
- Each job runs in a virtual machine of its own, deleted when the job ends. It reaches the internet, but not your
  local network or your Mac's own services, name lookups aside.
- The service runs as `paddock`, a hidden standard user without a login shell. Softnet alone is setuid root, for
  macOS's virtual network.
- The GitHub App's key is in `/Users/paddock/secrets`, readable by that user and an administrator alone, and never in
  an environment variable or on a command line. No job's virtual machine can reach it.

[DESIGN.md](DESIGN.md#security) says how each of these works, and where its limits are.

## The GitHub App

Each Mac's App has the permissions *Administration*, *Actions*, *Variables* and *Commit statuses* (read and write) on
the repositories you install it on. Paddock uses them to register runners, read and rerun workflow runs, keep its
Actions variables and mark commits. It doesn't read or change code, settings or who has access.

**What the key would allow.** GitHub has no narrower permission for registering a repository's runners than
*Administration*, which also covers adding deploy keys and collaborators, changing settings and deleting the
repository. So someone with the App's key could give themselves access to the code of every repository the App is
installed on, though the App has no permission to read code itself. Treat the key like a password to those
repositories: an administrator of the Mac, or malware running as one, can read it.

**Limit it:**

- Install the App only on the repositories Paddock should run: **Settings > Applications > Installed GitHub Apps >
  Configure > Only select repositories** (for an organization, its **Settings > Third-party Access > GitHub Apps**).
- Replace the key if it may have been seen: [DESIGN.md](DESIGN.md#security) says how. Keys don't expire by themselves.
- A Mac that is lost or sold: delete its App, under **Settings > Developer settings > GitHub Apps**. Each Mac has its
  own, so the others carry on.

## Updates

`paddock update` installs only a newer release, signed by a key pinned on your Mac when Paddock was first installed, in
`/opt/paddock/allowed_signers`, which only root can change. It checks every commit since the installed one with
`ssh-keygen`, that the release's own commit names that version, and that the source it downloaded is exactly that
commit's, before any of it runs. So a tag moved to another commit, or back to an older one, installs nothing. Anything
else is refused with `Update not installed`. No update changes the pinned keys: only uninstalling Paddock and installing
it again pins others.

If a new version doesn't work on your Mac, the one before it comes back within minutes. That can't be used to bring
back an old one: it restores only what was installed right before, from a copy only root can write, deleted once the
new version has worked for a minute.

So someone who takes over this repository's GitHub account, without the key, can't update a Mac that has Paddock.
They can change what a new Mac installs: the one-line install trusts what GitHub serves at the time. The README says
how to [verify the download](README.md#verify-the-download-optional).

## What Paddock downloads

Fixed in Paddock's signed source by version and SHA-256, so that only a signed update changes them:

- **Tart**, **Softnet** and **gvproxy**, which run the virtual machines and their network. Tart's signature must also
  be that of its developer's Apple team.
- **Homebrew's installer**, for Windows jobs, on a Mac without Homebrew.
- **Go**, which builds Paddock, part of which runs as root.
- The **Go modules** Paddock is built with, by `go.sum`.

The newest at the time, so you trust their publishers:

- **Homebrew** and its **QEMU**, for Windows jobs. Homebrew runs as you, QEMU as the `paddock` user. Paddock doesn't
  update QEMU: [you do](README.md#how-the-images-stay-up-to-date).
- The **macOS and Ubuntu images** of Cirrus Labs, every week, by tags that move. They run only in the virtual
  machines, but every job runs in them: whoever controls them could read your jobs' code and secrets.
  [DESIGN.md](DESIGN.md#images) says why they aren't fixed, and how to fix one.
- **GitHub's runner software**, **PowerShell** and **Git for Windows**, checked against the SHA-256 in their releases,
  and Fedora's **virtio drivers**, which come without one, as does Microsoft's **OpenSSH** where Windows can't add its
  own. These too run only in the virtual machines.
- **Windows**, whose ISO you download from Microsoft yourself. Paddock doesn't check its hash, so every Windows job
  trusts the file you gave it. To check it before you do, run `shasum -a 256` on it in your Downloads folder and compare
  the result with the one Microsoft lists on the
  [download page](https://www.microsoft.com/software-download/windows11arm64). Capital letters don't matter.

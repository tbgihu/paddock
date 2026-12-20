# Paddock

Run your GitHub Actions on your own Macs, instead of on GitHub-hosted runners.

GitHub-hosted runners use up your plan's included minutes, then cost money by the minute. Paddock turns Macs you
already have, a Mac mini on a shelf or the laptop you work on, into runners for your private repositories: Ubuntu,
macOS and Windows, every job in a fresh virtual machine. One command sets up a Mac; one line in a workflow sends its
jobs there, or to GitHub's own runners while all your Macs are full.

```yaml
jobs:
  test:
    runs-on: ${{ vars.PADDOCK_LINUX || 'paddock-linux' }}       # Ubuntu 24.04
  # runs-on: ${{ vars.PADDOCK_MACOS || 'paddock-macos' }}       # macOS with Xcode
  # runs-on: ${{ vars.PADDOCK_WINDOWS || 'paddock-windows' }}   # Windows 11
```

- **All three systems.** Ubuntu, macOS with Xcode, and Windows 11, on Apple silicon.
- **A clean machine for every job.** Each job gets its own virtual machine, cloned in an instant and deleted when the
  job ends. Nothing carries over from one job to the next.
- **Jobs start at once.** GitHub hands a job over the moment it is queued.
- **More Macs, more room.** Every Mac you set up joins the same pool, and each job goes to the Mac that would finish
  it soonest: each measures its own speed, and how busy you and its other jobs keep it.
- **The whole Mac for one job.** A job alone gets every core; two or three share them. Your own work always comes
  first.
- **Any Mac, on or off.** `paddock available off` at a Mac and it takes no new jobs, but those of repositories you
  route to it; the rest of the pool takes them. `paddock available on` and it joins in again. A laptop starts off.
- **Never stuck behind a busy Mac.** When no Mac has had room for a couple of minutes and jobs wait, the next ones go
  to GitHub's own runners, and come back once a Mac has room. If GitHub refuses them (your spending limit, say),
  they run again on your Macs. Each job's log says where it ran and how long it waited, and why; so does each commit.
- **One repository here, another there.** `paddock route webapp here` sends that repository's CI to this Mac first,
  without a commit. `paddock route webapp auto` and it goes to the fastest again.
- **Safe by design.** Only private repositories, never a public one or a fork. Jobs run as a separate, locked-down
  user, and their virtual machines reach the internet, but not your network or your Mac.
- **Sizes itself.** Paddock works out from each Mac's memory how many jobs it can run at once, and leaves room for
  you.
- **Looks after itself.** Fresh images every week, current runner software, and it starts again by itself after a
  restart.

## Requirements

- A Mac with Apple silicon and macOS 26 or later, that stays on
- 150 GB of free disk space
- An administrator account on that Mac, and a GitHub account

## Install

1. Open **Terminal**: press `⌘ Space`, type `Terminal` and press `↩`.
2. Copy this line, paste it into Terminal and press `↩`:
   ```sh
   /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/tbgihu/paddock/main/install.sh)"
   ```
   For the repositories of an organization, add ` - --org NAME` to the end of that line, with the organization's
   name on GitHub for `NAME`.

   This runs what GitHub serves at that moment, unchecked: you trust GitHub, and whoever can push to this
   repository. To check it first, see [Check the download first](#check-the-download-first).
3. **Windows jobs too?** Answer `y` or `n`. You can add Windows later by running `paddock setup --windows`.
4. **Your Mac password**, once. Press `↩` when done.
5. **GitHub**, in the browser that opens: click **Create GitHub App**, then **Install**. Choose all repositories,
   or only the ones Paddock should run.
6. **Windows only:** a second page opens, Microsoft's download page for Windows 11 on Arm. Under **Download Windows
   11 Disk Image (ISO) for Arm64**, choose **Windows 11 (multi-edition ISO for Arm64)** and click **Download Now**.
   Choose **English (United States)**, click **Confirm**, then **Download Now**. Paddock finds the file in your
   Downloads folder by itself.

That's all you do. Terminal shows each step on its own line and finishes with **Paddock is ready**. The first time
takes a while: Paddock downloads about 90 GB of images. You can close Terminal at any time: Paddock carries on in the
background, and `paddock setup` shows it again.

To use it, change `runs-on:` in a workflow of a private repository to one of the lines above. A plain
`runs-on: paddock-linux` works too, and keeps the jobs on your Macs whatever happens. For another Mac, run the same
command on that Mac: it joins the pool.

### Check the download first

Every commit here is signed with the publisher's SSH key, whose public half is in
[assets/allowed_signers](assets/allowed_signers). Instead of the line in step 2, with the Xcode Command Line Tools
(`xcode-select --install`):

```sh
git clone https://github.com/tbgihu/paddock && cd paddock
git -c gpg.format=ssh -c gpg.ssh.program=/usr/bin/ssh-keygen \
  -c gpg.ssh.allowedSignersFile=assets/allowed_signers verify-commit HEAD
```

It says `Good "git" signature for` the publisher, `with ED25519 key
SHA256:BQimLoxGkEGQ43vw/gy1z6TX3FuKwKIJUfS1+aW0ZuY`. Anything else: don't run it. Then `./install.sh` (with
`--org NAME` for an organization) builds what you checked, and setup goes on from step 3.

The key comes from the same place as the code, so someone who took over this GitHub account could replace both, and
this page. A copy you already have settles it: on a Mac that has Paddock, put `/opt/paddock/allowed_signers`, the key
pinned there when Paddock was first installed, in place of `assets/allowed_signers`.

## Use

| | |
| --- | --- |
| `paddock status` | whether all is well, what runs on this Mac, how fast each Mac would run a job now, and what waits |
| `paddock available on`, `off` | this Mac takes jobs, or only those of repositories routed to it |
| `paddock route REPO here` | that repository's CI runs here first; or a Mac's name, or `auto` |
| `paddock capacity` | how busy each system was over the last two weeks |
| `paddock setup` | repairs this Mac, or shows setup's progress again |
| `paddock update` | updates Paddock to the newest version signed by its authors; jobs already running finish first |
| `paddock uninstall` | removes Paddock from this Mac |

A Mac stays available, or not, across restarts and updates. Turning one off never stops a job: those running finish,
and the other Macs take the rest.

### Where jobs run

- **Any Mac:** `runs-on: ${{ vars.PADDOCK_LINUX || 'paddock-linux' }}` goes to the Mac that would finish it soonest,
  or to GitHub's runners while none has room. A plain `paddock-linux` always waits for a Mac.
- **A repository on one Mac first:** `paddock route webapp studio` (or `here`, at that Mac). It still overflows to
  the others, and an unavailable Mac serves it too. `paddock route webapp auto` undoes it.
- **Only on one Mac:** `runs-on: studio-linux` (or `-macos`, `-windows`). Only studio runs it, and while studio is
  off or unavailable the job waits; it never goes to GitHub.
- **One run on a Mac you choose:** give the workflow a `mac` input, and start it with that Mac's name when you want
  to. Pushes and pull requests leave it empty, and go to any Mac as usual:
  ```yaml
  on:
    push:
    pull_request:
    workflow_dispatch:
      inputs:
        mac: { description: "Run on this Mac only (empty: any)", required: false }
  jobs:
    test:
      runs-on: ${{ github.event.inputs.mac && format('{0}-linux', github.event.inputs.mac) || vars.PADDOCK_LINUX || 'paddock-linux' }}
  ```
  Then `gh workflow run ci.yml -f mac=studio`, or **Run workflow** on the repository's Actions page.
- **A job already queued** keeps its `runs-on`. GitHub offers a job no Mac took again within about 10 minutes, so a
  new route or a Mac turned on picks it up then. To move it at once, cancel its run and rerun it:
  `gh run cancel RUN`, then `gh run rerun RUN --failed`.
- **Your own variable wins:** set `PADDOCK_LINUX` (or `_MACOS`, `_WINDOWS`) in a repository to any `runs-on` label,
  and Paddock leaves it as you set it until you delete it.

After a power cut or a restart, log in to the Mac once: FileVault keeps its disk locked until someone does, and
Paddock starts again by itself. Before a planned restart, `sudo fdesetup authrestart` saves you that.

## Differences from GitHub-hosted runners

- **Everything is arm64.** Most tools don't mind; x86-only programs do.
- **The images are leaner.** Install what a job needs in the workflow, as `setup-*` actions do. Windows comes with
  Git, Git Bash, PowerShell 7 and OpenSSH.
- **Docker** runs in Ubuntu jobs only, as on GitHub.
- **Private repositories only.** Public ones keep GitHub's runners, which are free for them. On a public repository
  anyone could run code on your Mac with a pull request.

## Privacy and security

Paddock talks only to GitHub, and to where it downloads its images and tools from: Cirrus Labs' images on GitHub's
container registry, Tart, Softnet, gvproxy, GitHub's runner software, Go for the build, and, for Windows, Homebrew's
QEMU, Microsoft and Fedora's virtio drivers. Tart, Softnet, gvproxy and Homebrew's installer are fixed in Paddock's
signed source, by version and SHA-256, so new ones arrive only with a signed update. Everything else is checked
against its publisher's checksum, wherever the publisher gives one. It collects nothing and sends nothing anywhere
else. [SECURITY.md](SECURITY.md) says what each of them could do.

`paddock update` installs only commits signed by the keys Paddock pinned on your Mac when you first installed it,
kept where only an administrator can change them. Anything else it refuses, with `Update not installed: not signed
by a trusted key.` To take on new keys, uninstall Paddock and install it again.

Its service runs as a hidden standard user, `paddock`, which nobody can log in as. Your own account's files, keychain
and sessions are out of its reach, and so is your local network: job VMs reach the internet only. A VPN can
stay on: they reach GitHub the way your own apps do, and can't look up the names your company's network serves, which
may include its public website's. Each Mac has its own GitHub App, which can register runners, see your workflows' runs and
rerun their failed jobs, keep the few Actions variables through which your Macs share the work, and mark commits
with why their jobs wait, and nothing else. It can't read your code. See [DESIGN.md](DESIGN.md) for how all of
this works.

## Uninstall

```sh
paddock uninstall
```

removes Paddock's service, its images and its hidden user, after asking. Its GitHub App stays on GitHub until you
delete it there; the command gives you the link.

## Licence

[Apache License 2.0](LICENSE). Paddock downloads [Tart](https://github.com/openai/tart) and
[Softnet](https://github.com/openai/softnet), licensed under FSL-1.1-ALv2, which allows this use, and
[gvproxy](https://github.com/containers/gvisor-tap-vsock), licensed under Apache 2.0. macOS allows two
macOS virtual machines per Mac. Windows needs a licence for each machine it runs on; Paddock's Windows images run
unactivated, and are for your own use only.

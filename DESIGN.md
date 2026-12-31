# Paddock design

Paddock runs the GitHub Actions jobs of one account's private repositories on that account's own Macs. Each Mac
runs one controller, `paddock run`, as a hidden service user, `paddock`. It holds a long poll with GitHub per
repository and platform, and starts one throwaway VM per job: Tart for macOS and Ubuntu, QEMU for Windows. The Macs
never talk to each other directly: they share GitHub's queue, and a few Actions variables through which each job
goes to the Mac that would finish it soonest, or to GitHub's own runners while no Mac can take it.

## Core invariants

- **Private repositories only.** A public repository or a fork would let anyone run code on the owner's Macs with a
  pull request. Checked at discovery and again right before each job's runner is registered (`mayRegister`); a
  repository made public loses its scale sets at once.
- **One VM per job, then gone.** Nothing runs between jobs and nothing carries over.
- **Never more than fits.** A Mac offers GitHub only the jobs it can start now, within its platform limits, memory
  budget and free disk, and only while one more job would still get at least one performance core's worth of CPU
  after the owner's own work and the jobs already running (`cpuRoom`; one job may always run, and while GitHub's
  runners can't take the overflow, one of each platform). GitHub never assigns a job to a Mac without room for it,
  and a busy Mac doesn't choke itself with more.
- **Outbound only.** No webhooks and no open ports: every connection starts on the Mac.
- **Jobs can't reach the owner:** not the owner's account, files or keychain, nor the local network or this Mac's
  services.
- **Nothing unverified runs.** What Paddock installs to run on the Mac itself (Tart, Softnet, gvproxy, Homebrew's
  installer) is pinned in its signed source, by version and SHA-256. Every other download is checked against its
  publisher's SHA-256, where one is published.
- **Each Mac stands alone.** It sizes itself, builds its own images and has its own GitHub App; adding or removing a
  Mac touches no other.
- **Setup ends when CI works.** `paddock setup` returns once every image is ready, or names what failed; run again,
  it picks up where it stopped.

## How a job runs

```
                 ┌─ long poll ─ Paddock on studio ─┐
GitHub queue ────┼─ long poll ─ Paddock on mini ───┼─▶ per job: copy-on-write VM clone,
 (paddock-linux) └─ long poll ─ Paddock on laptop ─┘    one-job runner, VM deleted
```

- **Runner scale sets.** Per repository and platform, each Mac registers a scale set named after itself
  (`studio-linux`) with the pool's label (`paddock-linux`), through GitHub's
  [`actions/scaleset`](https://github.com/actions/scaleset) client, the protocol of GitHub's own autoscaler (ARC).
  A scale set given labels is matched by those alone, not by its name, so each Mac registers a second, its *pin set*
  (`studio-linux-pin`), labeled with its own name (`studio-linux`): the only scale set a job pinned to that Mac
  matches. GitHub answers the long poll the moment it assigns a job. Idle cost: one request per ~50 s per session
  (two sessions per repository and platform). A
  session that fails is opened again after 1 second, doubling to 2 minutes, and from 1 second again after one that
  held 5 minutes; one GitHub returns without its message queue (in an outage) is refused at once, not polled.
- **One queue for all Macs.** On every poll each Mac reports how many jobs it can start now. GitHub spreads jobs
  across the scale sets that share a label and have room, and sends none to one that reports none. When a VM
  finishes, the controller polls again at once, so a free slot is used straight away. The pool steers jobs with
  this: see [Sharing the pool](#sharing-the-pool).
- **Assigned, not offered.** GitHub assigns most jobs outright and tells the scale set how many it has; a job offered
  first (`JobAvailable`) is rare, and nothing may depend on one. An assignment no runner takes in time is withdrawn and
  the job queued again, up to 3 times ([the client's
  README](https://github.com/actions/scaleset#job-reassignment)); seen here 10 minutes after the assignment. What was
  offered to a session that then died is not offered again until another job arrives, and the client has no call
  that lists it: Paddock logs the count when it opens a session, and `paddock status` names such jobs.
- **On assignment:** an APFS copy-on-write clone of the platform's base VM, a headless boot, and a just-in-time runner
  that may take exactly that one job. Its configuration goes in on stdin, never on a command line. The runner
  deregisters after the job, and the VM is deleted. Registered runners are tracked on disk, so a crash or power cut
  leaves none behind.
- **A job outlives the controller** (`job.go`). Each VM belongs to a process of its own, `paddock job`, which boots it,
  runs the runner and deletes it. Should the controller crash, the job goes on, and the next controller, which launchd
  starts within 30 seconds, adopts it: it counts its memory and its place, sees it start and end, and keeps its metrics.
  What it needs is in `state/jobs/NAME`: what the process runs, how far it is, and a lock that the process holds for as
  long as it lives, so a job is alive exactly while its lock is held, whatever process numbers say. The runner's
  credentials never go there, only through the process's standard input. A process whose controller goes before it has
  them ends itself, as no job can be on its VM. Before a runner registers, only the controller can tell that the
  repository is still private. The files carry a version: a job of a version the controller doesn't know keeps its
  place until it ends, untouched. An orderly stop ends all jobs, as ever, and an update still waits for them.
- **Slow is never failed:** see [Slow, not stuck](#slow-not-stuck).
- **Never silent.** A hook (`ACTIONS_RUNNER_HOOK_JOB_STARTED`) puts a few lines at the top of each job's log, in
  its *Set up runner* step, and in the run's summary: which Mac runs it, how long it was queued and why (no Mac
  had room: which one was busy with what), and its share of the CPU at its start.
- **Never a fork's.** The same hook first checks where the job comes from (`assets/hook/guard.js`): a pull request or a
  `workflow_run` whose code is another repository's fails there, before any step, and so does a job whose event can't
  be read. The runner writes the event right before the hook and gives the hook nothing of the workflow's own `env`, so
  the workflow can't mislead it. It runs with the runner's own Node, on all three systems alike; a runner's package
  without one is not taken into use. Nothing else in the hook can fail a job.
- **Discovery,** every 5 minutes, with conditional requests (a 304 costs no rate limit): every repository the App
  sees that is private, not a fork, not archived, and has workflows. A scale set whose repository stops qualifying
  is drained first: its running jobs finish.

## Sizing

Nothing is configured by hand. From the Mac's memory and cores (`sizing.go`):

- **CPU is shared, not divided.** Every VM gets all of the Mac's cores as vCPUs (Tart `--cpu`, QEMU `-smp`), and
  macOS's scheduler shares the cores among the VMs that are busy: a job alone has the whole Mac, two or three split
  it, and an idle guest costs nothing. Virtualization.framework would allow more vCPUs than the Mac has cores (its
  `maximumAllowedCPUCount` is 64), but they would only queue for the same cores, so Paddock gives exactly as many.
  Efficiency cores count among them; the guest's scheduler hands work to whichever vCPU is free. Windows is the
  exception, with 4 vCPUs (`windowsVCPUs`, which its image's smoke test boots with too): under QEMU and HVF it sees
  no hypervisor, so it waits on a descheduled vCPU as on real hardware. Measured on a busy M4 Pro and M4 Max, 4 vCPUs
  reached SSH in 19 to 60 s every time, while all the cores took up to 691 s, or never within 20 minutes.
- **Memory is what limits.** A VM's memory is fixed when it boots, so it can't be shared that way. Memory for VMs:
  half the Mac's memory on a desktop, three eighths on a laptop. Each VM: macOS and Windows 8 GB, Ubuntu 8 GB, as
  GitHub's standard Linux runner for private repositories has: build tools start a worker per vCPU, and an Ubuntu VM
  has all of the Mac's cores. Where that memory would hold fewer than 3 Ubuntu VMs, they get 4 GB, so a smaller Mac
  still runs several small jobs at once. Ubuntu VMs also have 4 GB of swap, as GitHub's runners do, so a job's peak
  beyond that is slowed, not killed; a job that still runs out says so in its log (`the VM ran out of its 8 GB of
  memory`).
- **At once, per platform:** as many as that memory holds, at most 2 macOS (Apple's licence), 2 Windows, 8 Ubuntu.
- **Priority:** the VMs run at nice 10 on a desktop and nice 15 on a laptop, behind the owner's own work, which
  always comes first. Tart's VM runs in a process of Virtualization.framework's that doesn't inherit `tart`'s
  priority, so Paddock lowers that process's too. The controller's daemon is `ProcessType` Interactive: launchd's
  default throttles a daemon to the utility QoS, which its children inherit, and a Windows guest of all the Mac's
  cores so clamped took over 10 minutes to boot on a busy Mac (23 to 39 s unclamped), long enough for GitHub to hand
  its job to another Mac. The nice, not the QoS class, is what keeps the VMs behind the owner's work.

| Mac | VM memory | macOS | Ubuntu | Windows | vCPUs each |
| --- | --- | --- | --- | --- | --- |
| Mac mini, 16 GB, 10 cores | 8 GB | 1 | 2 of 4 GB | 1 | 10 |
| Mac mini, 24 GB, 10 cores | 12 GB | 1 | 3 of 4 GB | 1 | 10 |
| Mac mini, 32 GB, 10 cores | 16 GB | 2 | 4 of 4 GB | 2 | 10 |
| Mac mini, 48 GB, 12 cores | 24 GB | 2 | 3 of 8 GB | 2 | 12 |
| Mac Studio, 64 GB, 14 cores | 32 GB | 2 | 4 of 8 GB | 2 | 14 |
| MacBook Pro, 64 GB, 16 cores | 24 GB | 2 | 3 of 8 GB | 2 | 16 |
| Mac Studio, 128 GB, 16 cores | 64 GB | 2 | 8 of 8 GB | 2 | 16 |

The pool's memory budget is shared, so the per-platform numbers are ceilings, not reservations. No VM starts below
`min_free_disk_gb` (40 GB) of free disk. `paddock capacity [days]` reports how busy each platform was and how long
jobs waited, from samples of every job and of the host (`state/metrics`), to tune these from use.

## Sharing the pool

Each job should run on the Mac that would finish it soonest. GitHub gives a job to any scale set with its label that
reports room, so the pool steers by room: for each repository and platform, one Mac, the *leader*, offers GitHub
room for new jobs, and the others offer none for as long as the leader has room (`coord.go`). This steers only the
pool's label: a Mac's pin set offers its room whoever leads, since a job pinned to the Mac can run nowhere else. Room
is the same in both, what the Mac would start now, the CPU rule included.

**How fast a new job would run here** (`speed.go`) is an expected rate of progress for the next job:

    score = per-core speed x cores the job would get
    cores = (the Mac's cores, less those its owner's work uses) / (jobs already running here + 1)

Every input is measured on the Mac, and nothing is guessed from past jobs:

- **Per-core speed** comes from a short benchmark (deflate on fixed data: integer, branchy, cache-bound work, like a
  build), run on one thread and on every core, at first start and again weekly while the Mac is idle, by the
  controller at normal priority. Kept in `state/speed.json`. The all-core result says what the cores are worth
  together, in performance-core units (`hw.perflevel0` and `hw.perflevel1` say how many of each kind there are),
  so an efficiency core counts for what it measurably does, not as a full core.
- **The owner's work** is all the CPU time the Mac spends (`iostat`, from the kernel's CPU tick counters) less that of
  Paddock's job VMs (their processes' CPU time), sampled every 10 seconds and smoothed over a minute. It is counted on
  the performance cores first, where macOS runs it. The load average is no use here: on a Mac running VMs it has
  read 100 on 12 cores while a third of the CPU was idle.
- **The jobs already running** share the cores with the new one.
- **Memory:** under critical memory pressure a new VM would make the Mac swap, so it scores 0 and takes only jobs no
  other Mac can.

**Coordination.** Each Mac writes one Actions variable of its own in the control repository, so writers never
clobber each other:

    PADDOCK_HOST_STUDIO = {"host":"studio","ts":1764000000,"speed":150,"cores":9.6,
                           "free":{"linux":6,"macos":0},"why":{"macos":"full"},"repos":["app","web"]}

(a Mac that is not available adds `knows`, the repositories it could serve and doesn't, for the fallback below),

and reads all of them with one conditional request every 10 seconds (30 when it is alone), which costs no rate limit
while nothing changed. Where a Mac has no room, it says why (full, cpu with how busy its owner keeps it, disk,
updating, offline: its VMs could not reach GitHub, or failing: they could not start a runner). From the same state every Mac works out the same leader: of
the Macs with room, the one with the best score. Scores within 10% of the best are a tie, broken by name, and a Mac
republishes its score only once it has moved by more than 10%, so the pool doesn't flap over noise. When the leader fills up, it says so, and the next Mac
leads within seconds.

**Nothing waits on a Mac that is gone.** A variable older than 3 minutes is ignored, one older than 10 deleted by any
Mac, and a Mac that stops deletes its own. A Mac that leads somewhere writes a heartbeat every minute, any other every
150 seconds. A Mac that doesn't see the others (no access to the control repository, say) offers room as before: the
failure is a Mac too many taking jobs, never none.

**Cost.** Each Mac has its own App, with 5,000 requests an hour. Reads that find nothing changed are free, so what
counts is writes, and the one read after each write anywhere in the pool. An idle pool of three Macs costs the
leader about 170 requests an hour and each other Mac about 130 (60 or 24 heartbeats, and a read after each of the
pool's 108); a Mac alone, about 50. A job adds two writes (a slot taken, a slot freed) on its Mac and a read on
every Mac; at 100 jobs an hour across the pool, each Mac spends about 400. Reads never exceed 360 an hour, one every
10 seconds. The long polls themselves go to GitHub's Actions service, not this API.

**Routes.** `paddock route webapp here`, at a Mac, sends the repository `webapp`'s CI to that Mac first;
`paddock route webapp studio`, to the Mac named studio; `paddock route webapp auto` back to the fastest. A route
is a preference, not a pin: the routed Mac takes the repository's jobs while it has room, and the rest of the pool
the overflow. A route to a Mac that is stale, absent or doesn't serve the repository is ignored, so a route never
strands a job. (A strict pin exists too, in the workflow: `runs-on: studio-linux`, taken by studio's pin set,
which waits for studio and runs there whichever Mac leads.) Routes are set outside
commits, through the Mac's controller and its App, so they need no GitHub login and no password. Each is an Actions
variable in the control repository, `PADDOCK_ROUTE_WEBAPP = {"repo":"webapp","host":"studio"}`: read by the same
request as the Macs' state, so a route costs nothing, however many repositories there are.

**Availability.** `paddock available off`, at any Mac, makes it serve only the repositories routed to it: the
others' scale sets take nothing new, finish their running jobs and go. `paddock available on` serves everything again,
and the Mac competes by its score like any other. A desktop starts available, a laptop not (`available` in the
sizing); the switch is kept in `state/available`, so restarts and updates keep it. A Mac that is not available says
so in its variable (`"available":false`), so a job that waits can say *laptop not available*. A job pinned to it
(`runs-on: laptop-linux`) waits until it is available, or its repository is routed to it: until then the Mac keeps
no pin set for the repository either.

`paddock status` shows each Mac's score and room, and the routes. The control repository is the first repository,
by name, that the pool serves, which every Mac works out the same way, unless `control_repo` names one (set it when
the Macs' Apps are installed on different repositories).

## When the Macs are full: GitHub's runners

A job that no Mac can start waits in GitHub's queue, and a job queued for a label never moves to another. So the
choice is made per job, at the last moment, in the workflow:

    runs-on: ${{ vars.PADDOCK_LINUX || 'paddock-linux' }}

GitHub evaluates `runs-on` when a job becomes ready to run. Without the repository variable `PADDOCK_LINUX`
(`PADDOCK_MACOS`, `PADDOCK_WINDOWS`), the job goes to the Macs; with it, to the GitHub-hosted runner it names
(`fallback.go`). Paddock writes these variables itself, one Mac per repository, its *steward*, so each has one writer:
of the live Macs that serve it, the first by name; if none does, of those that know it (`knows`), the first by name. So
a Mac that is not available still sends a repository's new jobs to GitHub when no other Mac can take them. It records what it set in `PADDOCK_SENT`, in the same repository:
only those values are Paddock's to change, whatever `github_runners` says later, and uninstalling the last Mac that
serves a repository deletes them.

- **To GitHub** once no Mac has had room for the platform for 2 minutes, and a job has waited as long. GitHub's
  standard arm64 runners are the same systems as Paddock's VMs, and private repositories may use them:
  `ubuntu-24.04-arm`, `macos-26`, `windows-11-arm` ([GitHub's
  list](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)). `github_runners` in
  config.json changes them; `""` keeps a platform on the Macs. Jobs already waiting stay for the Macs.
- **Back to the Macs** once one has had room for a minute. The two delays keep the choice from flapping.
- **At shutdown** (`handOver`), a Mac without which no live Mac would be steward sends the platforms' new jobs to
  GitHub at once, within 15 seconds, so a Mac that goes for good leaves nothing queued for it. An update's or a repair's
  restart, which setup announces (`pause`), does not. One made by hand (`launchctl kickstart -k`) does: new jobs go to
  GitHub until a minute after it is back. A Mac that loses power, crashes or sleeps can't do this, and if it was the
  last one, nothing else can: a workflow's `runs-on` can't tell whether a Mac is there.
- **Refused.** What GitHub's runners cost is between the owner and GitHub (plan minutes, spending limit, budgets):
  Paddock reads no billing. A job Paddock sent to GitHub that failed without ever getting a runner was refused, for
  the account's spending limit most likely (the API gives no reason; a deployment a reviewer rejected, which fails
  the same way, is told apart by the run's review history). Paddock takes that as the answer: every job goes to the
  Macs for the next 6 hours, and once the refused job's run has ended, the refused jobs rerun alone, now on the Macs
  (all at once with `rerun-failed-jobs` when they are the run's only failures, else one by one).
  Meanwhile nothing else would run a job, so each Mac starts the first job of each platform whatever the load (one
  more of the same platform still waits for the CPU).
- **Said, not silent.** A commit status, `paddock (workflow)`, on each run whose jobs wait for a Mac (*2 jobs
  waiting for a Mac: studio busy (other work uses 85% of its CPU), laptop not available*), were sent to GitHub, or
  were refused and rerun; the job's own notice (above); and `paddock status`, which lists the jobs waiting, and why,
  across the pool.

The steward reads a repository's runs only while it matters (no Mac has room, jobs went to GitHub within the hour, a
rerun is due, or a status is still pending), every 30 seconds, conditionally. Until the service has confirmed the
App's permissions, no job goes to GitHub. A pool with room makes no request for any of this, a shutdown aside.

## Setup

`install.sh` needs nothing a Mac doesn't ship with. It fetches the newest release's source and has that release's own
`install.sh` go on: it fetches Go (one version, by its SHA-256, used once), builds `paddock`, and runs `paddock setup`,
which:

1. checks the Mac (Apple silicon, macOS 26, 150 GB free) and, once, whether it should run Windows;
2. asks for the password once (`sudo -v`, kept fresh for the rest of setup);
3. installs QEMU from Homebrew for Windows, and Homebrew too if missing, with Homebrew's own install script at a
   pinned commit and SHA-256;
4. creates the Mac's GitHub App through GitHub's manifest flow (`app.go`). A page on 127.0.0.1 posts the App's
   description to GitHub; the owner clicks Create and Install; GitHub redirects back with a one-time code that buys
   the App's ID and key. App names are global on GitHub, so each gets a random suffix. Setup makes one only for a
   Mac without an App, or when GitHub rejects the one it has (below);
5. runs `sudo paddock install` (`install.go`): the service user, its folders and config, Tart, Softnet, gvproxy,
   the program, the firewall rules, the launchd daemons. A new App is stored whole or not at all: its key goes first,
   to `secrets/app-<ID>.pem`, then one rename of config.json switches the App's ID, owner and key path together, once
   the new file loads; only then are other keys removed. Idempotent, so it doubles as repair and update. An update first
   pauses the running controller (no new jobs) and waits for its jobs to finish. The pause lasts only while setup
   holds its control connection open, so a setup that ends early, however it ends, leaves no Mac paused;
6. shows `maintain`'s progress (`state/progress.json`) live until every image is ready, a run still at work from
   before the install included, however long it has been quiet. If the Mac should run Windows and has neither an
   image nor an ISO, it opens Microsoft's download page and watches `~/Downloads` for the ISO. Meanwhile, an App
   made before it needed all of its permissions gets them: setup asks the service which ones GitHub hasn't granted
   yet, opens the App's settings (round 1: save) and then its installation (round 2: Accept new permissions), says
   what to click on each, and waits for both.
   It says the Mac is ready only once the service has reported, since the install, that it runs connected to GitHub.

When GitHub rejects the App's own token (a 401 on its JWT that isn't about the time: the key isn't that App's, or
the App was deleted), no retry can mend it. The controller says so in its log and in `status.json`, and tries again
only every 10 minutes; `paddock status` shows it; setup, seeing it before or after the install, makes a new App for
the same account in its place (two clicks), installs it, and says which App(s) to delete and where.

Progress is one line per step, redrawn in place on a terminal and printed once per change elsewhere.

## Images

`maintain` runs at install, and every Sunday at 04:17:

- **Runner software:** fetches the newest `actions/runner` for each platform (SHA-256 from its release notes).
- **macOS and Ubuntu:** re-pulls the Cirrus Labs runner images (`macos-tahoe-xcode`, `ubuntu-runner-arm64:24.04`)
  and provisions a base VM from each with what GitHub's hosted images have and these lack (PowerShell, from its
  official release; on Ubuntu, 4 GB of swap). A base is rebuilt only when its image digest or that recipe changes; jobs keep the previous base
  until the new one is ready and has passed its trial (below). A pull is skipped while it would leave less than `min_free_disk_gb` + 80 GB.
  Provisioning boots a VM too, so it borrows one of the platform's slots from the controller (`hold` on the control
  socket) for as long as it runs: macOS allows two macOS VMs at most, and jobs never meet a third.
- **macOS VMs of other programs** count towards those two, so the Mac offers that much less room, with the reason
  `other macOS VMs` (`othervms.go`). They are told from Linux guests by what their host process opens in the kernel,
  which any user can read, not by a name. If macOS refuses a VM all the same, the Mac is full for a minute, not failing.
  The two tags move, on purpose: GitHub's hosted images change every week too, and an image fixed by its digest would
  go without new tools and security fixes until a Paddock update named a new one. The cost is that whoever takes over
  the images' publisher, or its place on the registry, chooses what runs in the VMs from the next Sunday on, and so
  could read the code and secrets of the jobs there, or change what they build. It gets no further than a job
  would: the VM is thrown away, and kept off this Mac and the local network (below). To fix an image instead, name
  its digest in config.json: `"platforms": {"linux": {"image":
  "ghcr.io/cirruslabs/ubuntu-runner-arm64@sha256:..."}}`. It then stays as it is until you change it.
- **Windows** (`windows.go`, `assets/windows`), alongside the pulls, when the Mac has Windows slots and an ISO, and has
  no image, one 27 days old, or one of another ISO. It takes an hour or two, longer on a busy Mac:
  - Nothing is ever typed into the VM. The ISO's UEFI boot image asks to "Press any key to boot from CD or DVD",
    and a key sent to answer it races Setup, whose first screen has Cancel focused. So the VM boots a copy of the ISO
    (an APFS clone) with the boot image swapped for the one without the prompt that Microsoft ships beside it on the
    media (`efi/microsoft/boot/efisys_noprompt.bin`), found on the ISO's UDF file system and checked to replace
    exactly what the boot catalog points at. A build VM that lands in the firmware's shell (its serial console says
    so) fails at once.
  - Windows Setup runs unattended from `autounattend.xml`.
  - At first logon, `setup.ps1` adds the virtio network driver, key-only OpenSSH, PowerShell 7 and Git, then restarts.
  - From then on `update.ps1` runs at each start, as SYSTEM, since
    [Windows Update installs nothing for a remote session](https://learn.microsoft.com/en-us/windows/win32/wua_sdk/using-wua-from-a-remote-computer):
    it installs what Windows Update offers and restarts, until there is nothing more, then seals the disk and powers off.
    It takes no previews, no drivers and no other version of Windows. What fails is tried three times. An update can
    report success and be taken back as Windows restarts, so one that is offered again counts as installed only if the
    build number it names, or Windows' list of installed fixes, says so. If neither does, it is tried once more, then
    listed as missing. Defender's definitions, which change several times a day, never are. A first image that still
    lacks updates serves jobs and is built anew within a week; a later one is not used.
  - A smoke test boots the result as a job's VM and logs in over SSH before it becomes the base. If `setup.ps1`
    fails, it shows the failure on its window, powers off without its mark of completion, and the smoke test says
    so. A smoke test that fails for want of an answer is tried again on the same install once, not after hours of
    installing anew, unless there is another ISO by then.
  - A build that fails is tried again each week with the same ISO, since the network or Windows Update may be why. The
    ISO stays until `paddock setup --windows` finds another one in Downloads.
  - The build and smoke test VMs' screen is saved to `logs/windows-screen.png` every minute.
  - Each refresh is a whole new install, not the old image patched: nothing piles up in it, and it exercises the one
    way an image is made. It costs a kept ISO (8 GB) and, each time, the updates' download (a few GB). Its VM takes a
    Windows slot like a job's. Jobs' overlays rest on a link to the disk they began with, so a swap never pulls it away
    from under them.
  - What it can't do: move to the next version of Windows. Each gets 24 months of updates, to October's second Tuesday;
    after that, `paddock status` and a notification ask for a new ISO. Homebrew's QEMU is updated by the Mac's owner.
- **A new base is on trial** (`base.go`). Before it replaces the old one, a clone of it boots as a job's VM, unpacks
  the runner's package, runs the runner's program and reaches GitHub (`tryBase`, `tryWindows`). If it fails, the
  current base gets the same trial: only when that one passes is the image to blame, and then it is refused, and not
  built again until its digest or the recipe changes. The two change places in one step (`renamex_np`'s swap, under the lock Tart's own clone
  takes), so there is always a base. The old one stays beside the new, if the disk has room for a refresh besides,
  until three runners have started from the new. If instead two VMs in a row can't start theirs, the controller brings
  the old one back by itself and refuses the new. If the old one then fails as well, it was not the image, and the
  refusal is lifted. `paddock status` names a refused image.
- **Pruning:** old caches and job logs.
- **A Mac that saves data** (`downloads.go`): with `state/downloads` set to off, `maintain` fetches nothing, breaks off
  what it is fetching, and reports what the Mac keeps and from when. The switch is read where the downloads are made, so
  setup, an install and an update can't get round it. It is off for good until its owner turns it on.
- **Retired runner software:** Paddock registers runners with their own updates disabled, and GitHub stops giving jobs
  to such a runner 63 days after a newer version, at once for a critical security fix
  ([its rule](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners)).
  Every 6 hours the controller asks GitHub when it retires the versions on this Mac, and from that day the platform is
  not served, so its jobs go to other Macs or GitHub's runners instead of waiting here.

Disk at steady state is about 140 GB: macOS with Xcode ≈ 75, Ubuntu ≈ 12, Windows ≈ 27 and its ISO 8, and about 5 per
running job.
A weekly refresh adds up to one more macOS image, until the first jobs have run on the new one.

Each VM takes a DHCP lease from macOS's own server, which has about 250 addresses; setup shortens its lease to 10
minutes so that a busy Mac never runs out.

## Slow, not stuck

A busy Mac (its owner's own work comes first, and the VMs run niced) may give a VM a small share of the CPU for
minutes on end. Nothing Paddock runs fails for that: there is no time limit on work. Work is given up only when it is
stuck, which is read from signs that fall silent when it is and keep coming, however slowly, while it works
(`stall.go`):

| Work | Progress | Stuck after |
| --- | --- | --- |
| a job's VM booting and starting its runner | its disk written (the files of the Tart VM or the QEMU overlay change size or modification time), the job's log growing | 30 minutes of neither |
| a base VM being provisioned | its disk written, the provisioning log growing | 30 minutes of neither |
| the Windows build | QEMU's count of bytes read and written on the VM's drives | an hour without any |
| the Windows smoke test | QEMU wanting a core (a thread runnable, or a tenth of a core used) | 30 minutes idle, or 2 hours of CPU time |
| SSH into a Windows VM | the guest answering a keepalive (one a minute) | 30 unanswered in a row |

A guest that works writes its disk within seconds of running (logs, journal, page file), so these windows leave
room for a VM slowed tenfold or more. A VM's CPU time is no such sign: an idle guest, one stuck at a prompt
included, still spends CPU on its timer ticks. The Windows smoke test differs: a booted,
idle Windows still writes a little now and then, so for a guest that never answers SSH the sign is the other way
round, a QEMU whose threads all sleep (a starved one's are runnable). Checks that a guest is up (its agent, SSH) are retried for as long as
the VM shows progress, each with twice as long after one that ran out of time.

Waits for something outside Paddock, which are not work, keep plain limits:

- a runner listening for a job that gets none goes after `idle_timeout` (10 minutes), counted from when the runner
  says it is listening, so a slow start never counts against it;
- a running job is GitHub's to end: by cancellation, its `timeout-minutes`, or the 5 days GitHub allows a job on a
  self-hosted runner. `job_timeout` (5 days and 10 minutes) only frees the VM of a job GitHub somehow never ended.
  Nothing inside a running job is read as progress: a step may rightly run silent for hours;
- after GitHub reports a job done, its runner gets 2 minutes to exit: the result is recorded, nothing can fail;
- a guest's network coming up gets 30 minutes or more, in tries 2 to 5 seconds apart;
- a job's runner gets 5 minutes to reach GitHub from when its process starts, its package unpacked (it takes 6 to 31
  seconds on a lightly loaded Mac). Only time in which the Mac had a core to spare counts, so a starved Mac's slow
  runner is not taken for one cut off, nor does time asleep. One that doesn't reach GitHub (its VM's name lookups or
  route out fail: a VPN that came up after its VM booted, or one that blocks even this Mac's own programs) goes, and
  its platform has no room on that Mac for 10 minutes, doubling to 40 with each try that fails, even if no other Mac
  has room: the pool's other Macs take its jobs. Runners that fail together are one try. A job already assigned to
  the scale set waits for this Mac's next try, when the pause ends, for GitHub to take it back (some 10 minutes after
  assigning it), or for a rerun (cancel the run, then `gh run rerun RUN --failed`). So a Mac takes jobs of a
  platform one at a time until a runner of it has reached GitHub, since its start or its last failed try: a broken
  Mac holds one job, not every one it has room for. `paddock status` and `doctor` say so, and how to move the job,
  and name the VPN when the Mac's route to GitHub goes through one; once the pause is over, they only warn of the
  last failed try until the next job's runner gets through;
- a VM that fails before its runner's process starts (it does not boot, or the runner's package does not unpack),
  and that Paddock did not end, fails for a reason the next one shares, a Tart or an image that changed: its
  platform pauses on that Mac the same way, for 1 minute first, since such a try costs seconds, doubling to 40.
  Otherwise the job it holds would boot VM after VM, and the Mac would keep offering room it does not have, so its
  jobs would go neither to another Mac nor to GitHub's runners.

The admission rule (`cpuRoom`, above) decides how many jobs start; it never ends one that runs.

## Security

- **The `paddock` user** is standard (not an administrator), hidden, with no login shell, so nobody can log in or
  SSH in as it. It owns all of Paddock's state in `/Users/paddock`. Its home is readable by the Mac's own users
  (the `staff` group) for status and logs; `secrets/` and `windows/` are not.
- **Network.** macOS and Ubuntu VMs run behind Softnet: the internet yes, the local network and this Mac's services
  no. Softnet by itself lets a VM reach its gateway, which is this Mac, on every port, and any public or multicast
  address. So Paddock gives it rules (`softnetArgs`) that block the gateway but for name lookups (port 53), multicast,
  and each address this Mac has when the VM boots; a public address it gets later is not covered. They hold whatever
  range `softnet_allow` lets through; a rule there with a port, such as `out proto tcp @host port 5000`, opens that
  port of this Mac. Before its job, each VM sends this Mac a datagram, and goes no further if it arrives. The
  `paddock` user's own processes, the Windows VMs' QEMU among them, get the same rule from the pf anchor
  `com.apple/paddock` ([assets/pf.conf](assets/pf.conf)), except the loopback ports through which the controller
  reaches each Windows VM over SSH.
- **The wall.** Another program's pf rules can come before Paddock's: Cisco Secure Client's, while connected, pass all
  loopback traffic, and whatever this Mac sends to any of its own addresses is that. So the processes that make a
  guest's connections their own, QEMU and gvproxy, also run in a macOS sandbox (`wall.go`) that refuses them every
  address this Mac has, public ones included, but for name lookups (port 53). It refuses them mDNS too: macOS hands a
  multicast to this Mac's own listeners before pf sees it. Apple doesn't document the sandbox's language, so before
  each such VM Paddock tries this Mac's addresses from inside it, and starts none unless the sandbox refuses them all;
  `paddock status` says so. Windows VMs get no IPv6, as gvproxy's and Softnet's have none: a neighbour's public
  address looks like the internet's.
- **Behind a VPN.** Softnet's VMs sit on a vmnet bridge whose traffic the kernel forwards, and most VPNs that carry
  GitHub's traffic drop that: a filter on every interface but the tunnel (Cisco Secure Client's, or macOS's own for
  a VPN that includes all networks), or a source address the tunnel did not assign (WireGuard, Tailscale exit
  nodes, OpenVPN). So a Tart VM that boots while the route to GitHub (`route get` of api.github.com's address, which
  also sees a VPN's two half routes) goes through a tunnel (`utun`, `ipsec`, `ppp`) gets the VPN-safe network
  instead (`relay.go`): its own gvproxy (containers/gvisor-tap-vsock), a user-mode network stack on the other end of
  the datagram socket Tart hands Virtualization.framework (`tart run --net-fd=3`). Every connection of the guest is
  then a socket of gvproxy, a `paddock` process, which reaches GitHub the way this Mac's own apps do under any VPN,
  and is held to the Windows VMs' rules by the pf anchor and the wall. Its configuration names no API, no port
  forward and no search domain; the address gvproxy would map to this Mac's loopback leads to TEST-NET-1 instead.
  Otherwise Softnet stays: kernel-speed networking, and VMs walled off from each other at layer 2. A VM keeps the
  network it booted with; one whose VPN comes up mid-job is the connect limit's to catch (above).
- **Name lookups behind a VPN.** gvproxy answers the guest through macOS's resolver, so the VPN's DNS policy holds,
  but it answers NXDOMAIN for the names only a local network or the VPN knows: `local`, `home.arpa`, `internal`,
  `lan`, the reverse zones of private, link-local and CGNAT addresses, every domain macOS sends to a resolver of its
  own (`scutil --dns`: a VPN's split DNS, Tailscale's MagicDNS), and the search domains of a resolver on a tunnel
  (a full tunnel's company domain). GitHub's own domains and the storage its artifacts and caches use are never
  blocked. The pf anchor keeps the guest off private addresses anyway; this keeps a job from learning a company's
  names, and off its hosts on public addresses. A VPN that inspects TLS, or lets only its approved apps out, blocks
  the VMs as it would any other program: the connect limit pauses the platform and status names the VPN.
- **Crash safety.** Each gvproxy's configuration and sockets live in `state/net/<VM>`, there for as long as it may
  run; at start, `cleanup` ends the gvproxy of every job VM's folder left and removes it, and a VM's network starts
  by ending any left under its own name (a provisioning VM's).
- **The GitHub App key** is mode 600 in a 700 folder of the service user, on a FileVault disk. It is never in an
  environment variable or on a command line, and the VMs can't reach it. To rotate it, generate a new key in the App's
  settings, then `sudo install -o paddock -g staff -m 600 new.pem` to the file `app_key` in config.json names
  (`/Users/paddock/secrets/app-<ID>.pem`), restart the controller, and delete the old key on GitHub.
- **Signed updates** (`update.go`). `paddock update` installs only a newer release, signed by a key pinned on this Mac:
  [assets/allowed_signers](assets/allowed_signers) as the first `paddock install` found it, kept in
  `/opt/paddock/allowed_signers`, owned by root and writable by root alone. An install pins it only when it is not
  there, and refuses a file that still holds its placeholder, so no update changes the keys: new keys reach a Mac when
  Paddock is uninstalled and installed again. Before anything of the update runs, it asks GitHub for the newest release
  and every commit from the one this build was made from (`sourceCommit`) to the release's, and refuses the update
  unless its version is newer than the installed one (`VERSION`), its commit follows the installed one (a fast-forward),
  every commit hangs on the installed one or on another checked, and each carries a good SSH signature by a pinned key
  in the `git` namespace, checked by `/usr/bin/ssh-keygen` against the pinned file alone. The signed text with its
  signature must be the commit GitHub named, by its SHA-1, so the parents and tree checked are that commit's own. A
  release is a commit whose signed subject is `Paddock X.Y.Z`; GitHub's tag only points at it, and one that points at
  any other commit, signed or not, is refused. Then it downloads that commit's source and refuses it unless its git tree
  is that commit's tree and its `VERSION` the release's, and only then runs its `install.sh`. A refusal says `Update not
  installed: not signed by a trusted key.` (or why else), in its output and in setup's own log. What is on `main` after
  the newest release is offered to nobody until it is released. The one-line installer trusts what GitHub serves for the
  newest release at the time, as any download does; from then on, only signed commits come in. Running that line again
  would skip the check, so an update never suggests it: one it can't check points to the README's way of checking a
  clone first.
- **An update is on trial for a minute** (`trial.go`). Before it changes anything, the install copies what it replaces,
  the whole of `/opt/paddock` and the services' definitions, to a folder of root's own (an APFS clone, so at once). The
  new controller must then start, read the repositories from GitHub, hold a connection for its jobs, and stay so, as one
  process, for a minute. If it doesn't within 4 minutes, or the install itself fails half way, the previous version
  comes back in one step, with its tools, firewall rules and services, and `paddock update` leaves that release alone
  until there is a newer one (`--again` tries it all the same). GitHub being out of reach, or rejecting the Mac's App,
  says nothing about a version, so the new one stays; and if the previous one, once back, does no better, the new one
  isn't refused. Stopping setup doesn't stop the trial. A power cut does: the new version then stays, and an update with
  nothing that worked before it, as on a Mac whose controller is switched off, has no trial. The way back is no way to
  an old version: it leads only to what root had installed on this Mac minutes before, downloads nothing, and its copy
  is deleted when the trial ends. A thief of the service user, which writes the status the trial reads, could make an
  update fail its trial, as they could stop the service: `paddock status` says so.
- **Pinned tools** (`install.go`). Tart, Softnet, which is setuid root, and gvproxy run on the Mac itself, so their
  versions and SHA-256 are part of Paddock's source: a publisher's account in the wrong hands changes nothing on a Mac,
  since a file that changed is refused and a new release is not looked for. New versions arrive with a signed Paddock
  update, security fixes among them. Tart must also carry the signature of its developer's Apple team; Softnet's and
  gvproxy's releases are signed by no team. `/opt/paddock/.<tool>.version` records the address and SHA-256 of what is
  installed, and an install puts in place whatever differs from the pins, once.
- **The control socket** (`state/control.sock`, mode 660, group `staff`) takes only `available on|off`,
  `route REPO here|HOST|auto`, `pause`, `hold PLATFORM` (a slot for `maintain`), and `permissions`, which only reads.
- **The pool's variables** say which Macs serve which repositories, how fast and how busy they are, the routes, and
  in each repository, where its jobs go: nothing secret, but readable by anyone who can read the repository, and by
  its workflows (`vars.`).

### The GitHub App

One per Mac, created by setup and installed on the repositories the owner picks. It needs these, no fewer:

| Permission | Why |
| --- | --- |
| Administration: write | register and remove runner scale sets |
| Actions: write | which repositories have workflows, their runs and jobs; rerun the jobs GitHub refused |
| Variables: write | the pool's shared state, `PADDOCK_HOST_*` and `PADDOCK_ROUTE_*`; and `PADDOCK_LINUX` and the like |
| Commit statuses: write | say on a commit why its jobs wait, or where they went |
| Metadata: read | list repositories |

Administration is far more than Paddock uses: it also adds deploy keys and collaborators and deletes repositories
([SECURITY.md](SECURITY.md#the-github-app)). GitHub asks for it to register runners at a repository. An organization's
runners need only the organization permission *Self-hosted runners*, but its scale sets then belong to the
organization, not to a repository, and a personal account has none, so Paddock registers every scale set at its
repository.

## Operations

| | |
| --- | --- |
| config | `/Users/paddock/config.json`: the App, plus anything that should differ from the sizing. Strict: an unknown key is an error. Every key and default is in [config.go](config.go), e.g. `"host": "mini"`, `"exclude_repos": ["old-repo"]`, `"platforms": {"linux": {"memory_gb": 8, "cpu": 4}}`, `"windows": null` |
| logs | `/Users/paddock/logs/controller.log`, `maintain.log`, `jobs/<runner>.log`, `windows-build.log` |
| refresh images now | `sudo launchctl kickstart system/io.github.tbgihu.paddock.maintain` |
| restart | `sudo launchctl kickstart -k system/io.github.tbgihu.paddock.controller` |
| route a repository | `paddock route REPO here`, `HOST` or `auto`; `paddock route` lists them |
| pin a job to one Mac | `runs-on: studio-linux` (rarely useful) |
| keep a platform off GitHub's runners | `"github_runners": {"macos": ""}` in config.json |
| setup's own log | `~/Library/Logs/Paddock/setup.log` |

The launchd daemons `io.github.tbgihu.paddock.{controller,maintain,pf}` run as `paddock`, each in a security session
of its own; newsyslog rotates their logs.

## Alerts

The service has no screen, so a LaunchAgent in the owner's login session (`paddock alerts check`, every 2 minutes) reads
what the service wrote and shows a macOS notification (`alerts.go`). A trouble is told once, when three checks in a row
found it, and its end once; what is known is in `~/Library/Application Support/Paddock`. A controller its owner switched
off (`launchctl disable`) is no trouble. A Mac that stops says goodbye to the pool by deleting its variable; one whose
variable had to be cleared away after its silence, and that is no laptop, went dark. Once a day the agent asks GitHub
for a newer Paddock, and tells of a release only when all of its new commits pass the check an update makes. Setup
installs the agent, `paddock alerts off` and `paddock uninstall` remove it.

## Layout

| | |
| --- | --- |
| `install.sh` | the one-line installer: builds Paddock, runs setup |
| `update.go`, `version.go`, `VERSION` | `paddock update`: only signed releases come in; the version, in one place |
| `main.go` | commands |
| `setup.go`, `app.go`, `install.go`, `trial.go` | setup, the GitHub App, the privileged install and uninstall; an update's trial and the way back |
| `sizing.go`, `config.go` | the Mac's limits; the configuration |
| `controller.go`, `scaleset.go`, `pool.go`, `othervms.go` | discovery; one scale set's session and runners; slots and memory; macOS VMs of other programs |
| `job.go` | a job's own process, and adopting the jobs of a controller that crashed |
| `vm.go`, `relay.go`, `wall.go`, `stall.go` | Tart and QEMU VMs; the VPN-safe network; what keeps guests off this Mac; telling a slow VM from a stuck one |
| `coord.go`, `speed.go`, `control.go` | sharing the pool: routes and availability; the score; the control socket |
| `fallback.go` | GitHub's runners while the Macs are full; refused jobs; why jobs wait |
| `maintain.go`, `windows.go`, `base.go`, `downloads.go`, `progress.go` | images and runner software; a new image's trial and the way back; progress, and its display |
| `alerts.go` | notifications, and what `paddock status` says needs you |
| `metrics.go`, `github.go` | samples and the capacity report; the REST client |
| `assets/` | the firewall rules, the job-started hook, the unattended Windows build and the keys updates are signed by, embedded in the program |

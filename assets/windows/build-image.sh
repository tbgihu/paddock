#!/bin/bash
# Builds a machine's Windows 11 arm64 base disk, unattended, under QEMU/HVF.
#
#   build-image.sh Win11_Arm64.iso OUT_DIR [QEMU_PREFIX]
#
# Run by `paddock maintain`, as the paddock user, when a Mac with Windows slots has an
# ISO and no image yet, or one a month old (hours: it never fails for being slow). Writes
# OUT_DIR/{base.qcow2-next,efi-vars.fd-next}, beside the image jobs use, which it never
# touches, and OUT_DIR/id_ed25519 once: the next image takes the same key. A line "image: "
# says what Windows it is (update.ps1). A finished install that failed its smoke test is
# kept there (build.qcow2, build-vars.fd, build.installed) to be tested again. With
# SCREENSHOT=path.png set, the build and smoke test VMs' screen is saved there every
# minute, so you can see where they are.
set -euo pipefail
# The vCPUs a Windows job VM gets (sizing.go windowsVCPUs, or config.json), so the smoke
# test proves the VM jobs run in.
VCPUS=${VCPUS:-4}

ISO=${1:?usage: $0 Win11_Arm64.iso OUT_DIR [QEMU_PREFIX]}
OUT=${2:?usage: $0 Win11_Arm64.iso OUT_DIR [QEMU_PREFIX]}
Q=${3:-/opt/homebrew}
HERE="$(cd "$(dirname "$0")" && pwd)"
QEMU=$Q/bin/qemu-system-aarch64
# The sandbox profile that keeps a VM off this Mac (wall.go), which `paddock maintain` gives.
: "${WALL:?}"
VIRTIO_URL=https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso
[[ -x $QEMU ]] || { echo "no QEMU at $Q (brew install qemu)" >&2; exit 1; }

mkdir -p "$OUT"; chmod 700 "$OUT"
work=$(mktemp -d)
# Ended early (downloads switched off, a shutdown), it leaves no VM and no download running.
trap 'kill $(jobs -p) 2>/dev/null || true; chmod -R u+w "$work" 2>/dev/null; rm -rf "$work" || true' EXIT
trap 'exit 143' TERM INT
stage=$work/stage; mkdir -p "$stage/drivers"

# What UEFI firmware starts on a CD is the El Torito boot image, on Microsoft's ISO
# efi/microsoft/boot/efisys.bin, whose loader asks to "Press any key to boot from CD or
# DVD" and gives up when no key comes. A key typed into the VM is a race: early, it's
# lost; late, it lands on Setup, whose first screen has Cancel focused. Microsoft ships
# the same image without the prompt beside it, efisys_noprompt.bin, so the VM boots a
# copy of the ISO (an APFS clone: no time, no space) with that one written over the
# boot image, and nothing is ever typed into it. The ISO's files are read from its UDF
# file system (bsdtar reads only ISO 9660, which on Microsoft's ISOs may hold nothing but
# a notice), as ECMA-167 lays it out: 2048-byte sectors; the anchor at 256 points to the
# volume descriptors, which give the partition's start and its file set's; file entries
# give their data's extents (or hold it), directories are lists of file identifiers.
S=2048
# num N OFFSET: the N-byte little-endian number at OFFSET in the ISO.
num() { od -An -tu"$1" -j "$2" -N "$1" "$ISO" | tr -d ' '; }
# bytes OFFSET LENGTH: those bytes of the ISO (what they are is checked, not the status:
# head leaves the rest of a sector unread).
bytes() {
  dd if="$ISO" bs=$S skip=$(($1 / S)) count=$((($1 % S + $2 + S - 1) / S)) 2>/dev/null |
    tail -c +$(($1 % S + 1)) | head -c "$2" || true
}
# data BLOCK: the contents of the (extended) file entry at partition block BLOCK.
data() {
  local e=$(((part + $1) * S)) h i l n a
  case $(num 2 $e) in 261) h=176 ;; 266) h=216 ;; *) return 1 ;; esac
  i=$((e + h + $(num 4 $((e + h - 8))))) l=$(num 4 $((e + h - 4)))
  case $(($(num 2 $((e + 34))) & 7)) in  # its allocation descriptors: short, long, or the data itself
    0) n=8 ;; 1) n=16 ;; 3) bytes $i "$l"; return ;; *) return 1 ;;
  esac
  for ((; l >= n; l -= n, i += n)); do
    a=$(num 4 $i)
    (( a > 0 )) || break
    (( a >> 30 == 0 )) || return 1  # only extents recorded in place
    bytes $(((part + $(num 4 $((i + 4)))) * S)) $a
  done
}
# entries BLOCK: the directory at BLOCK, a "BLOCK NAME" line per entry, names in lower case.
entries() {
  data "$1" | od -An -v -tu1 | awk '{ for (i = 1; i <= NF; i++) b[n++] = $i }
    END { for (i = 0; i + 38 <= n && b[i] + 256 * b[i + 1] == 257; i += 4 * int((41 + u + f) / 4)) {
            f = b[i + 19]; u = b[i + 36] + 256 * b[i + 37]; w = b[i + 38 + u] == 16 ? 2 : 1; s = ""
            for (j = i + 38 + u + w; j < i + 38 + u + f; j += w) s = s sprintf("%c", b[j])
            if (int(b[i + 18] / 8) % 2 == 0)
              print b[i + 24] + 256 * (b[i + 25] + 256 * (b[i + 26] + 256 * b[i + 27])), tolower(s)
          } }'
}
# quiet COPY: writes over COPY, a copy of the ISO, the boot image without the prompt.
quiet() {
  local part="" fsd="" i v d e b name t found=""
  [[ $(num 2 $((256 * S))) == 2 ]] || return 1
  v=$(num 4 $((256 * S + 20))) e=$(($(num 4 $((256 * S + 16))) / S))
  for ((i = v; i < v + e; i++)); do
    case $(num 2 $((i * S))) in
      5) part=$(num 4 $((i * S + 188))) ;;
      6) fsd=$(num 4 $((i * S + 252))) ;;
      8) break ;;
    esac
  done
  [[ -n $part && -n $fsd && $(num 2 $(((part + fsd) * S))) == 256 ]] || return 1
  d=$(num 4 $(((part + fsd) * S + 404)))  # the root directory
  for name in efi microsoft boot; do
    d=$(entries "$d" | awk -v n=$name '$2 == n { print $1; exit }')
    [[ -n $d ]] || return 1
  done
  d=$(entries "$d")
  [[ $(bytes $((17 * S + 7)) 23) == "EL TORITO SPECIFICATION" ]] || return 1
  e=$(($(num 4 $((17 * S + 71))) * S))  # the boot catalog: 32-byte entries, 0x88 a bootable one
  for ((i = e + 32; i < e + S; i += 32)); do
    [[ $(num 1 $i) == 136 ]] || continue
    b=$(num 4 $((i + 8)))
    while read -r v name; do
      [[ $name =~ ^efisys(.*)\.bin$ ]] || continue
      t=$v  # (an ISO made with the quiet one already is fine as it is)
      [[ $name == *noprompt* ]] ||
        t=$(awk -v n="efisys_noprompt${BASH_REMATCH[1]}.bin" '$2 == n { print $1 }' <<<"$d")
      [[ -n $t ]] || continue
      data "$v" >"$work/prompt.bin" && data "$t" >"$work/noprompt.bin" || return 1
      [[ $(stat -f %z "$work/prompt.bin") == $(stat -f %z "$work/noprompt.bin") ]] || continue
      bytes $((b * S)) "$(stat -f %z "$work/prompt.bin")" | cmp -s - "$work/prompt.bin" || continue
      dd if="$work/noprompt.bin" of="$1" bs=$S seek="$b" conv=notrunc 2>/dev/null && found=1
    done <<<"$d"
  done
  [[ -n $found ]]
}

# Nothing below fails for being slow: the Mac may be busy, and the VMs run niced. A step
# fails only when its VM is stuck (it makes no progress at all for a long stretch) or
# when it is plainly in the wrong place (the firmware's shell).
#   STALL: the build VM writes nothing for an hour: not its disk, not its firmware's
#     variables, not its serial port. Every stage of Setup and of setup.ps1 writes its
#     disk within seconds of running (each write QEMU makes changes the disk file's
#     modification time, most its size); an hour leaves room for a Mac that gives the VM
#     a small share of a core for a while. All of it is read from the files, never asked
#     of QEMU, which a starved QEMU is the slowest to answer.
#   BOOT_IDLE: the smoke test VM sits idle for 30 minutes, all told, without letting SSH
#     in: minutes in which its QEMU used less than a tenth of a core and none of its
#     threads was seen wanting a core (runnable, or waiting on the disk). A booting
#     Windows keeps its virtual CPUs busy; one that has nothing to do halts them, and
#     QEMU's threads sleep. A VM the Mac starves is not idle: its threads are runnable,
#     only not run. Its disk is no sign here: a booted, idle Windows still writes a
#     little every few minutes, and the smoke test once waited on that for hours.
#   BOOT_WORK: or it uses two hours of CPU time without letting SSH in. Booting to SSH
#     takes Windows minutes of CPU time however slow the Mac; a VM that works on and on
#     without it (a boot loop, or Windows' own maintenance of an image that has no SSH)
#     would otherwise never be told apart from a slow one.
STALL=$((60 * 60)) BOOT_IDLE=$((30 * 60)) BOOT_WORK=$((120 * 60))

# QEMU's monitor is there for the screenshots only: whether it answers decides nothing.
# It serves one client at a time, keeps one more waiting and refuses the rest, and it
# runs what a client sent even after the client has gone: a starved QEMU that is asked
# again and again falls ever further behind on questions nobody waits for. So there is
# never more than one: the next screenshot is asked for when the last one is done, and
# its nc is never killed. nc sends the command and closes its side; QEMU runs it, reads
# that end and hangs up, which ends nc (and so does QEMU's own end).
snap="" next=0
# collect: the screenshot asked for, once it is done, saved to SCREENSHOT (there is none
# when the VM was gone before QEMU wrote it).
collect() {
  [[ -n $snap ]] && ! kill -0 $snap 2>/dev/null || return 0
  wait $snap 2>/dev/null || true
  snap=""
  [[ -s $work/screen.ppm ]] || return 0
  sips -s format png "$work/screen.ppm" --out "$work/screen.png" >/dev/null 2>&1 &&
    chmod 644 "$work/screen.png" && mv -f "$work/screen.png" "$SCREENSHOT" || true
}
# shot: with SCREENSHOT set, collects the last screenshot, and asks the VM whose monitor
# is $mon for the next one a minute after the last, so a person can see where it is.
shot() {
  [[ -n ${SCREENSHOT:-} ]] || return 0
  collect
  [[ -z $snap ]] && (( SECONDS >= next )) || return 0
  rm -f "$work/screen.ppm"
  echo "screendump $work/screen.ppm" | nc -U "$mon" >/dev/null 2>&1 &
  snap=$! next=$((SECONDS + 60))
}
# signs: what the build VM has written, as its files show it: the size, blocks and
# modification time of its disk, its firmware's variables and its serial port's log.
signs() { stat -f '%z %b %Fm' "$OUT/build.qcow2" "$OUT/build-vars.fd" "$work/serial.log" 2>/dev/null | tr '\n' ' ' || true; }
# cpu: the CPU time the VM's QEMU has used, in whole seconds (nothing once it is gone).
# No sign of progress on its own (an idle guest, or one stuck at a prompt, spends it on
# its timer ticks), but none at all means QEMU itself is stuck.
cpu() { ps -o time= -p $qpid 2>/dev/null | awk -F: '{ s = 0; for (i = 1; i <= NF; i++) s = s * 60 + $i; printf "%d\n", s }' || true; }
# wants: whether a thread of the VM's QEMU wants a core: runnable (R) or waiting on the
# disk (U), as ps(1) gives each thread's state (the last column).
wants() { ps -M -o state= -p $qpid 2>/dev/null | awk 'NR > 1 && $NF ~ /^[RU]/ { w = 1 } END { exit !w }'; }
# progress SIGNS notes when the signs last changed; stalled N: not for N seconds.
last="" changed=$SECONDS
progress() { [[ -z $1 || $1 == "$last" ]] || { last=$1; changed=$SECONDS; }; }
stalled() { (( SECONDS - changed >= $1 )); }
in_shell() { grep -aqE 'Interactive Shell|Shell> ' "$1" 2>/dev/null; }
fail() {
  [[ -z ${SCREENSHOT:-} ]] || collect
  kill $qpid 2>/dev/null || true
  echo "$1; last screen: ${SCREENSHOT:-not saved}" >&2
  exit 1
}

# A finished install (its VM powered itself off) is kept until the image is sealed, so
# that a smoke test that fails for want of an answer is tried again on it, once, rather
# than after hours of installing (build.installed holds the number of failed tries, and which
# ISO it was installed from: another one is installed afresh). One that shows the install
# itself is bad has the next build start afresh.
installed=$OUT/build.installed iso=$(stat -f '%z-%m' "$ISO") tries="" from=""
[[ ! -f $installed ]] || read -r tries from <"$installed" || true
if [[ -n $from && $from == "$iso" && -f $OUT/build.qcow2 && -f $OUT/build-vars.fd && -f $OUT/id_ed25519 ]]; then
  echo "==> installing Windows: done on an earlier try, testing that install again"
else
  rm -f "$installed"
  echo "==> virtio-win network driver (arm64)"
  curl -fsSL -o "$work/virtio-win.iso" "$VIRTIO_URL" & wait $!
  # Read straight from the ISO (no mounting, so this works headless); the driver's files
  # are hard links into a sibling folder, so the whole NetKVM folder comes out.
  bsdtar -xf "$work/virtio-win.iso" -C "$work" NetKVM
  cp -R "$work/NetKVM/w11/ARM64/." "$stage/drivers/"
  rm -f "$work/virtio-win.iso"

  echo "==> SSH key and setup media"
  [[ -f $OUT/id_ed25519 ]] || ssh-keygen -q -t ed25519 -N '' -C paddock -f "$OUT/id_ed25519"
  cp "$OUT/id_ed25519.pub" "$stage/authorized_keys"
  cp "$HERE/setup.ps1" "$HERE/update.ps1" "$stage/"
  # A throwaway password for the one autologon that runs setup.ps1; SSH is key-only.
  pw=$(openssl rand -base64 24 | tr -d '/+=')A1!
  sed "s/__PASSWORD__/$pw/g" "$HERE/autounattend.xml" >"$stage/autounattend.xml"
  rm -f "$OUT/setup.iso"
  hdiutil makehybrid -quiet -iso -joliet -default-volume-name PADDOCKSETUP -o "$OUT/setup.iso" "$stage"

  # The ISO, with the boot image that asks for no key (quiet, above).
  cp -c "$ISO" "$work/windows.iso" 2>/dev/null || cp "$ISO" "$work/windows.iso"
  chmod u+w "$work/windows.iso"
  quiet "$work/windows.iso" ||
    { echo "this Windows ISO has no boot image Paddock can start without a key press: use Microsoft's" >&2; exit 1; }

  echo "==> installing Windows and its updates (unattended)"
  mon=$work/mon
  "$Q/bin/qemu-img" create -q -f qcow2 "$OUT/build.qcow2" 64G
  vars=$Q/share/qemu/edk2-aarch64-vars.fd
  [[ -f $vars ]] || vars=$Q/share/qemu/edk2-arm-vars.fd  # the same, until QEMU 11.2 dropped it
  cp "$vars" "$OUT/build-vars.fd"
  # The firmware's console goes to the serial port as well as the screen: serial.log is how
  # this script sees that the VM ended up in the firmware's shell.
  sandbox-exec -p "$WALL" "$QEMU" -name paddock-win-build \
    -machine virt,highmem=on -accel hvf -cpu host -smp "$VCPUS" -m 8G \
    -drive if=pflash,format=raw,readonly=on,file="$Q/share/qemu/edk2-aarch64-code.fd" \
    -drive if=pflash,format=raw,file="$OUT/build-vars.fd" \
    -drive if=none,id=d0,format=qcow2,file="$OUT/build.qcow2" -device nvme,drive=d0,serial=paddock,bootindex=0 \
    -device virtio-net-pci,netdev=n0 -netdev user,id=n0,ipv6=off \
    -device qemu-xhci -device usb-kbd -device usb-tablet -device ramfb \
    -drive if=none,id=win,media=cdrom,readonly=on,file="$work/windows.iso" -device usb-storage,drive=win,removable=on,bootindex=1 \
    -drive if=none,id=setup,media=cdrom,readonly=on,file="$OUT/setup.iso" -device usb-storage,drive=setup,removable=on \
    -serial file:"$work/serial.log" -display none -monitor unix:"$mon",server,nowait &
  # Boot order: the disk first, the ISO second. On the first boot the empty disk has
  # nothing to start and the firmware falls through to the ISO; after Setup's first
  # reboot, Windows starts from the disk. (With only the ISO given a boot index, the
  # firmware drops every other boot entry, Windows Boot Manager included, and stops in
  # its shell after that reboot.) The PCI devices come in the order a job's VM has them
  # (vm.go), so the disk and network adapters Windows sets up here are the ones it boots
  # with there, not new ones found at every job's boot.
  qpid=$!
  # From the firmware through Setup's reboots to setup.ps1 and update.ps1, which powers the VM
  # off when it is done (or failed: the smoke test tells which), the VM writes its disk all along, and
  # nothing waits for a key. A busy Mac can stretch it to hours.
  used=$(cpu)  # QEMU's CPU time when the signs last changed
  while kill -0 $qpid 2>/dev/null; do
    in_shell "$work/serial.log" &&
      fail "the build VM is in the firmware's shell: it found nothing to start, or Setup left no bootable disk"
    now=$(signs)
    [[ -z $now || $now == "$last" ]] || used=$(cpu)
    progress "$now"
    if stalled $STALL; then
      now=$(cpu)
      [[ -n $now && $now == "$used" ]] &&
        fail "QEMU is stuck: in $((STALL / 60)) minutes it used no CPU time, and the build VM wrote nothing"
      fail "Windows Setup made no progress for $((STALL / 60)) minutes: the build VM wrote nothing to its disk"
    fi
    shot
    sleep 10 & wait $! || true
  done
  status=0
  wait $qpid || status=$?
  (( status == 0 )) ||
    { echo "QEMU quit during the install (exit status $status); what it said is just above" >&2; exit 1; }
  tries=0
  echo "0 $iso" >"$installed"
fi

# again: the smoke test failed for want of an answer, which a second try may get; after
# that, the next build installs afresh. afresh: the install is bad, so the next build
# installs afresh. Each says which.
again() {
  if [[ $tries == 0 ]]; then
    echo "1 $iso" >"$installed"; echo "the next try boots this install again"
  else afresh; fi
}
afresh() { rm -f "$installed" "$OUT/build.qcow2"; echo "the next try installs Windows afresh"; }

echo "==> smoke test: boot and SSH in"
"$Q/bin/qemu-img" create -q -f qcow2 -F qcow2 -b "$OUT/build.qcow2" "$work/test.qcow2"
cp "$OUT/build-vars.fd" "$work/vars.fd"
# The VM a job gets (vm.go), plus a screen and a monitor for the screenshots.
mon=$work/test-mon snap="" next=0
sandbox-exec -p "$WALL" "$QEMU" -name paddock-win-test -machine virt,highmem=on -accel hvf -cpu host -smp "$VCPUS" -m 8G \
  -drive if=pflash,format=raw,readonly=on,file="$Q/share/qemu/edk2-aarch64-code.fd" \
  -drive if=pflash,format=raw,file="$work/vars.fd" \
  -drive if=none,id=d0,format=qcow2,file="$work/test.qcow2" -device nvme,drive=d0,serial=paddock \
  -device virtio-net-pci,netdev=n0 -netdev user,id=n0,ipv6=off,hostfwd=tcp:127.0.0.1:22299-:22 \
  -device qemu-xhci -device usb-kbd -device ramfb \
  -serial file:"$work/test-serial.log" -display none -monitor unix:"$mon",server,nowait &
qpid=$!
# Until SSH lets us in, while the VM is still booting (BOOT_IDLE, BOOT_WORK). Each try
# may take a minute to get the guest's greeting, which a starved guest is slow to send.
# ssh exits 255 when it could not connect or log in, and says why on its last line;
# any other status is the command's own, so the guest let us in.
ok="" up="" seen="" said="" idle=0 woke="" t0=$SECONDS c0=$(cpu)
first=$c0
while kill -0 $qpid 2>/dev/null; do
  rc=0
  out=$(ssh -i "$OUT/id_ed25519" -p 22299 -o BatchMode=yes -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o ConnectTimeout=60 runner@127.0.0.1 \
    "\$PSVersionTable.PSVersion.ToString(); git --version; if (Test-Path C:\\paddock-setup.done) { 'image: ' + (Get-Content C:\\paddock-image.json) } else { Get-Content -Tail 20 C:\\paddock-setup.log }" 2>"$work/ssh.err") || rc=$?
  if (( rc != 255 )); then
    echo "$out"; up=1; [[ $out == *"image: {"* ]] && ok=1; break
  fi
  seen=$(grep -v '^ *$' "$work/ssh.err" | tail -n 1) || true
  seen=${seen:-no answer}
  [[ $seen == "$said" ]] || { said=$seen; echo "==> smoke test: waiting for SSH, which says: $seen"; }
  in_shell "$work/test-serial.log" && break
  shot
  wants && woke=1
  c=$(cpu)
  if [[ -n $c && -n $c0 ]] && (( SECONDS - t0 >= 60 )); then
    [[ -z $woke ]] && (( (c - c0) * 10 < SECONDS - t0 )) && idle=$((idle + SECONDS - t0))
    t0=$SECONDS c0=$c woke=""
  fi
  (( idle < BOOT_IDLE )) || break
  [[ -z $c || -z $first ]] || (( c - first < BOOT_WORK )) || break
  sleep 5
done
[[ -n $ok ]] || {
  if [[ -n $up ]]; then
    why="provisioning did not finish: Windows let SSH in, but setup.ps1 and update.ps1 left no C:\\paddock-setup.done (the end of their log is above); $(afresh)"
  elif in_shell "$work/test-serial.log"; then
    why="the image doesn't boot: the VM is in the firmware's shell; $(afresh)"
  elif ! kill -0 $qpid 2>/dev/null; then
    why="the test VM quit before SSH let it in; $(again)"
  elif (( idle >= BOOT_IDLE )); then
    why="Windows sat idle for $((BOOT_IDLE / 60)) minutes and never let SSH in, which says: $seen; $(again)"
  else
    why="Windows used $((BOOT_WORK / 60)) minutes of CPU time and never let SSH in, which says: $seen; $(again)"
  fi
  fail "smoke test failed: $why"
}
kill $qpid 2>/dev/null; wait $qpid 2>/dev/null || true

echo "==> sealing base disk"
"$Q/bin/qemu-img" convert -O qcow2 "$OUT/build.qcow2" "$OUT/base.qcow2-next"
mv -f "$OUT/build-vars.fd" "$OUT/efi-vars.fd-next"
rm -f "$OUT/build.qcow2" "$OUT/setup.iso" "$installed"
chmod 444 "$OUT/base.qcow2-next" "$OUT/efi-vars.fd-next"  # read-only: every job boots an overlay
ls -lh "$OUT"
echo "done"

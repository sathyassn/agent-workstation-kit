#!/usr/bin/env bash

# Fixture tests for apply-resource-policy-linux.sh. Every host path the script
# reads or writes is redirected into a fixture tree through
# AWK_RESOURCE_TEST_ROOT, and systemctl, loginctl, id, uname, flock, mv and
# sync are stubs, so nothing on the machine running the tests is read or
# changed.

set -Eeuo pipefail
umask 022

repo_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
script="$repo_dir/scripts/apply-resource-policy-linux.sh"
root_work=$(mktemp -d)
work=$root_work
lock_pid=''
group_names=()
group_pids=()
# The parent sends no signals to groups because bash can reap an ended child
# before wait, risking a signal to a reused PID; groups stop via go-on instead.
# Signal 0 only asks whether the holder has ended; no signal is sent to it.
stop_holder() {
  local tries=0
  [[ -n "$lock_pid" ]] || return 0
  rm -f "$work/lock-hold"
  while ((tries < 50)); do
    if ! kill -0 "$lock_pid" 2>/dev/null; then
      wait "$lock_pid" 2>/dev/null || true
      lock_pid=''
      return 0
    fi
    sleep 0.2
    tries=$((tries + 1))
  done
  return 1
}
cleanup_root() {
  local name tries=0 missing
  rm -f "$root_work/go-on"
  if ((${#group_names[@]} > 0)); then
    while :; do
      missing=0
      for name in "${group_names[@]}"; do
        if [[ ! -e "$root_work/$name.ended" ]]; then
          missing=1
          break
        fi
      done
      if ((missing == 0)); then
        break
      fi
      if ((tries >= 150)); then
        printf 'test_resource_policy: %s still in use\n' "$root_work" >&2
        return 0
      fi
      sleep 0.2
      tries=$((tries + 1))
    done
  fi
  rm -rf "$root_work"
}
on_root_signal() {
  local sig=$1
  trap '' INT TERM HUP
  trap - EXIT
  cleanup_root
  trap - INT TERM HUP
  kill -s "$sig" "$$"
}
trap cleanup_root EXIT
trap 'on_root_signal INT' INT
trap 'on_root_signal TERM' TERM
trap 'on_root_signal HUP' HUP

fail() {
  printf 'test_resource_policy: %s\n' "$*" >&2
  exit 1
}

stubs="$work/stubs"
mkdir -p "$stubs" "$work/tmp"
real_python3=$(type -P python3)
real_perl=$(type -P perl 2>/dev/null || true)
real_flock=$(type -P flock 2>/dev/null || true)
real_stat=$(type -P stat)
real_stat_gnu=false
if "$real_stat" --version >/dev/null 2>&1; then
  real_stat_gnu=true
fi
use_perl=false
if [[ -n "$real_perl" && "$real_perl" != *[[:space:]]* ]]; then
  use_perl=true
fi
# Run Python helpers inside the policy script with -I -S -B via its full path.
printf '#!/bin/sh\nexec %q -I -S -B "$@"\n' "$real_python3" >"$stubs/python3"
cat >"$stubs/uname" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-s" ]; then echo Linux; else /usr/bin/uname "$@"; fi
EOF
cat >"$stubs/id" <<'EOF'
#!/bin/sh
case "${1:-}" in -u) [ "${2:-}" = agent-01 ] && echo 1001 || /usr/bin/id -u ;; agent-01) exit 0 ;; *) exit 1 ;; esac
EOF
# systemctl: answers the detection queries and records state-changing calls.
cat >"$stubs/systemctl" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >>"$STUB_STATE/systemctl.log"
case "$*" in
  --version) echo "systemd ${STUB_SYSTEMD_VERSION:-255} (255.4-1ubuntu8)" ;;
  "show --property=DelegateControllers --value user@1001.service") echo "${STUB_DELEGATE-cpu memory pids}" ;;
  "is-enabled systemd-oomd.service")
    if [ -n "${STUB_OOMD_STATE:-}" ]; then echo "$STUB_OOMD_STATE"
    elif [ -f "$STUB_STATE/oomd-enabled" ]; then echo enabled; else echo disabled; fi ;;
  "is-active --quiet systemd-oomd.service")
    if [ -n "${STUB_OOMD_ACTIVE:-}" ]; then [ "$STUB_OOMD_ACTIVE" = active ] && exit 0 || exit 3
    elif [ -f "$STUB_STATE/oomd-active" ]; then exit 0; else exit 3; fi ;;
  "cat -- user@1001.service -.slice")
    printf '%s\n' '# /usr/lib/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf' \
      '[Service]' 'ManagedOOMMemoryPressure=kill' 'ManagedOOMMemoryPressureLimit=50%' ;;
  "enable --now systemd-oomd.service") touch "$STUB_STATE/oomd-enabled" "$STUB_STATE/oomd-active" ;;
  "enable systemd-oomd.service") touch "$STUB_STATE/oomd-enabled" ;;
  "start systemd-oomd.service") touch "$STUB_STATE/oomd-active" ;;
  "disable --now systemd-oomd.service") rm -f "$STUB_STATE/oomd-enabled" "$STUB_STATE/oomd-active" ;;
  "disable systemd-oomd.service") rm -f "$STUB_STATE/oomd-enabled" ;;
  "stop systemd-oomd.service") rm -f "$STUB_STATE/oomd-active" ;;
  "is-active --quiet user@1001.service") exit 0 ;;
  "is-active --quiet graphical.target")
    [ "${STUB_GRAPHICAL_TARGET:-1}" = "1" ] && exit 0 || exit 3 ;;
  "is-active --quiet display-manager.service"|"is-active --quiet gdm.service"|"is-active --quiet gdm3.service"|"is-active --quiet sddm.service"|"is-active --quiet lightdm.service")
    unit=${3:-}
    [ "${STUB_DISPLAY_MANAGER:-}" = "$unit" ] && exit 0 || exit 3 ;;
esac
exit 0
EOF
cat >"$stubs/loginctl" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >>"$STUB_STATE/loginctl.log"
case "$1" in
  enable-linger) touch "$AWK_RESOURCE_TEST_ROOT/var/lib/systemd/linger/$2" ;;
  disable-linger) rm -f "$AWK_RESOURCE_TEST_ROOT/var/lib/systemd/linger/$2" ;;
esac
EOF
# flock [-n] FD: lock an inherited descriptor as util-linux flock does (macOS
# has no flock command). The lock stays with the caller's open descriptor.
if [[ -z "$real_flock" ]]; then
  if [[ "$use_perl" == true ]]; then
    {
      printf '#!%s\n' "$real_perl"
      cat <<'EOF'
use strict;
use Fcntl qw(LOCK_EX LOCK_NB);
my $flags = LOCK_EX;
if (@ARGV && $ARGV[0] eq "-n") {
  $flags |= LOCK_NB;
  shift @ARGV;
}
exit 2 unless @ARGV;
my $fd = int($ARGV[0]);
my $fh;
open($fh, "+<&=", $fd) || open($fh, ">&=", $fd) || open($fh, "<&=", $fd) or exit 1;
flock($fh, $flags) or exit 1;
EOF
    } >"$stubs/flock"
  else
    {
      printf '#!/bin/sh\nexec %q -I -S -B -c '\''\n' "$real_python3"
      cat <<'EOF'
import fcntl, sys
args = sys.argv[1:]
flags = fcntl.LOCK_EX
if args and args[0] == "-n":
    flags |= fcntl.LOCK_NB
    args = args[1:]
try:
    fcntl.flock(int(args[0]), flags)
except BlockingIOError:
    sys.exit(1)
' "$@"
EOF
    } >"$stubs/flock"
  fi
fi
# stat [-L] -c FORMAT [--] PATH: GNU-style stat for fixture tests on both
# Linux and macOS. Reads real file type and permissions from the fixture tree,
# while stubbing root ownership (0) for unprivileged fixtures unless a path's
# inode matches STUB_NONROOT_PATH (reported as UID 1001 or STUB_NONROOT_UID, and
# as group STUB_NONROOT_GID when that is set), or STUB_FD9_OWNER / STUB_FD9_FTYPE overrides /proc/self/fd/9 and /dev/fd/9.
if [[ "$use_perl" == true ]]; then
  {
    printf '#!%s\n' "$real_perl"
    cat <<'EOF'
use strict;
my $follow = 0;
my $fmt;
while (@ARGV) {
  my $a = shift @ARGV;
  if ($a eq "-L") {
    $follow = 1;
  } elsif ($a eq "-c") {
    exit 2 unless @ARGV;
    $fmt = shift @ARGV;
  } elsif ($a eq "--") {
    last;
  } else {
    unshift @ARGV, $a;
    last;
  }
}
exit 2 if !defined $fmt || !@ARGV;
my $path = $ARGV[0];
my $is_fd9 = ($path eq "/proc/self/fd/9" || $path eq "/dev/fd/9");
my @st;
if ($is_fd9) {
  my $fh;
  if (open($fh, "+<&=", 9) || open($fh, ">&=", 9) || open($fh, "<&=", 9)) {
    @st = stat($fh);
  }
} else {
  @st = $follow ? stat($path) : lstat($path);
}
if (!@st) {
  print STDERR "stat: $!\n";
  exit 1;
}
my ($dev, $ino, $mode, $nlink, $uid, $gid, $size) = @st[0, 1, 2, 3, 4, 5, 7];
my $ft = $mode & 0170000;
my $ftype =
  $ft == 0040000 ? "directory" :
  $ft == 0120000 ? "symbolic link" :
  $ft == 0100000 ? ($size == 0 ? "regular empty file" : "regular file") :
  $ft == 0010000 ? "fifo" :
  $ft == 0140000 ? "socket" :
  $ft == 0020000 ? "character special file" :
  $ft == 0060000 ? "block special file" : "unknown";
$uid = 0;
if (defined $ENV{STUB_NONROOT_PATH} && length $ENV{STUB_NONROOT_PATH}) {
  my @nst = lstat($ENV{STUB_NONROOT_PATH});
  if (@nst && $nst[0] == $dev && $nst[1] == $ino) {
    $uid = (defined $ENV{STUB_NONROOT_UID} && length $ENV{STUB_NONROOT_UID}) ? int($ENV{STUB_NONROOT_UID}) : 1001;
    $gid = int($ENV{STUB_NONROOT_GID}) if defined $ENV{STUB_NONROOT_GID} && length $ENV{STUB_NONROOT_GID};
  }
}
if ($is_fd9) {
  $uid = int($ENV{STUB_FD9_OWNER}) if defined $ENV{STUB_FD9_OWNER} && length $ENV{STUB_FD9_OWNER};
  $ftype = $ENV{STUB_FD9_FTYPE} if defined $ENV{STUB_FD9_FTYPE} && length $ENV{STUB_FD9_FTYPE};
}
my $omode = sprintf("%o", $mode & 07777);
my %map = (
  "%d" => $dev,
  "%i" => $ino,
  "%u" => $uid,
  "%g" => $gid,
  "%s" => $size,
  "%h" => $nlink,
  "%a" => $omode,
  "%F" => $ftype,
);
$fmt =~ s/(%[diugshaF])/$map{$1}/g;
print "$fmt\n";
EOF
  } >"$stubs/stat"
else
  {
    printf '#!/bin/sh\nexec %q -I -S -B -c '\''\n' "$real_python3"
    cat <<'EOF'
import os, stat, sys

follow = False
fmt = None
args = sys.argv[1:]
i = 0
while i < len(args):
    a = args[i]
    if a == "-L":
        follow = True
        i += 1
    elif a == "-c":
        fmt = args[i + 1]
        i += 2
    elif a == "--":
        i += 1
        break
    else:
        break
if fmt is None or i >= len(args):
    sys.exit(2)
path = args[i]
is_fd9 = path in ("/proc/self/fd/9", "/dev/fd/9")
try:
    st = os.fstat(9) if is_fd9 else (os.stat(path) if follow else os.lstat(path))
except OSError as exc:
    sys.stderr.write(f"stat: {exc}\n")
    sys.exit(1)

if stat.S_ISDIR(st.st_mode):
    ftype = "directory"
elif stat.S_ISLNK(st.st_mode):
    ftype = "symbolic link"
elif stat.S_ISREG(st.st_mode):
    ftype = "regular empty file" if st.st_size == 0 else "regular file"
elif stat.S_ISFIFO(st.st_mode):
    ftype = "fifo"
elif stat.S_ISSOCK(st.st_mode):
    ftype = "socket"
elif stat.S_ISCHR(st.st_mode):
    ftype = "character special file"
elif stat.S_ISBLK(st.st_mode):
    ftype = "block special file"
else:
    ftype = "unknown"

uid = 0
gid = st.st_gid
nonroot = os.environ.get("STUB_NONROOT_PATH", "")
if nonroot:
    try:
        nst = os.lstat(nonroot)
        if (nst.st_dev, nst.st_ino) == (st.st_dev, st.st_ino):
            uid = int(os.environ.get("STUB_NONROOT_UID", "1001"))
            gid = int(os.environ.get("STUB_NONROOT_GID") or gid)
    except OSError:
        pass
if is_fd9:
    if os.environ.get("STUB_FD9_OWNER"):
        uid = int(os.environ["STUB_FD9_OWNER"])
    if os.environ.get("STUB_FD9_FTYPE"):
        ftype = os.environ["STUB_FD9_FTYPE"]

mode = f"{stat.S_IMODE(st.st_mode):o}"
out = (
    fmt.replace("%d", str(st.st_dev))
    .replace("%i", str(st.st_ino))
    .replace("%u", str(uid))
    .replace("%g", str(gid))
    .replace("%s", str(st.st_size))
    .replace("%h", str(st.st_nlink))
    .replace("%a", mode)
    .replace("%F", ftype)
)
sys.stdout.write(out + "\n")
' "$@"
EOF
  } >"$stubs/stat"
fi
# mv -T SOURCE DEST where mv lacks -T (macOS): never move into a directory.
# GNU mv (Linux) runs as it is.
if ! mv --version >/dev/null 2>&1; then
  if [[ "$use_perl" == true ]]; then
    {
      printf '#!%s\n' "$real_perl"
      cat <<'EOF'
use strict;
if (@ARGV && $ARGV[0] eq "-T") {
  shift @ARGV;
  shift @ARGV if @ARGV && $ARGV[0] eq "--";
  if (@ARGV == 2) {
    my ($src, $dst) = @ARGV;
    if (-d $dst && !-l $dst) {
      print STDERR "mv: $dst is a directory\n";
      exit 1;
    }
    exit 0 if rename($src, $dst);
  }
  exec "/bin/mv", "-f", "--", @ARGV or exit 127;
}
exec "/bin/mv", @ARGV or exit 127;
EOF
    } >"$stubs/mv"
  else
    cat >"$stubs/mv" <<'EOF'
#!/bin/sh
[ "${1:-}" = -T ] || exec /bin/mv "$@"
shift
[ "$1" = -- ] && shift
if [ -d "$2" ] && [ ! -L "$2" ]; then echo "mv: $2 is a directory" >&2; exit 1; fi
exec /bin/mv -f -- "$1" "$2"
EOF
  fi
fi
cat >"$stubs/oomctl" <<'EOF'
#!/bin/sh
exit 1
EOF
chmod 0755 "$stubs"/*
# sync FILE: a flush cannot be observed in a fixture; skip the host-wide sync.
ln -s /usr/bin/true "$stubs/sync"

# make_host DIR MEM_GIB [SWAP_GIB] [CORES]: a fixture host with configurable
# RAM, swap and CPU cores, tmpfs /tmp from the packaged tmp.mount, oomd
# installed but disabled with Ubuntu-style vendor drop-ins, and an old
# user-slice policy.
make_host() {
  local root=$1 mem_gib=$2 swap_gib=${3:-8} cores=${4:-16} i
  mkdir -p "$root"/{proc/sys/vm,run/systemd/system,sys/fs/cgroup,etc/sysctl.d,etc/systemd/system/user-1001.slice.d,usr/lib/systemd/system,var/lib/systemd/linger}
  chmod 0755 "$root/var" "$root/var/lib"
  printf 'MemTotal:       %d kB\nMemFree:        1024 kB\n' $((mem_gib * 1024 * 1024)) >"$root/proc/meminfo"
  for ((i = 0; i < cores; i++)); do
    printf 'processor\t: %d\n\n' "$i"
  done >"$root/proc/cpuinfo"
  printf 'Filename\tType\tSize\tUsed\tPriority\n' >"$root/proc/swaps"
  if ((swap_gib > 0)); then
    printf '/swap.img\tfile\t%d\t0\t-2\n' $((swap_gib * 1024 * 1024)) >>"$root/proc/swaps"
  fi
  printf '60\n' >"$root/proc/sys/vm/swappiness"
  printf 'cpuset cpu io memory hugetlb pids rdma misc\n' >"$root/sys/fs/cgroup/cgroup.controllers"
  printf '/dev/root / ext4 rw 0 0\ntmpfs /tmp tmpfs rw,nosuid,nodev 0 0\n' >"$root/proc/mounts"
  printf '# fstab\nUUID=0000 / ext4 defaults 0 1\n' >"$root/etc/fstab"
  printf '[Mount]\nWhat=tmpfs\nWhere=/tmp\nType=tmpfs\n' >"$root/usr/lib/systemd/system/tmp.mount"
  printf '#!/bin/sh\n' >"$root/usr/lib/systemd/systemd-oomd"
  chmod 0755 "$root/usr/lib/systemd/systemd-oomd"
  mkdir -p "$root/usr/lib/systemd/system/user@.service.d" "$root/usr/lib/systemd/system/-.slice.d"
  printf '[Service]\nManagedOOMMemoryPressure=kill\nManagedOOMMemoryPressureLimit=50%%\n' \
    >"$root/usr/lib/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf"
  printf '[Slice]\nManagedOOMSwap=kill\n' >"$root/usr/lib/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf"
  printf '[Slice]\nMemoryHigh=1K\n' >"$root/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf"
  printf 'vm.swappiness = 30\n' >"$root/etc/sysctl.d/60-agent-workstation-swap.conf"
  chmod 0640 "$root/etc/sysctl.d/60-agent-workstation-swap.conf"
}

add_zram_generator() {
  mkdir -p "$1/usr/lib/systemd/system-generators"
  printf '#!/bin/sh\n' >"$1/usr/lib/systemd/system-generators/zram-generator"
  chmod 0755 "$1/usr/lib/systemd/system-generators/zram-generator"
}

# snapshot DIR: every path with its type, mode and content checksum or link.
if [[ "$use_perl" == true ]]; then
  {
    printf '#!%s\n' "$real_perl"
    cat <<'EOF'
use strict;
my @crc_table;
for my $i (0 .. 255) {
  my $c = $i << 24;
  for (0 .. 7) {
    $c = ($c & 0x80000000) ? ((($c << 1) ^ 0x04c11db7) & 0xffffffff) : (($c << 1) & 0xffffffff);
  }
  $crc_table[$i] = $c;
}
sub posix_cksum {
  my ($path) = @_;
  open(my $fh, "<:raw", $path) or die "cannot open $path: $!\n";
  my $crc = 0;
  my $len = 0;
  my $buf;
  while (1) {
    my $n = read($fh, $buf, 65536);
    die "cannot read $path: $!\n" if !defined $n;
    last if $n == 0;
    $len += $n;
    for my $b (unpack("C*", $buf)) {
      $crc = ((($crc << 8) & 0xffffffff) ^ $crc_table[(($crc >> 24) ^ $b) & 0xff]);
    }
  }
  close($fh) or die "cannot close $path: $!\n";
  my $n = $len;
  while ($n > 0) {
    $crc = ((($crc << 8) & 0xffffffff) ^ $crc_table[(($crc >> 24) ^ ($n & 0xff)) & 0xff]);
    $n >>= 8;
  }
  $crc = (~$crc) & 0xffffffff;
  return "$crc $len";
}
chdir($ARGV[0]) or die "chdir: $!\n";
my @paths = (".");
my @stack = (".");
while (@stack) {
  my $dir = pop @stack;
  opendir(my $dh, $dir) or die "opendir $dir: $!\n";
  my @entries = readdir($dh);
  closedir($dh);
  for my $e (@entries) {
    next if $e eq "." || $e eq "..";
    my $p = "$dir/$e";
    push @paths, $p;
    if (!-l $p && -d $p) {
      push @stack, $p;
    }
  }
}
for my $p (sort @paths) {
  my @st = lstat($p) or die "lstat $p: $!\n";
  my $ft = $st[2] & 0170000;
  if ($ft == 0120000) {
    my $t = readlink($p);
    die "cannot readlink $p: $!\n" if !defined $t;
    print "L $p -> $t\n";
  } elsif ($ft == 0100000) {
    my $mode = sprintf("%o", $st[2] & 07777);
    my $ck = posix_cksum($p);
    print "F $p $mode $ck\n";
  } else {
    print "D $p\n";
  }
}
EOF
  } >"$root_work/snapshot.pl"
  chmod 0755 "$root_work/snapshot.pl"
  snapshot_helper="$root_work/snapshot.pl"
  snapshot() {
    "$snapshot_helper" "$1"
  }
else
  snapshot_helper="$root_work/snapshot.py"
  cat >"$snapshot_helper" <<'EOF'
import os, stat, sys

crc_table = []
for i in range(256):
    c = i << 24
    for _ in range(8):
        c = (((c << 1) ^ 0x04C11DB7) & 0xFFFFFFFF) if (c & 0x80000000) else ((c << 1) & 0xFFFFFFFF)
    crc_table.append(c)

def posix_cksum(path):
    crc = 0
    length = 0
    with open(path, "rb") as fh:
        while True:
            buf = fh.read(65536)
            if not buf:
                break
            length += len(buf)
            for b in buf:
                crc = ((crc << 8) & 0xFFFFFFFF) ^ crc_table[((crc >> 24) ^ b) & 0xFF]
    n = length
    while n > 0:
        crc = ((crc << 8) & 0xFFFFFFFF) ^ crc_table[((crc >> 24) ^ (n & 0xFF)) & 0xFF]
        n >>= 8
    return f"{(~crc) & 0xFFFFFFFF} {length}"

os.chdir(sys.argv[1])
paths = ["."]
stack = ["."]
while stack:
    d = stack.pop()
    for name in os.listdir(d):
        p = f"{d}/{name}"
        paths.append(p)
        st = os.lstat(p)
        if stat.S_ISDIR(st.st_mode):
            stack.append(p)
paths.sort(key=lambda s: os.fsencode(s))
for p in paths:
    st = os.lstat(p)
    if stat.S_ISLNK(st.st_mode):
        print(f"L {p} -> {os.readlink(p)}")
    elif stat.S_ISREG(st.st_mode):
        print(f"F {p} {stat.S_IMODE(st.st_mode):o} {posix_cksum(p)}")
    else:
        print(f"D {p}")
EOF
  snapshot() {
    "$real_python3" -I -S -B "$snapshot_helper" "$1"
  }
fi

# assert_reverted DIR BEFORE: revert deleted the state folder, kept the
# persistent lock file (0600 in 0755 parent), and restored everything else
# byte-identically to BEFORE.
if [[ "$real_stat_gnu" == true ]]; then
  file_mode() { "$real_stat" -c %a "$1"; }
  file_inode() { "$real_stat" -c %i "$1"; }
else
  file_mode() { "$real_stat" -f %Lp "$1"; }
  file_inode() { "$real_stat" -f %i "$1"; }
fi
strip_persistent_lock() {
  grep -v -E '^(D \./var/lib/agent-workstation-kit|F \./var/lib/agent-workstation-kit/resource-policy\.lock 600 4294967295 0)$' || true
}
assert_reverted() {
  local root=$1 before=$2 label=${3:-revert} actual
  [[ ! -e "$root/var/lib/agent-workstation-kit/resource-policy" ]] || fail "$label left the state folder behind"
  [[ -d "$root/var/lib/agent-workstation-kit" && ! -L "$root/var/lib/agent-workstation-kit" ]] || fail "$label removed the lock parent directory"
  [[ $(file_mode "$root/var/lib/agent-workstation-kit") == 755 ]] || fail "$label left wrong mode on lock parent: $(file_mode "$root/var/lib/agent-workstation-kit")"
  [[ -f "$root/var/lib/agent-workstation-kit/resource-policy.lock" && ! -L "$root/var/lib/agent-workstation-kit/resource-policy.lock" ]] || fail "$label removed the persistent lock file"
  [[ $(file_mode "$root/var/lib/agent-workstation-kit/resource-policy.lock") == 600 ]] || fail "$label left wrong mode on lock file: $(file_mode "$root/var/lib/agent-workstation-kit/resource-policy.lock")"
  actual=$(snapshot "$root" | strip_persistent_lock)
  before=$(printf '%s\n' "$before" | strip_persistent_lock)
  [[ "$actual" == "$before" ]] || {
    diff <(printf '%s\n' "$before") <(printf '%s\n' "$actual") >&2 || true
    fail "$label did not restore the fixture host exactly"
  }
}

# policy DIR ARGS...: run the script against the fixture DIR. EXTRA_STUBS
# names a directory of stubs that take precedence, to make a step fail.
policy() {
  if [[ ! -e "$root_work/go-on" ]]; then
    printf 'stopped: the test was ended\n' >&2
    exit 1
  fi
  local root=$1
  shift
  TMPDIR="$work/tmp" STUB_STATE="$root.state" AWK_RESOURCE_TEST_ROOT="$root" PATH="${EXTRA_STUBS:+$EXTRA_STUBS:}$stubs:$PATH" \
    "$BASH" "$script" --agent agent-01 "$@"
}

new_host() {
  if [[ ! -e "$root_work/go-on" ]]; then
    printf 'stopped: the test was ended\n' >&2
    exit 1
  fi
  local root="$work/$1"
  make_host "$root" "$2" "${3:-8}" "${4:-16}"
  mkdir -p "$root.state"
  printf '%s\n' "$root"
}

receipt_of() {
  printf '%s/var/lib/agent-workstation-kit/resource-policy/receipt.tsv' "$1"
}

# verify_slice_matches_verifier SLICE TOTAL SWAP CORES DESKTOP [FLAGS...]:
# the phase verifier renders agent-work.slice and its parent agent.slice drop-in
# exactly as apply wrote them. PLANNED_ZRAM_KIB and ACTIVE_ZRAM_KIB mirror zram.
verify_slice_matches_verifier() {
  local slice=$1 total=$2 swap_kib=$3 cores=$4 desktop=$5
  shift 5
  "$real_python3" -I -S -B - "$repo_dir/scripts/lib" "$slice" "$total" "$swap_kib" "$cores" "$desktop" "${PLANNED_ZRAM_KIB:-0}" "${ACTIVE_ZRAM_KIB:-0}" "$@" <<'EOF' || fail "phase verifier disagrees with $slice"
import sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from phase_verification import agent_parent_slice_text, agent_slice_text, resource_values
slice_path = Path(sys.argv[2])
total = int(sys.argv[3])
swap_kib = int(sys.argv[4])
cores = int(sys.argv[5])
desktop = sys.argv[6] == "1"
zram = int(sys.argv[7])
active_zram = int(sys.argv[8])
command = ["apply-resource-policy-linux.sh", "--agent", "agent-01", *sys.argv[9:]]
values = resource_values({"resources": {}}, total, command, swap_total_kib=swap_kib, cpu_cores=cores, desktop=desktop,
                         planned_zram_kib=zram, active_zram_kib=active_zram)
for path, expected in ((slice_path, agent_slice_text("agent-01", values, True)),
                       (slice_path.parent / "agent.slice.d/50-agent-workstation-kit.conf", agent_parent_slice_text(values))):
    if path.read_text() != expected:
        sys.stderr.write("EXPECTED:\n" + expected + "\nACTUAL:\n" + path.read_text())
        raise SystemExit(1)
EOF
}

# verify_receipt_matches_verifier ROOT [FLAGS...]: the phase verifier derives
# both slices from the receipt's approved inputs and readings, never from a
# fresh host reading.
verify_receipt_matches_verifier() {
  local root=$1
  shift
  "$real_python3" -I -S -B - "$repo_dir/scripts/lib" "$root" "$@" <<'EOF' || fail "receipt verifier disagrees with $root"
import sys
from pathlib import Path
sys.path.insert(0, sys.argv[1])
from phase_verification import (
    agent_parent_slice_text,
    agent_slice_text,
    agent_work_dropin_text,
    oomd_conf_text,
    orca_slice_text,
    read_resource_receipt,
    receipt_resource_values,
    user_desktop_protect_text,
    user_root_slice_text,
    user_service_dropin_path,
    user_service_dropin_text,
    user_slice_path,
    user_slice_text,
)
root = Path(sys.argv[2])
command = ["apply-resource-policy-linux.sh", "--agent", "agent-01", *sys.argv[3:]]
receipt = read_resource_receipt(root / "var/lib/agent-workstation-kit/resource-policy/receipt.tsv")
values = receipt_resource_values(receipt, {"resources": {}}, command, "agent-01")
for name, expected in (("etc/systemd/user/agent-work.slice", agent_slice_text("agent-01", values, True)),
                       ("etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf", agent_work_dropin_text(values, True)),
                       ("etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf", agent_parent_slice_text(values)),
                       ("etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf", orca_slice_text(values, True)),
                       ("etc/systemd/user/session.slice.d/50-agent-workstation.conf", user_desktop_protect_text()),
                       ("etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf", user_desktop_protect_text()),
                       ("etc/systemd/oomd.conf.d/50-agent-workstation.conf", oomd_conf_text()),
                       ("etc/systemd/system/user.slice.d/50-agent-workstation.conf", user_root_slice_text()),
                       (str(user_slice_path(1001)).lstrip("/"), user_slice_text("agent-01", values)),
                       (str(user_service_dropin_path(1001)).lstrip("/"), user_service_dropin_text())):
    actual = (root / name).read_text()
    if actual != expected:
        sys.stderr.write("EXPECTED:\n" + expected + "\nACTUAL:\n" + actual)
        raise SystemExit(1)
EOF
}

# Snapshot the real host paths before any group runs; checked again after all
# groups finish to prove nothing outside the test folder changed.
host_paths=(/var/lib/agent-workstation-kit /etc/systemd/user /etc/sysctl.d /var/lib/systemd/linger
  /proc/sys/vm/swappiness /etc/systemd/system)
host_state() {
  local path
  for path in "${host_paths[@]}"; do
    if [[ -d "$path" ]]; then
      printf '%s\n' "$path"
      ls -lA "$path" 2>/dev/null || printf 'unreadable\n'
    elif [[ -e "$path" ]]; then
      printf '%s %s\n' "$path" "$(cksum <"$path" 2>/dev/null || printf 'unreadable')"
    else
      printf '%s absent\n' "$path"
    fi
  done
}
host_before=$(host_state)

group_core_part1() {
# 1. Preview changes nothing, shows derivations, and names every planned change.
host=$(new_host preview 60 16 32)
before=$(snapshot "$host")
preview=$(policy "$host")
[[ "$(snapshot "$host")" == "$before" ]] || fail 'preview changed the fixture host'
if grep -Eq '^(enable|disable|daemon-reload|--user)' "$host.state/systemctl.log"; then
  fail 'preview ran a state-changing systemctl command'
fi
[[ ! -e "$host.state/loginctl.log" ]] || fail 'preview ran loginctl'
for expected in \
  'Host memory:        60.0 GiB' \
  'Host CPUs:          32' \
  'Host role:          desktop (graphical.target active)' \
  'MemoryMax:          42.8 GiB = 60.0 GiB RAM - 17.2 GiB reserve (16 GiB desktop default + 2% of RAM)' \
  'MemoryHigh:         38.5 GiB = 42.8 GiB MemoryMax - 4.3 GiB (min(10% of MemoryMax, 8 GiB))' \
  'MemorySwapMax:      1.0 GiB = min(10% of 16.0 GiB disk swap, 1 GiB)' \
  'Ordered ceilings:   orca_agents.slice (28.9 GiB / 32.1 GiB) < agent-work.slice (32.7 GiB / 36.4 GiB) < user-1001.slice (38.5 GiB / 42.8 GiB)' \
  'Outside the slice:  17.2 GiB (reserve 17.2 GiB: 16 GiB desktop default + 2% of RAM)' \
  'User desktop shield: session.slice and agent-desktop.slice (MemoryLow=2G, ManagedOOMPreference=omit)' \
  'CPUWeight:          50 on agent.slice (default: 50; app.slice and session.slice keep 100)' \
  'CPUQuota:           3000% = (32 cores - 2 reserved) x 100% (formula: clamp(ceil(32 x 0.05), 2, 4))' \
  "Would create /etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf (backup first; applies CPUWeight=50 to every user's agent.slice)" \
  'Would create /etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf' \
  'Would create /etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf' \
  'Would create /etc/systemd/user/session.slice.d/50-agent-workstation.conf' \
  'Would create /etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf' \
  'Would create /etc/systemd/user/agent-work.slice' \
  'Would create /etc/systemd/oomd.conf.d/50-agent-workstation.conf' \
  'Would replace /etc/sysctl.d/60-agent-workstation-swap.conf' \
  'Would create /etc/systemd/system/user.slice.d/50-agent-workstation.conf' \
  'Would replace /etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf' \
  'Would create /etc/systemd/system/user@1001.service.d/50-agent-workstation.conf' \
  'Would mask tmp.mount' 'Would set vm.swappiness from 60 to 10' \
  'Would run loginctl enable-linger agent-01' 'Would run systemctl enable systemd-oomd.service' \
  'Would run systemctl start systemd-oomd.service' \
  'Would create /etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf' \
  'Would create /etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf' \
  'oomd scope:         agent-work.slice and orca_agents.slice (user workload slices only; user-1001.slice excluded); overrides 2 vendor default drop-in(s)' \
  'ManagedOOMMemoryPressureLimit=50%' '(oomctl unavailable or systemd-oomd not running)' \
  'Preview only'; do
  grep -Fq "$expected" <<<"$preview" || fail "preview is missing: $expected"
done

# An inherited APPLY_CHANGES must not turn a preview into an apply.
APPLY_CHANGES=true policy "$host" >/dev/null
[[ "$(snapshot "$host")" == "$before" ]] || fail 'inherited APPLY_CHANGES changed the fixture host'

# 2. Formula matrix: 16, 60, 128, 512 GiB desktop and 16 GiB headless.
# CPUWeight sits on agent.slice, the parent beside app.slice and session.slice.
check_formula_case() {
  local label=$1 mem_gib=$2 swap_gib=$3 cores=$4 desktop=$5
  local exp_max=$6 exp_high=$7 exp_swap=$8 exp_quota=$9 exp_tasks=${10}
  local root slice parent
  root=$(new_host "matrix-$label" "$mem_gib" "$swap_gib" "$cores")
  STUB_GRAPHICAL_TARGET=$desktop policy "$root" --apply >/dev/null
  slice="$root/etc/systemd/user/agent-work.slice"
  parent="$root/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf"
  [[ ! -e "$root/etc/systemd/user/agent.slice" ]] || fail "matrix $label wrote a whole agent.slice instead of a drop-in"
  grep -Fxq 'CPUWeight=50' "$parent" || fail "matrix $label agent.slice drop-in missing CPUWeight=50 (got: $(cat "$parent"))"
  if grep -q '^ConditionUser=' "$parent"; then
    fail "matrix $label agent.slice drop-in must not set ConditionUser (got: $(cat "$parent"))"
  fi
  if grep -q '^CPUWeight=' "$slice"; then
    fail "matrix $label agent-work.slice still sets CPUWeight"
  fi
  for line in \
    'ConditionUser=agent-01' \
    "CPUQuota=${exp_quota}%" \
    "TasksMax=${exp_tasks}" \
    "MemoryHigh=${exp_high}K" \
    "MemoryMax=${exp_max}K" \
    "MemorySwapMax=${exp_swap}K" \
    'ManagedOOMMemoryPressure=kill' \
    'ManagedOOMMemoryPressureLimit=50%' \
    'ManagedOOMSwap=kill'; do
    grep -Fxq "$line" "$slice" || fail "matrix $label slice missing: $line (got: $(cat "$slice"))"
  done
  verify_slice_matches_verifier "$slice" $((mem_gib * 1048576)) $((swap_gib * 1048576)) "$cores" "$desktop"
  verify_receipt_matches_verifier "$root"
}

# 16 GiB desktop (<32 GiB): user max = 8053064 K -> agent-work max = 6845104 K, high = 6160594 K; disk swap = 10%(8 GiB) = 838860 K; 16 cores -> 1400%
check_formula_case desktop-16 16 8 16 1 6845104 6160594 838860 1400 4096
# 60 GiB desktop (>=32 GiB): user max = 44879053 K -> agent-work max = 38147195 K, high = 34332476 K; disk swap capped at 1 GiB (1048576 K); 32 cores -> 3000%
check_formula_case desktop-60 60 16 32 1 38147195 34332476 1048576 3000 7680
# 128 GiB desktop: user max = 114756158 K -> agent-work max = 97542734 K, high = max - 8 GiB = 89154126 K; disk swap capped at 1 GiB; 64 cores -> 6000%
check_formula_case desktop-128 128 64 64 1 97542734 89154126 1048576 6000 16384
# 512 GiB desktop: user max = 509356278 K -> agent-work max = 432952836 K, high = max - 8 GiB = 424564228 K; disk swap capped at 1 GiB; 128 cores -> 12400%
check_formula_case desktop-512 512 64 128 1 432952836 424564228 1048576 12400 16384
# 16 GiB headless: user max = 14344520 K -> agent-work max = 12192842 K, high = 10973558 K; disk swap = 10%(8 GiB) = 838860 K; 8 cores -> 600%
check_formula_case headless-16 16 8 8 0 12192842 10973558 838860 600 4096

# Display manager active without graphical.target counts as desktop (8 GiB default).
host=$(new_host dm-desktop 16 8 16)
dm_preview=$(STUB_GRAPHICAL_TARGET=0 STUB_DISPLAY_MANAGER=gdm3.service policy "$host")
grep -Fq 'Host role:          desktop (gdm3.service active)' <<<"$dm_preview" || fail 'display manager was not detected as desktop'
grep -Fq '8 GiB desktop default + 2% of RAM' <<<"$dm_preview" || fail 'display manager did not use 8 GiB desktop default'

# On 1 or 2 CPUs the core reserve is lowered below the clamp, and the preview says so.
host=$(new_host two-cores 16 8 2)
out=$(STUB_GRAPHICAL_TARGET=0 policy "$host")
grep -Fq 'CPUQuota:           100% = (2 cores - 1 reserved) x 100% (formula: clamp(ceil(2 x 0.05), 2, 4), lowered to 1 so agent work keeps one core)' <<<"$out" ||
  fail "2-core preview does not name the lowered clamp: $(grep CPUQuota <<<"$out")"
host=$(new_host one-core 16 8 1)
out=$(STUB_GRAPHICAL_TARGET=0 policy "$host")
grep -Fq 'lowered to 0 so agent work keeps one core' <<<"$out" || fail '1-core preview does not name the lowered clamp'

# 3. --measure is informational: it reads every top-level cgroup (init.scope
# included) minus the agent's agent.slice subtree, shows 1.5x next to the role
# default, and never changes the reserve, whether larger or smaller.
cg=/sys/fs/cgroup
manager=user.slice/user-1001.slice/user@1001.service
host=$(new_host measure-large 60 8 16)
mkdir -p "$host$cg/init.scope" "$host$cg/system.slice" "$host$cg/$manager/agent.slice/agent-work.slice"
# init 1 + system 3 + user.slice 22 (20 of it in agent.slice) - 20 = 6 GiB -> 1.5x = 9 GiB (> 8 GiB default).
printf '%d\n' $((1 << 30)) >"$host$cg/init.scope/memory.current"
printf '%d\n' $((3 << 30)) >"$host$cg/system.slice/memory.current"
printf '%d\n' $((22 << 30)) >"$host$cg/user.slice/memory.current"
printf '%d\n' $((20 << 30)) >"$host$cg/$manager/agent.slice/memory.current"
measured_preview=$(policy "$host" --measure --apply)
grep -Fq 'Measured baseline:  6.0 GiB in use outside agent work x 1.5 = 9.0 GiB (informational, not applied; role default: 16 GiB desktop)' <<<"$measured_preview" ||
  fail "measured baseline line missing: $measured_preview"
grep -Fq '16 GiB desktop default + 2% of RAM' <<<"$measured_preview" || fail 'a larger measured value changed the reserve derivation'
# 60 GiB desktop default: user max = 44879053 K, agent-work max = 38147195 K, as without --measure.
grep -Fxq 'MemoryMax=38147195K' "$host/etc/systemd/user/agent-work.slice" || fail 'a larger measured value changed MemoryMax'
verify_receipt_matches_verifier "$host" --measure

host=$(new_host measure-small 60 8 16)
mkdir -p "$host$cg/system.slice"
printf '%d\n' $((2 << 30)) >"$host$cg/system.slice/memory.current"
measured_small=$(policy "$host" --measure --apply)
grep -Fq 'Measured baseline:  2.0 GiB in use outside agent work x 1.5 = 3.0 GiB (informational, not applied; role default: 16 GiB desktop)' <<<"$measured_small" ||
  fail 'small measured baseline line missing'
grep -Fxq 'MemoryMax=38147195K' "$host/etc/systemd/user/agent-work.slice" || fail 'a smaller measured value changed MemoryMax'

# 4. No swap gives MemorySwapMax=0K.
host=$(new_host no-swap 64 0 16)
no_swap_out=$(policy "$host" --apply)
grep -Fxq 'MemorySwapMax=0K' "$host/etc/systemd/user/agent-work.slice" || fail 'no swap did not produce MemorySwapMax=0K'
grep -Fq 'no swap configured' <<<"$no_swap_out" || fail 'no swap derivation missing from preview'

# Planned zram counts toward the swap total: 8 GiB disk swap + 25% of 64 GiB
# zram = 24 GiB -> MemorySwapMax = 6 GiB (6291456 K), not 2 GiB.
host=$(new_host zram-swap 64 8 16)
add_zram_generator "$host"
zram_out=$(policy "$host" --zram-percent 25 --apply)
grep -Fxq 'MemorySwapMax=6291456K' "$host/etc/systemd/user/agent-work.slice" ||
  fail "planned zram was not counted in the swap total: $(grep MemorySwapMax "$host/etc/systemd/user/agent-work.slice")"
grep -Fq 'MemorySwapMax:      6.0 GiB = min(25% of (8.0 GiB swap + 16.0 GiB planned zram at 25% of RAM), 8 GiB)' <<<"$zram_out" ||
  fail "planned zram is not named in the derivation: $(grep MemorySwapMax <<<"$zram_out")"
PLANNED_ZRAM_KIB=$((16 * 1048576)) verify_slice_matches_verifier "$host/etc/systemd/user/agent-work.slice" \
  $((64 * 1048576)) $((8 * 1048576)) 16 1 --zram-percent 25
verify_receipt_matches_verifier "$host" --zram-percent 25

# Existing zram device resized UP: 8 GiB disk swap + 4 GiB active zram, resized
# to 25% of 64 GiB (16 GiB). Active 4 GiB is replaced (not added, not kept):
# 8 + 16 = 24 GiB -> MemorySwapMax = 6 GiB (6291456 K).
host=$(new_host zram-resize-up 64 8 16)
add_zram_generator "$host"
printf '/dev/zram0\tpartition\t%d\t0\t100\n' $((4 * 1048576)) >>"$host/proc/swaps"
zram_up=$(policy "$host" --zram-percent 25 --apply)
grep -Fxq 'MemorySwapMax=6291456K' "$host/etc/systemd/user/agent-work.slice" ||
  fail "zram resize up did not replace active zram: $(grep MemorySwapMax "$host/etc/systemd/user/agent-work.slice")"
grep -Fq 'MemorySwapMax:      6.0 GiB = min(25% of (8.0 GiB disk swap + 16.0 GiB planned zram at 25% of RAM, replacing 4.0 GiB active zram), 8 GiB)' <<<"$zram_up" ||
  fail "zram resize up derivation wrong: $(grep MemorySwapMax <<<"$zram_up")"
PLANNED_ZRAM_KIB=$((16 * 1048576)) ACTIVE_ZRAM_KIB=$((4 * 1048576)) verify_slice_matches_verifier \
  "$host/etc/systemd/user/agent-work.slice" $((64 * 1048576)) $((12 * 1048576)) 16 1 --zram-percent 25
verify_receipt_matches_verifier "$host" --zram-percent 25

# Existing zram device resized DOWN: 4 GiB disk swap + 28 GiB active zram,
# resized to 25% of 64 GiB (16 GiB). Active 28 GiB is replaced:
# 4 + 16 = 20 GiB -> MemorySwapMax = 5 GiB (5242880 K), not 8 GiB.
host=$(new_host zram-resize-down 64 4 16)
add_zram_generator "$host"
printf '/dev/zram0\tpartition\t%d\t0\t100\n' $((28 * 1048576)) >>"$host/proc/swaps"
zram_down=$(policy "$host" --zram-percent 25 --apply)
grep -Fxq 'MemorySwapMax=5242880K' "$host/etc/systemd/user/agent-work.slice" ||
  fail "zram resize down did not replace active zram: $(grep MemorySwapMax "$host/etc/systemd/user/agent-work.slice")"
grep -Fq 'MemorySwapMax:      5.0 GiB = min(25% of (4.0 GiB disk swap + 16.0 GiB planned zram at 25% of RAM, replacing 28.0 GiB active zram), 8 GiB)' <<<"$zram_down" ||
  fail "zram resize down derivation wrong: $(grep MemorySwapMax <<<"$zram_down")"
PLANNED_ZRAM_KIB=$((16 * 1048576)) ACTIVE_ZRAM_KIB=$((28 * 1048576)) verify_slice_matches_verifier \
  "$host/etc/systemd/user/agent-work.slice" $((64 * 1048576)) $((32 * 1048576)) 16 1 --zram-percent 25
verify_receipt_matches_verifier "$host" --zram-percent 25

# 5. Apply writes backups and receipt; repeat apply changes nothing; revert restores byte-identical state.
host=$(new_host apply 64 8 16)
before=$(snapshot "$host")
policy "$host" --apply >/dev/null
[[ -L "$host/etc/systemd/system/tmp.mount" && $(readlink "$host/etc/systemd/system/tmp.mount") == /dev/null ]] ||
  fail 'tmp.mount was not masked'
# K3: ordered ceilings (orca_agents.slice < agent-work.slice < user-<uid>.slice)
# and user desktop protection (session.slice, agent-desktop.slice + ancestor MemoryLow=2G).
user_slice="$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf"
work_dropin="$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf"
orca_slice="$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf"
for key in CPUQuota TasksMax MemorySwapMax; do
  grep -Fxq "$(grep -E "^$key=" "$host/etc/systemd/user/agent-work.slice")" "$user_slice" ||
    fail "user slice does not carry the agent-work $key"
done
for key in ManagedOOMMemoryPressure ManagedOOMMemoryPressureLimit ManagedOOMSwap; do
  if grep -Eq "^$key=" "$user_slice"; then
    fail "user slice must not set $key across the system/user boundary"
  fi
done
grep -Fxq 'MemoryLow=2G' "$user_slice" || fail 'user slice missing MemoryLow=2G'
grep -Fxq 'MemoryLow=2G' "$host/etc/systemd/system/user.slice.d/50-agent-workstation.conf" || fail 'user.slice drop-in missing MemoryLow=2G'
grep -Fxq 'MemoryLow=2G' "$host/etc/systemd/system/user@1001.service.d/50-agent-workstation.conf" || fail 'user@1001.service drop-in missing MemoryLow=2G'
if grep -Fxq 'MemoryHigh=1K' "$user_slice"; then
  fail 'user slice kept the old value'
fi
for key in MemoryHigh MemoryMax MemorySwapMax ManagedOOMMemoryPressure ManagedOOMMemoryPressureLimit ManagedOOMSwap; do
  grep -Fxq "$(grep -E "^$key=" "$host/etc/systemd/user/agent-work.slice")" "$work_dropin" ||
    fail "agent-work.slice drop-in does not match agent-work.slice $key"
done
for line in 'CPUWeight=50' 'TasksMax=4096' 'ManagedOOMMemoryPressure=kill' 'ManagedOOMMemoryPressureLimit=50%' 'ManagedOOMSwap=kill'; do
  grep -Fxq "$line" "$orca_slice" || fail "orca_agents.slice drop-in missing: $line"
done
for prot in "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf"; do
  for line in '[Slice]' 'MemoryLow=2G' 'ManagedOOMPreference=omit'; do
    grep -Fxq "$line" "$prot" || fail "$prot missing: $line"
  done
done
oomd_conf="$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf"
for line in '[OOM]' 'DefaultMemoryPressureDurationSec=10s' 'SwapUsedLimit=50%'; do
  grep -Fxq "$line" "$oomd_conf" || fail "oomd.conf.d drop-in missing: $line"
done
for override in 'user@.service.d/10-oomd-user-service-defaults.conf' '-.slice.d/10-oomd-root-slice-defaults.conf'; do
  grep -Fxq 'ManagedOOMMemoryPressure=auto' "$host/etc/systemd/system/$override" || fail "oomd default not overridden: $override"
  grep -Fxq 'ManagedOOMSwap=auto' "$host/etc/systemd/system/$override" || fail "oomd swap default not overridden: $override"
done
grep -Fxq '[Service]' "$host/etc/systemd/system/user@.service.d/10-oomd-user-service-defaults.conf" || fail 'user@ override lacks [Service]'
grep -Fxq '[Slice]' "$host/etc/systemd/system/-.slice.d/10-oomd-root-slice-defaults.conf" || fail 'root slice override lacks [Slice]'
[[ $(cat "$host/proc/sys/vm/swappiness") == 10 ]] || fail 'swappiness was not set'
[[ -f "$host/var/lib/systemd/linger/agent-01" ]] || fail 'linger was not enabled'
[[ -f "$host.state/oomd-enabled" ]] || fail 'systemd-oomd was not enabled'
grep -Fxq 'daemon-reload' "$host.state/systemctl.log" || fail 'systemd was not reloaded'
grep -Fxq -- '--user --machine=agent-01@ daemon-reload' "$host.state/systemctl.log" || fail 'user manager was not reloaded'
receipt=$(receipt_of "$host")
grep -Fq $'file\t/etc/sysctl.d/60-agent-workstation-swap.conf\treplaced' "$receipt" || fail 'receipt lacks the replaced file'
grep -Fq $'dir\t/etc/systemd/user/agent.slice.d\tcreated' "$receipt" || fail 'receipt lacks agent.slice.d creation'
grep -Fq $'file\t/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf\tcreated' "$receipt" || fail 'receipt lacks agent.slice drop-in'
grep -Fq $'sysctl\tvm.swappiness\t60\t10' "$receipt" || fail 'receipt lacks the swappiness change'
# The receipt keeps the formula version, approved inputs, readings and written values.
for line in $'formula\t3' $'input\tcpu_weight\t-' $'input\tmemory_max_percent\t-' $'input\tzram_percent\t0' \
  $'reading\tram_kib\t67108864' $'reading\tswap_kib\t8388608' $'reading\tzram_kib\t0' $'reading\tzram_planned_kib\t0' \
  $'reading\tcpu_cores\t16' $'reading\trole\tdesktop' $'value\tmemory_max_kib\t48989471' \
  $'value\tcpu_weight\t50' $'value\tcpu_quota_percent\t1400' $'value\tswap_max_kib\t838860' \
  $'value\tswappiness\t10' $'state\tcomplete'; do
  grep -Fxq "$line" "$receipt" || fail "receipt lacks: ${line//$'\t'/ }"
done
# Every recorded intent has its completion.
[[ $(grep -c '^begin' "$receipt") -eq $(grep -c '^done' "$receipt") ]] || fail 'receipt has an intent without its completion'
cmp -s "$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_sysctl.d_60-agent-workstation-swap.conf" \
  "$work/preview/etc/sysctl.d/60-agent-workstation-swap.conf" || fail 'backup differs from the original file'
if find "$host" -name '*.agent-workstation-tmp' | grep -q .; then
  fail 'apply left a temporary file behind'
fi

# A repeat apply changes nothing.
after=$(snapshot "$host")
repeat=$(policy "$host" --apply)
grep -Fq 'already applied' <<<"$repeat" || fail 'repeat apply did not report an applied policy'
[[ "$(snapshot "$host")" == "$after" ]] || fail 'repeat apply changed the fixture host'

# A different policy over an existing receipt is refused.
if output=$(policy "$host" --memory-max-percent 85 --apply 2>&1); then
  fail 'expected a changed policy over an existing receipt to be refused'
fi
grep -Fq 'differ from the approved inputs' <<<"$output" || fail "changed policy printed: $output"

# Revert preview changes nothing; revert apply reloads both managers and restores byte-identical files.
policy "$host" --revert >/dev/null
[[ "$(snapshot "$host")" == "$after" ]] || fail 'revert preview changed the fixture host'
: >"$host.state/systemctl.log"
policy "$host" --revert --apply >/dev/null
grep -Fxq 'daemon-reload' "$host.state/systemctl.log" || fail 'revert did not reload systemd'
grep -Fxq -- '--user --machine=agent-01@ daemon-reload' "$host.state/systemctl.log" || fail 'revert did not reload the user manager'
assert_reverted "$host" "$before" 'revert'
[[ ! -f "$host.state/oomd-enabled" ]] || fail 'revert left systemd-oomd enabled'
grep -Fxq 'disable-linger agent-01' "$host.state/loginctl.log" || fail 'revert did not disable linger'

# Pre-existing agent.slice, sibling drop-in, and existing 50-agent-workstation-kit.conf:
# apply backs up and replaces our drop-in without touching agent.slice or sibling drop-ins,
# does not record creating agent.slice.d, and revert restores the earlier drop-in and keeps .d.
host=$(new_host existing-dropin 64 8 16)
mkdir -p "$host/etc/systemd/user/agent.slice.d"
printf '[Unit]\nDescription=Vendor agent slice\n' >"$host/etc/systemd/user/agent.slice"
printf '[Slice]\nIOWeight=80\n' >"$host/etc/systemd/user/agent.slice.d/10-local.conf"
printf '[Slice]\nCPUWeight=80\n' >"$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf"
chmod 0640 "$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf"
before=$(snapshot "$host")
policy "$host" --apply >/dev/null
grep -Fxq 'Description=Vendor agent slice' "$host/etc/systemd/user/agent.slice" || fail 'apply altered pre-existing agent.slice'
grep -Fxq 'IOWeight=80' "$host/etc/systemd/user/agent.slice.d/10-local.conf" || fail 'apply altered sibling drop-in'
grep -Fxq 'CPUWeight=50' "$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf" || fail 'apply did not replace existing drop-in'
if grep -Fq $'dir\t/etc/systemd/user/agent.slice.d\tcreated' "$(receipt_of "$host")"; then
  fail 'receipt recorded creating a pre-existing agent.slice.d'
fi
grep -Fq $'file\t/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf\treplaced' "$(receipt_of "$host")" ||
  fail 'receipt did not record replacing existing drop-in'
policy "$host" --revert --apply >/dev/null
assert_reverted "$host" "$before" 'existing drop-in revert'

# Pre-existing empty agent.slice.d: revert removes the drop-in but leaves the directory.
host=$(new_host existing-dropin-dir 64 8 16)
mkdir -p "$host/etc/systemd/user/agent.slice.d"
before=$(snapshot "$host")
policy "$host" --apply >/dev/null
if grep -Fq $'dir\t/etc/systemd/user/agent.slice.d\tcreated' "$(receipt_of "$host")"; then
  fail 'receipt recorded creating a pre-existing empty agent.slice.d'
fi
policy "$host" --revert --apply >/dev/null
assert_reverted "$host" "$before" 'pre-existing empty drop-in dir revert'
[[ -d "$host/etc/systemd/user/agent.slice.d" ]] || fail 'revert removed a pre-existing agent.slice.d'

# A version 2 receipt of an earlier script has no meta lines. A finished create
# reverts when the file still has its installed bytes, owner, group and mode 644;
# with another owner, group or mode, or without its completion, it is refused.
host=$(new_host earlier-receipt 64 8 16)
before=$(snapshot "$host")
policy "$host" --apply >/dev/null
receipt=$(receipt_of "$host")
awk -F'\t' -v OFS='\t' '
  $1 == "meta" || $1 == "replaced" { next }
  $1 == "begin" && $5 == "replacing" { $5 = "replaced" }
  $1 == "begin" && $3 == "service" { $5 = "enabled" }
  { print }' "$receipt" >"$work/receipt-without-meta"
cat "$work/receipt-without-meta" >"$receipt"
created_id=$(awk -F'\t' '$1 == "begin" && $4 == "/etc/systemd/user/agent-work.slice" { print $2 }' "$receipt")
[[ -n "$created_id" ]] || fail 'the receipt without meta lines lacks the created slice'
chmod 0600 "$host/etc/systemd/user/agent-work.slice"
edited=$(snapshot "$host")
if policy "$host" --revert --apply >/dev/null 2>&1; then
  fail 'revert without meta lines removed a created file with another mode'
fi
[[ "$(snapshot "$host")" == "$edited" ]] || fail 'a refused revert without meta lines changed the fixture host'
chmod 0644 "$host/etc/systemd/user/agent-work.slice"
edited=$(snapshot "$host")
for owner_and_group in 1001: 0:4242; do
  if output=$(STUB_NONROOT_PATH="$host/etc/systemd/user/agent-work.slice" STUB_NONROOT_UID="${owner_and_group%:*}" \
    STUB_NONROOT_GID="${owner_and_group#*:}" policy "$host" --revert --apply 2>&1); then
    fail "revert without meta lines removed a created file with owner and group $owner_and_group"
  fi
  grep -Fq 'agent-work.slice owner, group or permissions changed after apply' <<<"$output" ||
    fail "revert without meta lines at owner and group $owner_and_group printed: $output"
  [[ "$(snapshot "$host")" == "$edited" ]] || fail 'a refused revert over another owner or group changed the fixture host'
done
grep -v -x -F "done"$'\t'"$created_id" "$work/receipt-without-meta" >"$receipt"
if policy "$host" --revert --apply >/dev/null 2>&1; then
  fail 'revert without meta lines removed a file whose create did not finish'
fi
cat "$work/receipt-without-meta" >"$receipt"
if ! output=$(policy "$host" --revert --apply 2>&1); then
  fail "revert of a receipt without meta lines was refused: $output"
fi
assert_reverted "$host" "$before" 'revert of a receipt without meta lines'

# Old receipts (older receipt version or older/missing formula marker) are
# refused before any change, without migration.
earlier_msg="This host's resource policy was applied by an earlier version. Revert it with the version that applied it, then apply again."

# An old receipt with zram_percent > 0 and zram_planned_kib = 0 (no formula
# marker) is refused on preview, apply, and revert, and nothing is changed.
host=$(new_host old-receipt-zram 64 8 16)
add_zram_generator "$host"
policy "$host" --zram-percent 25 --apply >/dev/null
"$real_python3" -I -S -B - "$host" <<'EOF'
import sys
from pathlib import Path
host = Path(sys.argv[1])
rc = host / "var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
lines = []
for line in rc.read_text().splitlines():
    if line.startswith("formula\t"):
        continue
    if line.startswith("reading\tzram_planned_kib\t"):
        line = "reading\tzram_planned_kib\t0"
    elif line.startswith("value\tswap_max_kib\t"):
        line = "value\tswap_max_kib\t2097152"
    lines.append(line)
rc.write_text("\n".join(lines) + "\n")
sl = host / "etc/systemd/user/agent-work.slice"
sl.write_text(sl.read_text().replace("MemorySwapMax=6291456K", "MemorySwapMax=2097152K"))
EOF
rm -f "$host/var/lib/agent-workstation-kit/resource-policy.lock"
before=$(snapshot "$host")
for args in '--zram-percent 25' '--zram-percent 25 --apply' '--revert --apply'; do
  # shellcheck disable=SC2086 # intentional word split on test arg sets
  if output=$(policy "$host" $args 2>&1); then
    fail "expected old zram receipt ($args) to be refused"
  fi
  grep -Fq "$earlier_msg" <<<"$output" || fail "old zram receipt ($args) printed: $output"
  [[ "$(snapshot "$host")" == "$before" ]] || fail "refused old zram receipt ($args) changed the fixture host"
done

# An explicit older formula marker (formula 1) and an older receipt version
# (version 1) are also refused without changing anything.
host=$(new_host old-formula-1 64 8 16)
policy "$host" --apply >/dev/null
sed 's/^formula	3$/formula	1/' "$(receipt_of "$host")" >"$work/rc-f1"
mv "$work/rc-f1" "$(receipt_of "$host")"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected formula 1 receipt to be refused'
fi
grep -Fq "$earlier_msg" <<<"$output" || fail "formula 1 receipt printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused formula 1 receipt changed the fixture host'

host=$(new_host old-version-1 64 8 16)
mkdir -p "$host/var/lib/agent-workstation-kit/resource-policy"
printf 'version\t1\nagent\tagent-01\nfile\t/etc/systemd/user/agent-work.slice\tcreated\t-\t-\n' >"$(receipt_of "$host")"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected version 1 receipt to be refused'
fi
grep -Fq "$earlier_msg" <<<"$output" || fail "version 1 receipt printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused version 1 receipt changed the fixture host'

# Changed memory and swap readings between apply, repeat apply and verify: the
# repeat apply reuses the approved readings and changes nothing, and the
# verifier derives the values from the receipt instead of the host.
host=$(new_host reread 64 8 16)
policy "$host" --apply >/dev/null
printf 'MemTotal:       %d kB\nMemFree:        1024 kB\n' $((63 * 1024 * 1024 + 4321)) >"$host/proc/meminfo"
printf 'Filename\tType\tSize\tUsed\tPriority\n/swap.img\tfile\t%d\t0\t-2\n' $((4 * 1024 * 1024)) >"$host/proc/swaps"
after=$(snapshot "$host")
if ! repeat=$(policy "$host" --apply 2>&1); then
  fail "repeat apply after a changed memory reading was refused: $repeat"
fi
grep -Fq 'already applied' <<<"$repeat" || fail 'repeat apply after a changed reading did not report an applied policy'
grep -Fq 'the approved reading 67108864 from the receipt is kept' <<<"$repeat" || fail 'changed memory reading was not reported'
grep -Fq 'Host memory:        64.0 GiB' <<<"$repeat" || fail 'repeat apply did not reuse the approved memory reading'
[[ "$(snapshot "$host")" == "$after" ]] || fail 'repeat apply after a changed reading changed the fixture host'
printf 'MemTotal:       %d kB\n' $((65 * 1024 * 1024)) >"$host/proc/meminfo"
verify_receipt_matches_verifier "$host"

# A revert is refused when a managed file changed after apply.
host=$(new_host edited 64)
policy "$host" --apply >/dev/null
printf 'MemoryMax=infinity\n' >>"$host/etc/systemd/user/agent-work.slice"
edited=$(snapshot "$host")
if policy "$host" --revert --apply >/dev/null 2>&1; then
  fail 'expected a revert over an edited file to be refused'
fi
[[ "$(snapshot "$host")" == "$edited" ]] || fail 'a refused revert changed the fixture host'

# 6. Overrides win and are labelled; zram planning switches swappiness to 100.
host=$(new_host overrides-pct 128 32 16)
add_zram_generator "$host"
out=$(policy "$host" --memory-high-percent 60 --memory-max-percent 75 --swap-max-percent 0 \
  --cpu-weight 75 --reserve-cores 4 --zram-percent 25 --tmp keep --apply)
total=$((128 * 1024 * 1024))
grep -Fxq "MemoryHigh=$((total * 60 / 100))K" "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" || fail 'flag share not used for user-slice MemoryHigh'
grep -Fxq "MemoryMax=$((total * 75 / 100))K" "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" || fail 'flag share not used for user-slice MemoryMax'
grep -Fxq "MemoryHigh=$(( (total * 60 / 100) * 85 / 100 ))K" "$host/etc/systemd/user/agent-work.slice" || fail 'flag share not scaled for agent-work MemoryHigh'
grep -Fxq "MemoryMax=$(( (total * 75 / 100) * 85 / 100 ))K" "$host/etc/systemd/user/agent-work.slice" || fail 'flag share not scaled for agent-work MemoryMax'
grep -Fxq 'MemorySwapMax=0K' "$host/etc/systemd/user/agent-work.slice" || fail 'flag share not used for MemorySwapMax'
grep -Fxq 'CPUWeight=75' "$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf" || fail '--cpu-weight override not written to agent.slice drop-in'
grep -Fxq 'CPUQuota=1200%' "$host/etc/systemd/user/agent-work.slice" || fail '--reserve-cores override not written'
grep -Fxq 'zram-size = ram * 25 / 100' "$host/etc/systemd/zram-generator.conf" || fail 'zram size not written'
grep -Fxq 'vm.swappiness = 100' "$host/etc/sysctl.d/60-agent-workstation-swap.conf" || fail 'zram swappiness not used'
[[ ! -e "$host/etc/systemd/system/tmp.mount" ]] || fail '--tmp keep masked tmp.mount'
for label in \
  '(override: --memory-max-percent)' \
  '(override: --memory-high-percent)' \
  '(override: --swap-max-percent)' \
  '(override: --cpu-weight 75)' \
  '(override: --reserve-cores 4)' \
  'reserve overridden by --memory-max-percent'; do
  grep -Fq "$label" <<<"$out" || fail "override label missing from preview: $label"
done
PLANNED_ZRAM_KIB=$((total / 4)) verify_slice_matches_verifier "$host/etc/systemd/user/agent-work.slice" "$total" $((32 * 1048576)) 16 1 \
  --memory-high-percent 60 --memory-max-percent 75 --swap-max-percent 0 --cpu-weight 75 --reserve-cores 4
verify_receipt_matches_verifier "$host" --memory-high-percent 60 --memory-max-percent 75 --swap-max-percent 0 \
  --cpu-weight 75 --reserve-cores 4 --zram-percent 25 --tmp keep

# --reserve-fixed-gib (decimal GiB, normalised) and --memory-reserve-percent overrides win and are labelled.
host=$(new_host override-fixed 60 8 16)
out=$(policy "$host" --reserve-fixed-gib 6.50 --apply)
grep -Fq '6.5 GiB override (--reserve-fixed-gib) + 2% of RAM' <<<"$out" || fail 'fixed reserve override not labelled'
grep -Fxq $'input\treserve_fixed_gib\t6.5' "$(receipt_of "$host")" || fail '--reserve-fixed-gib 6.50 was not normalised to 6.5'
# 60 GiB - (6.5 GiB + 2% of 60 GiB) = 62914560 - (6815744 + 1258291) = 54840525 K (user slice), 85% = 46614446 K (agent-work.slice)
grep -Fxq 'MemoryMax=54840525K' "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" || fail '--reserve-fixed-gib not applied to user slice'
grep -Fxq 'MemoryMax=46614446K' "$host/etc/systemd/user/agent-work.slice" || fail '--reserve-fixed-gib not scaled to agent-work.slice'
verify_slice_matches_verifier "$host/etc/systemd/user/agent-work.slice" $((60 * 1048576)) $((8 * 1048576)) 16 1 \
  --reserve-fixed-gib 6.5
verify_receipt_matches_verifier "$host" --reserve-fixed-gib 6.50

# Partial override: --memory-max-percent alone wins for MemoryMax while MemoryHigh stays on formula.
host=$(new_host override-partial 60 8 41)
out=$(policy "$host" --memory-max-percent 70 --apply)
grep -Fq '(override: --memory-max-percent)' <<<"$out" || fail 'partial MemoryMax override not labelled'
grep -Fq '(min(10% of MemoryMax, 8 GiB))' <<<"$out" || fail 'MemoryHigh did not stay on formula'
# 41 cores -> ceil(41 * 0.05) = 3 reserved -> 3800%
grep -Fxq 'CPUQuota=3800%' "$host/etc/systemd/user/agent-work.slice" || fail '41-core CPUQuota formula mismatch'
verify_slice_matches_verifier "$host/etc/systemd/user/agent-work.slice" $((60 * 1048576)) $((8 * 1048576)) 41 1 \
  --memory-max-percent 70

host=$(new_host override-res-pct 60 8 16)
out=$(policy "$host" --memory-reserve-percent 15 --apply)
grep -Fq '15% of RAM (override: --memory-reserve-percent)' <<<"$out" || fail '--memory-reserve-percent override not labelled'
# 60 GiB - 15% of 60 GiB = 62914560 - 9437184 = 53477376 K (user slice), 85% = 45455769 K (agent-work.slice)
grep -Fxq 'MemoryMax=53477376K' "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" || fail '--memory-reserve-percent not applied to user slice'
grep -Fxq 'MemoryMax=45455769K' "$host/etc/systemd/user/agent-work.slice" || fail '--memory-reserve-percent not scaled to agent-work.slice'
verify_slice_matches_verifier "$host/etc/systemd/user/agent-work.slice" $((60 * 1048576)) $((8 * 1048576)) 16 1 \
  --memory-reserve-percent 15

# A --memory-max-percent that leaves less than the reserve applies only with
# --allow-small-reserve, and the preview says so. 64 GiB desktop at 90%
# leaves 6.4 GiB, below the 17.3 GiB reserve: user MemoryMax = 60397977 K, agent-work = 51338280 K.
host=$(new_host small-reserve-allowed 64 8 16)
out=$(policy "$host" --memory-max-percent 90 --allow-small-reserve --apply)
grep -Fxq 'MemoryMax=60397977K' "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" || fail '--allow-small-reserve did not apply the user ceiling'
grep -Fxq 'MemoryMax=51338280K' "$host/etc/systemd/user/agent-work.slice" || fail '--allow-small-reserve did not scale the agent-work ceiling'
grep -Fq 'Outside the slice:  6.4 GiB (reserve overridden by --memory-max-percent; the reserve would be 17.3 GiB: 16 GiB desktop default + 2% of RAM; less than the reserve, accepted with --allow-small-reserve)' <<<"$out" ||
  fail "small reserve not labelled: $(grep 'Outside the slice' <<<"$out")"
verify_receipt_matches_verifier "$host" --memory-max-percent 90 --allow-small-reserve

# Optional --protect-desktop-uid creates user-<desktop-uid>.slice.d/50-desktop-protect.conf
# and --revert --apply restores the host byte-identically.
host=$(new_host desktop-protect 60 48 32)
before=$(snapshot "$host")
out=$(policy "$host" --protect-desktop-uid 1002 --apply)
grep -Fq 'Desktop protection: user-1002.slice (MemoryMin=4G, MemoryLow=8G, ManagedOOMPreference=omit, CPUWeight=200)' <<<"$out" ||
  fail 'desktop protection summary missing from output'
dp_conf="$host/etc/systemd/system/user-1002.slice.d/50-desktop-protect.conf"
for line in '[Slice]' 'MemoryMin=4G' 'MemoryLow=8G' 'ManagedOOMPreference=omit' 'CPUWeight=200'; do
  grep -Fxq "$line" "$dp_conf" || fail "desktop protect drop-in missing: $line"
done
# 48 GiB disk-only swap is capped at 1 GiB (1048576K) across user, agent-work, and orca_agents slices.
for swap_target in \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf"; do
  grep -Fxq 'MemorySwapMax=1048576K' "$swap_target" || fail "disk-only swap was not capped at 1 GiB in $swap_target"
done
# Validate systemd_oomd_available and resource_guardrail_problems pass on the oomd-present applied fixture,
# and fail on misplaced/unordered configs or missing ManagedOOM*/oomd.conf.d when oomd is present.
bash -c 'source "$1"; systemd_oomd_available "$2"' _ "$repo_dir/scripts/lib/common.sh" "$host" ||
  fail 'systemd_oomd_available returned false when systemd-oomd binary exists'
guardrail_out=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "$8" true' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf" \
  "$dp_conf")
[[ -z "$guardrail_out" ]] || fail "resource_guardrail_problems reported unexpected issues: $guardrail_out"
# Missing oomd.conf.d must fail when oomd_available=true.
missing_oomd_out=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "$8" true' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/nonexistent.conf" \
  "$dp_conf")
grep -Fq 'oomd config drop-in' <<<"$missing_oomd_out" ||
  fail "resource_guardrail_problems did not fail on missing oomd.conf.d when oomd_available=true: $missing_oomd_out"
# Misplaced PID-1 orca_agents.slice drop-in must be rejected.
bad_orca_out=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "$8"' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/system/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf" \
  "$dp_conf")
grep -Fq 'must live under /etc/systemd/user/orca_agents.slice.d/' <<<"$bad_orca_out" ||
  fail "resource_guardrail_problems did not reject system-level orca_agents.slice drop-in: $bad_orca_out"
# System-level user-<uid>.slice drop-in must be rejected if ManagedOOMMemoryPressure or ManagedOOMSwap is set.
bad_user_oom="$work/bad-user-oom.conf"
cp "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" "$bad_user_oom"
printf 'ManagedOOMMemoryPressure=kill\nManagedOOMMemoryPressureLimit=50%%\nManagedOOMSwap=kill\n' >>"$bad_user_oom"
bad_user_oom_out=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "$8"' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$bad_user_oom" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf" \
  "$dp_conf")
for expected in \
  'user slice drop-in must not set ManagedOOMMemoryPressure' \
  'user slice drop-in must not set ManagedOOMMemoryPressureLimit' \
  'user slice drop-in must not set ManagedOOMSwap'; do
  grep -Fq "$expected" <<<"$bad_user_oom_out" ||
    fail "resource_guardrail_problems did not reject user-slice oomd key ($expected): $bad_user_oom_out"
done
# User workload slices must still be rejected if ManagedOOM* is missing.
bad_work_oom_dir="$work/bad-work-oom/etc/systemd/user/agent-work.slice.d"
mkdir -p "$bad_work_oom_dir"
grep -Ev '^ManagedOOM' "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" >"$bad_work_oom_dir/50-agent-workstation.conf"
bad_work_oom_out=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "$8"' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$bad_work_oom_dir/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf" \
  "$dp_conf")
grep -Fq 'agent-work.slice drop-in lacks ManagedOOMMemoryPressure=kill' <<<"$bad_work_oom_out" ||
  fail "resource_guardrail_problems did not require ManagedOOMMemoryPressure on agent-work.slice.d: $bad_work_oom_out"
grep -Fq 'agent-work.slice drop-in lacks ManagedOOMSwap=kill' <<<"$bad_work_oom_out" ||
  fail "resource_guardrail_problems did not require ManagedOOMSwap on agent-work.slice.d: $bad_work_oom_out"
policy "$host" --revert --apply >/dev/null
assert_reverted "$host" "$before" 'desktop-protect revert'

# Refusing --protect-desktop-uid matching the agent UID.
host=$(new_host desktop-protect-same 60 16 16)
if output=$(policy "$host" --protect-desktop-uid 1001 --apply 2>&1); then
  fail 'expected --protect-desktop-uid matching agent UID to be refused'
fi
grep -Fq 'must not match the agent account UID' <<<"$output" || fail "same desktop UID printed: $output"

# Without oomd, the slice carries no ManagedOOM keys, no oomd.conf.d file is written,
# the preview says why, and resource_guardrail_problems passes when oomd_available=false
# (or omitted oomd_dropin) while failing if oomd_available=true.
host=$(new_host no-oomd 64)
rm "$host/usr/lib/systemd/systemd-oomd"
if bash -c 'source "$1"; systemd_oomd_available "$2"' _ "$repo_dir/scripts/lib/common.sh" "$host"; then
  fail 'systemd_oomd_available returned true when systemd-oomd binary is absent'
fi
no_oomd=$(policy "$host" --apply)
grep -Fq 'kernel OOM killer inside the slice only' <<<"$no_oomd" || fail 'missing oomd fallback note'
if grep -q '^ManagedOOM' "$host/etc/systemd/user/agent-work.slice"; then
  fail 'ManagedOOM keys written without oomd'
fi
if [[ -e "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf" ]]; then
  fail 'oomd.conf.d drop-in written without oomd'
fi
no_oomd_guardrail_explicit=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "" false' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf")
[[ -z "$no_oomd_guardrail_explicit" ]] ||
  fail "resource_guardrail_problems failed on oomd-absent fixture with oomd_available=false: $no_oomd_guardrail_explicit"
no_oomd_guardrail_empty=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "" true ""' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf")
[[ -z "$no_oomd_guardrail_empty" ]] ||
  fail "resource_guardrail_problems failed on oomd-absent fixture with empty oomd_dropin: $no_oomd_guardrail_empty"
no_oomd_forced_true=$(bash -c 'source "$1"; resource_guardrail_problems "$2" "$3" "$4" "$5" "$6" "$7" true "" true' _ \
  "$repo_dir/scripts/lib/common.sh" \
  "$host/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-work.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/orca_agents.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/session.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/user/agent-desktop.slice.d/50-agent-workstation.conf" \
  "$host/etc/systemd/oomd.conf.d/50-agent-workstation.conf")
for expected in \
  'agent-work.slice drop-in lacks ManagedOOMMemoryPressure=kill' \
  'orca_agents.slice drop-in lacks ManagedOOMMemoryPressure=kill' \
  'oomd config drop-in'; do
  grep -Fq "$expected" <<<"$no_oomd_forced_true" ||
    fail "resource_guardrail_problems with oomd_available=true did not flag missing oomd ($expected): $no_oomd_forced_true"
done

# 7. Refusal paths.
refuses() {
  local label=$1 pattern=$2 root output
  shift 2
  root=$(new_host "refuse-$label" "${REFUSE_GIB:-64}" "${REFUSE_SWAP:-8}" "${REFUSE_CORES:-16}")
  [[ -z ${REFUSE_SETUP:-} ]] || "$REFUSE_SETUP" "$root"
  if output=$(STUB_GRAPHICAL_TARGET="${REFUSE_DESKTOP:-1}" policy "$root" "$@" --apply 2>&1); then
    fail "expected refusal: $label"
  fi
  grep -Fq "$pattern" <<<"$output" || fail "refusal $label printed: $output"
  [[ ! -e "$root/var/lib/agent-workstation-kit" ]] || fail "refusal $label wrote a receipt"
}
REFUSE_GIB=8 refuses tiny-desktop 'below 2.0 GiB'
REFUSE_GIB=4 REFUSE_DESKTOP=0 refuses tiny-headless 'below 2.0 GiB'
refuses reserve-conflict 'Cannot combine --reserve-fixed-gib with --memory-reserve-percent' --reserve-fixed-gib 8 --memory-reserve-percent 10
refuses reserve-pct 'less than the reserve (6.4 GiB: 10% of RAM' --memory-max-percent 95 --memory-reserve-percent 10
# Override safety: the ceiling may not eat the formula reserve or the last 2 GiB.
refuses max-over-reserve 'A 90% ceiling leaves 6.4 GiB outside agent work, less than the reserve (17.3 GiB' --memory-max-percent 90
REFUSE_GIB=16 REFUSE_DESKTOP=0 refuses max-over-2gib 'A 95% ceiling leaves 0.8 GiB outside agent work' --memory-max-percent 95
refuses reserve-gib 'replaced by --reserve-fixed-gib' --memory-reserve-gib 8
refuses high-over-max 'must be greater than' --memory-high-percent 80 --memory-max-percent 80
refuses too-many-reserved-cores 'must be less than host CPU cores' --reserve-cores 16
STUB_SYSTEMD_VERSION=245 refuses old-systemd 'too old'
# shellcheck disable=SC2329 # invoked indirectly via REFUSE_SETUP
cgroup_v1() { rm "$1/sys/fs/cgroup/cgroup.controllers"; }
REFUSE_SETUP=cgroup_v1 refuses cgroup-v1 'cgroup v2'
# shellcheck disable=SC2329 # invoked indirectly via REFUSE_SETUP
no_cpu_controller() { printf 'cpuset io memory hugetlb pids rdma misc\n' >"$1/sys/fs/cgroup/cgroup.controllers"; }
REFUSE_SETUP=no_cpu_controller refuses no-cpu-controller 'cpu controller is not available'
STUB_DELEGATE='pids' refuses no-delegation 'does not delegate the memory controller'
STUB_DELEGATE='memory pids' refuses memory-only-delegation 'does not delegate the cpu controller'
# shellcheck disable=SC2329 # invoked indirectly via REFUSE_SETUP
fstab_tmp() { printf 'tmpfs /tmp tmpfs defaults 0 0\n' >>"$1/etc/fstab"; }
REFUSE_SETUP=fstab_tmp refuses fstab-tmp 'tmpfs from fstab' --tmp disk
refuses no-zram-generator 'systemd-zram-generator' --zram-percent 25
# shellcheck disable=SC2329 # invoked indirectly via REFUSE_SETUP
no_init() { rm -r "$1/run/systemd/system"; }
REFUSE_SETUP=no_init refuses no-systemd 'not the running init system'
host=$(new_host no-receipt 64)
if output=$(policy "$host" --revert --apply 2>&1); then
  fail 'expected revert without a receipt to be refused'
fi
grep -Fq 'nothing to revert' <<<"$output" || fail "revert without receipt printed: $output"
if output=$(STUB_STATE="$work" PATH="$stubs:$PATH" "$BASH" "$script" --agent agent-01 --apply 2>&1); then
  fail 'expected a non-root apply without a fixture root to be refused'
fi
grep -Fq 'requires root' <<<"$output" || fail "non-root apply printed: $output"

# Integer flags are checked as text before any arithmetic: an overflowing
# value, a negative, letters, a leading zero and an empty value are refused.
host=$(new_host bad-integers 64)
for flag in --cpu-weight --reserve-cores --memory-reserve-percent --memory-high-percent --memory-max-percent \
  --swap-max-percent --oomd-pressure-percent --swappiness --zram-percent --reserve-fixed-gib; do
  for bad in 18446744073709551666 -1 abc 08 ''; do
    pattern='must be a whole number'
    [[ "$flag" != --reserve-fixed-gib ]] || pattern='must be a positive number'
    [[ -n "$bad" ]] || pattern='needs a value'
    if output=$(policy "$host" "$flag" "$bad" --apply 2>&1); then
      fail "expected $flag '$bad' to be refused"
    fi
    grep -Fq -- "$flag $pattern" <<<"$output" || fail "$flag '$bad' printed: $output"
  done
done
[[ ! -e "$host/var/lib/agent-workstation-kit" ]] || fail 'a refused integer flag wrote a receipt'

# 8. oomd states static, alias and enabled-runtime count as enabled.
for state in static alias enabled-runtime; do
  host=$(new_host "oomd-$state" 64)
  output=$(STUB_OOMD_STATE=$state policy "$host")
  if grep -Fq 'systemctl enable systemd-oomd.service' <<<"$output"; then
    fail "oomd state $state was not treated as enabled"
  fi
done
}

group_faults() {
# 9. An interrupted apply never blocks revert, and revert restores the host.
interrupt() {
  local label=$1 command=$2 root before output
  root=$(new_host "interrupt-$label" 64)
  mkdir -p "$work/fail-$label"
  printf '#!/bin/sh\nexit 1\n' >"$work/fail-$label/$command"
  chmod 0755 "$work/fail-$label/$command"
  before=$(snapshot "$root")
  if output=$(EXTRA_STUBS="$work/fail-$label" policy "$root" --apply 2>&1); then
    fail "expected apply to stop when $command fails"
  fi
  grep -Fq 'Apply stopped part way' <<<"$output" || fail "interrupted apply printed: $output"
  policy "$root" --revert --apply >/dev/null || fail "revert after an interrupted $label apply failed"
  assert_reverted "$root" "$before" "revert after an interrupted $label apply"
}
# The mask step is recorded, then ln fails: the receipt lists a missing link.
interrupt mask ln
# lingering is recorded, then loginctl fails, after most files changed.
interrupt linger loginctl

# Fault injection: kill the apply (SIGKILL, so no trap runs) right after each
# change to the host in turn, before its completion is recorded. A new apply
# refuses the half-applied receipt, and revert restores the original bytes.
stop=1
while :; do
  root=$(new_host "stop-apply-$stop" 64)
  before=$(snapshot "$root")
  if AWK_RESOURCE_TEST_STOP_AFTER=$stop policy "$root" --apply >/dev/null 2>&1; then
    break
  fi
  ! grep -Fxq $'state\tcomplete' "$(receipt_of "$root")" || fail "a stop after change $stop left a complete receipt"
  if ((stop == 3)); then
    if output=$(policy "$root" --apply 2>&1); then
      fail 'expected an apply over a half-applied receipt to be refused'
    fi
    grep -Fq 'stopped part way' <<<"$output" || fail "apply over a half-applied receipt printed: $output"
  fi
  policy "$root" --revert --apply >/dev/null 2>&1 || fail "revert after a stop at change $stop failed"
  assert_reverted "$root" "$before" "revert after a stop at change $stop"
  [[ ! -f "$root.state/oomd-enabled" ]] || fail "revert after a stop at change $stop left systemd-oomd enabled"
  stop=$((stop + 1))
done
((stop > 13)) || fail "fault injection covered only $((stop - 1)) changes"

# A revert killed after a restore can be run again to finish. Sampled at the
# first, middle and last of the 14 restores to keep the run short.
for stop in 1 5 9 14; do
  root=$(new_host "stop-revert-$stop" 64)
  before=$(snapshot "$root")
  policy "$root" --apply >/dev/null
  if AWK_RESOURCE_TEST_STOP_AFTER=$stop policy "$root" --revert --apply >/dev/null 2>&1; then
    fail "revert was not stopped after restore $stop"
  fi
  policy "$root" --revert --apply >/dev/null 2>&1 || fail "revert after a revert stopped at restore $stop failed"
  assert_reverted "$root" "$before" "revert after a revert stopped at restore $stop"
done
}

group_locks_part1() {
# Persistent lock at /var/lib/agent-workstation-kit/resource-policy.lock:
# held for the whole apply or revert, refuses a second apply and a revert,
# and stays valid even after revert deletes the state folder.
hold_lock() {
  local target=$1 ready="$work/lock-ready" hold="$work/lock-hold" deadline=$((SECONDS + ${LOCK_WAIT_SECONDS:-120}))
  local holder_ppid=${group_self_pid:-$$}
  rm -f "$ready"
  : >"$hold"
  "$real_python3" -I -S -B -c 'import fcntl, os, sys, time
fd = os.open(sys.argv[1], os.O_CREAT | os.O_RDWR, 0o600)
ppid = int(sys.argv[3])
hold = sys.argv[4]
while True:
    if os.getppid() != ppid or not os.path.exists(hold):
        sys.exit(0)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        break
    except BlockingIOError:
        time.sleep(0.2)
open(sys.argv[2], "w").close()
while os.getppid() == ppid and os.path.exists(hold):
    time.sleep(0.2)' "$target" "$ready" "$holder_ppid" "$hold" & lock_pid=$!
  # release_lock and cleanup_group remove lock-hold; the holder also exits when its parent is gone.
  until [[ -e "$ready" ]]; do
    if ! kill -0 "$lock_pid" 2>/dev/null; then
      wait "$lock_pid" 2>/dev/null || true
      lock_pid=''
      fail 'the lock holder ended before it took the lock'
    fi
    if ((SECONDS >= deadline)); then
      stop_holder || true
      fail 'the lock holder did not take the lock in time'
    fi
    sleep 0.1
  done
}
release_lock() {
  stop_holder || fail 'the lock holder did not end'
}
host=$(new_host locked-apply 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
hold_lock "$host/var/lib/agent-workstation-kit/resource-policy.lock"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected an apply to be refused while lock is held'
fi
release_lock
grep -Fq 'holds the lock' <<<"$output" || fail "locked apply printed: $output"
[[ ! -e "$(receipt_of "$host")" ]] || fail 'a locked apply wrote a receipt'
host=$(new_host locked-revert 64)
policy "$host" --apply >/dev/null
hold_lock "$host/var/lib/agent-workstation-kit/resource-policy.lock"
before=$(snapshot "$host")
if output=$(policy "$host" --revert --apply 2>&1); then
  fail 'expected a revert to be refused while lock is held'
fi
release_lock
grep -Fq 'holds the lock' <<<"$output" || fail "locked revert printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'a locked revert changed the fixture host'

# Revert that deletes the state folder keeps the persistent lock valid while
# revert is still running and afterwards on the same inode.
host=$(new_host lock-survives-revert 64)
policy "$host" --apply >/dev/null
lock_path="$host/var/lib/agent-workstation-kit/resource-policy.lock"
lock_inode=$(file_inode "$lock_path")
mkdir -p "$work/lock-hook"
cat >"$work/lock-hook/sync" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "--" ] && [ "${2:-}" = "$LOCK_HOOK_PARENT" ] && [ ! -e "$LOCK_HOOK_STATE_DIR" ]; then
  [ -f "$LOCK_HOOK_FILE" ] || { echo "lock file missing after state_dir deletion" >&2; exit 1; }
  if output=$(TMPDIR="$LOCK_HOOK_TMP" STUB_STATE="$LOCK_HOOK_STUB_STATE" AWK_RESOURCE_TEST_ROOT="$LOCK_HOOK_ROOT" \
      PATH="$LOCK_HOOK_STUBS:$PATH" "$LOCK_HOOK_BASH" "$LOCK_HOOK_SCRIPT" --agent agent-01 --apply 2>&1); then
    echo "concurrent apply succeeded after revert deleted state_dir" >&2
    exit 1
  fi
  printf '%s\n' "$output" >"$LOCK_HOOK_MARKER"
fi
exit 0
EOF
chmod 0755 "$work/lock-hook/sync"
LOCK_HOOK_PARENT="$host/var/lib/agent-workstation-kit" \
  LOCK_HOOK_STATE_DIR="$host/var/lib/agent-workstation-kit/resource-policy" \
  LOCK_HOOK_FILE="$lock_path" \
  LOCK_HOOK_TMP="$work/tmp" \
  LOCK_HOOK_STUB_STATE="$host.state" \
  LOCK_HOOK_ROOT="$host" \
  LOCK_HOOK_STUBS="$stubs" \
  LOCK_HOOK_BASH="$BASH" \
  LOCK_HOOK_SCRIPT="$script" \
  LOCK_HOOK_MARKER="$work/lock-hook/checked" \
  EXTRA_STUBS="$work/lock-hook" policy "$host" --revert --apply >/dev/null
[[ -f "$work/lock-hook/checked" ]] || fail 'post-delete lock check hook never ran'
grep -Fq 'holds the lock' "$work/lock-hook/checked" ||
  fail "concurrent apply after state_dir deletion printed: $(cat "$work/lock-hook/checked")"
[[ ! -e "$host/var/lib/agent-workstation-kit/resource-policy" ]] || fail 'revert did not delete state_dir'
[[ -f "$lock_path" && $(file_inode "$lock_path") == "$lock_inode" ]] || fail 'revert replaced or removed the lock file inode'
[[ $(file_mode "$lock_path") == 600 ]] || fail 'lock file mode changed after revert'
policy "$host" --apply >/dev/null || fail 'fresh apply after revert failed'
[[ $(file_inode "$lock_path") == "$lock_inode" ]] || fail 'fresh apply replaced the persistent lock file inode'

# Durability: each newly created state folder and its parent are flushed via
# sync before the first destination policy file is written.
host=$(new_host durability 64 8 16)
mkdir -p "$work/sync-record"
cat >"$work/sync-record/sync" <<'EOF'
#!/bin/sh
phase=before_dest
if [ -e "$SYNC_HOST/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf" ] ||
   [ -e "$SYNC_HOST/etc/systemd/user/agent-work.slice" ] ||
   [ -L "$SYNC_HOST/etc/systemd/system/tmp.mount" ] ||
   ! grep -Fxq 'MemoryHigh=1K' "$SYNC_HOST/etc/systemd/system/user-1001.slice.d/50-agent-workstation.conf" ||
   ! grep -Fxq 'vm.swappiness = 30' "$SYNC_HOST/etc/sysctl.d/60-agent-workstation-swap.conf"; then
  phase=after_dest
fi
printf '%s %s\n' "$phase" "$*" >>"$SYNC_LOG"
exit 0
EOF
chmod 0755 "$work/sync-record/sync"
SYNC_HOST="$host" SYNC_LOG="$work/sync-record/log" EXTRA_STUBS="$work/sync-record" policy "$host" --apply >/dev/null
for pair in \
  "$host/var/lib/agent-workstation-kit $host/var/lib" \
  "$host/var/lib/agent-workstation-kit/resource-policy $host/var/lib/agent-workstation-kit" \
  "$host/var/lib/agent-workstation-kit/resource-policy/backups $host/var/lib/agent-workstation-kit/resource-policy" \
  "$host/var/lib/agent-workstation-kit/resource-policy/installed $host/var/lib/agent-workstation-kit/resource-policy"; do
  grep -Fxq "before_dest -- $pair" "$work/sync-record/log" ||
    fail "durability sync missing before first destination change: $pair (log: $(cat "$work/sync-record/log"))"
done

# A symbolic link in the state path (parent, lock file, or receipt) is refused.
host=$(new_host state-link 64)
mkdir -p "$work/state-elsewhere"
ln -s "$work/state-elsewhere" "$host/var/lib/agent-workstation-kit"
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected a symlinked state directory to be refused'
fi
grep -Fq '/var/lib/agent-workstation-kit is a symbolic link' <<<"$output" || fail "symlinked state printed: $output"
[[ -z "$(ls -A "$work/state-elsewhere")" ]] || fail 'apply wrote through a symlinked state directory'
host=$(new_host lock-link 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
printf 'keep-me\n' >"$work/state-elsewhere/lock-target"
chmod 0644 "$work/state-elsewhere/lock-target"
ln -s "$work/state-elsewhere/lock-target" "$host/var/lib/agent-workstation-kit/resource-policy.lock"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected a symlinked lock file to be refused'
fi
grep -Fq 'resource-policy.lock is a symbolic link' <<<"$output" || fail "symlinked lock printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused symlinked lock changed the host'
[[ "$(cat "$work/state-elsewhere/lock-target")" == 'keep-me' && $(file_mode "$work/state-elsewhere/lock-target") == 644 ]] ||
  fail 'refused symlinked lock touched its target'

# Trusted lock path: wrong owner on parent, group-writable parent, lock owned
# by another user, and post-open fd 9 check are all refused without changes.
host=$(new_host lock-parent-owner 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
before=$(snapshot "$host")
if output=$(STUB_NONROOT_PATH="$host/var/lib/agent-workstation-kit" policy "$host" --apply 2>&1); then
  fail 'expected wrong owner on /var/lib/agent-workstation-kit to be refused'
fi
grep -Fq '/var/lib/agent-workstation-kit is owned by UID 1001, not root' <<<"$output" || fail "parent owner printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused parent owner changed the host'

host=$(new_host lock-varlib-owner 64)
before=$(snapshot "$host")
if output=$(STUB_NONROOT_PATH="$host/var/lib" policy "$host" --apply 2>&1); then
  fail 'expected wrong owner on /var/lib to be refused'
fi
grep -Fq '/var/lib is owned by UID 1001, not root' <<<"$output" || fail "var/lib owner printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused var/lib owner changed the host'

host=$(new_host lock-parent-group-writable 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
chmod 0775 "$host/var/lib/agent-workstation-kit"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected group-writable /var/lib/agent-workstation-kit to be refused'
fi
grep -Fq '/var/lib/agent-workstation-kit is group- or world-writable' <<<"$output" || fail "group-writable parent printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused group-writable parent changed the host'

host=$(new_host lock-varlib-group-writable 64)
chmod 0775 "$host/var/lib"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected group-writable /var/lib to be refused'
fi
grep -Fq '/var/lib is group- or world-writable' <<<"$output" || fail "group-writable var/lib printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused group-writable var/lib changed the host'

host=$(new_host lock-wrong-owner 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
: >"$host/var/lib/agent-workstation-kit/resource-policy.lock"
chmod 0644 "$host/var/lib/agent-workstation-kit/resource-policy.lock"
before=$(snapshot "$host")
if output=$(STUB_NONROOT_PATH="$host/var/lib/agent-workstation-kit/resource-policy.lock" policy "$host" --apply 2>&1); then
  fail 'expected lock file owned by another user to be refused'
fi
grep -Fq 'resource-policy.lock is owned by UID 1001, not root' <<<"$output" || fail "lock owner printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused lock owner changed the host'

# An existing lock keeps its mode; a hard-linked lock is refused unchanged.
host=$(new_host lock-existing-mode 64)
mkdir -p "$host/var/lib/agent-workstation-kit"
: >"$host/var/lib/agent-workstation-kit/resource-policy.lock"
chmod 0644 "$host/var/lib/agent-workstation-kit/resource-policy.lock"
policy "$host" --apply >/dev/null || fail 'apply with an existing root lock failed'
[[ $(file_mode "$host/var/lib/agent-workstation-kit/resource-policy.lock") == 644 ]] ||
  fail "apply changed the mode of an existing lock: $(file_mode "$host/var/lib/agent-workstation-kit/resource-policy.lock")"

host=$(new_host lock-hard-link 64)
mkdir -p "$host/var/lib/agent-workstation-kit" "$work/lock-link-elsewhere"
: >"$host/var/lib/agent-workstation-kit/resource-policy.lock"
chmod 0644 "$host/var/lib/agent-workstation-kit/resource-policy.lock"
ln "$host/var/lib/agent-workstation-kit/resource-policy.lock" "$work/lock-link-elsewhere/other-name"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected a hard-linked lock file to be refused'
fi
grep -Fq 'resource-policy.lock has 2 hard links' <<<"$output" || fail "hard-linked lock printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'refused hard-linked lock changed the host'
[[ $(file_mode "$work/lock-link-elsewhere/other-name") == 644 ]] || fail 'refused hard-linked lock changed the other name'

host=$(new_host lock-fd9-owner 64)
if output=$(STUB_FD9_OWNER=1001 policy "$host" --apply 2>&1); then
  fail 'expected non-root open lock descriptor to be refused'
fi
grep -Fq 'Lock descriptor is owned by UID 1001, not root' <<<"$output" || fail "fd9 owner printed: $output"
[[ ! -e "$(receipt_of "$host")" ]] || fail 'refused fd9 owner wrote a receipt'

host=$(new_host receipt-link 64)
policy "$host" --apply >/dev/null
receipt=$(receipt_of "$host")
mv "$receipt" "$work/receipt-elsewhere.tsv"
ln -s "$work/receipt-elsewhere.tsv" "$receipt"
before=$(snapshot "$host")
if output=$(policy "$host" --revert --apply 2>&1); then
  fail 'expected a symlinked receipt to be refused'
fi
grep -Fq 'receipt.tsv is a symbolic link' <<<"$output" || fail "symlinked receipt printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'a refused revert through a symlinked receipt changed the host'
}

group_core_part2() {
# 10. Agent processes outside agent-work.slice are found; others are not.
# make_proc DIR PID UID COMM CGROUP [ARGV...]
make_proc() {
  local dir="$1/$2" uid=$3 comm=$4 cgroup=$5
  shift 5
  mkdir -p "$dir"
  printf 'Name:\t%s\nUid:\t%s\t%s\t%s\t%s\n' "$comm" "$uid" "$uid" "$uid" "$uid" >"$dir/status"
  printf '%s\n' "$comm" >"$dir/comm"
  printf '0::%s\n' "$cgroup" >"$dir/cgroup"
  printf '%s\0' "${@:-$comm}" >"$dir/cmdline"
}
manager=/user.slice/user-1001.slice/user@1001.service
proc="$work/proc-pass"
make_proc "$proc" 101 1001 claude "$manager/agent.slice/agent-work.slice/run-r1.scope"
make_proc "$proc" 102 1001 zsh "$manager/agent.slice/agent-work.slice/run-r2.scope"
make_proc "$proc" 103 1001 nautilus "$manager/app.slice/app-nautilus.scope"
make_proc "$proc" 104 1000 claude /user.slice/user-1000.slice/session-2.scope
# Path is resolved from this test at runtime.
# shellcheck disable=SC1091
source "$repo_dir/scripts/lib/common.sh"
[[ -z "$(agent_processes_outside_slice "$proc" 1001)" ]] || fail 'placement check failed a correctly placed host'
cp -R "$proc" "$work/proc-fail"
proc="$work/proc-fail"
make_proc "$proc" 201 1001 node "$manager/app.slice/app-term.scope" node /opt/tools/codex exec
make_proc "$proc" 202 1001 zsh "$manager/orca_ptys_orcad_123.slice/pty-1.scope"
make_proc "$proc" 203 1001 grok "$manager/app.slice/app-term.scope"
outside=$(agent_processes_outside_slice "$proc" 1001)
for pid in 201 202 203; do
  grep -q "^$pid " <<<"$outside" || fail "placement check missed PID $pid"
done
[[ $(wc -l <<<"$outside") -eq 3 ]] || fail "placement check flagged too much: $outside"
# The phase verifier uses the same predicate and fails closed.
"$real_python3" -I -S -B - "$repo_dir" "$work/proc-pass" "$work/proc-fail" <<'EOF' || fail 'phase verifier placement check'
import sys
from pathlib import Path
sys.path.insert(0, sys.argv[1] + "/scripts/lib")
from phase_verification import agent_processes_outside_slice
root = Path(sys.argv[1])
assert agent_processes_outside_slice(root, 1001, sys.argv[2]) == []
assert len(agent_processes_outside_slice(root, 1001, sys.argv[3])) == 3
EOF

# The host audit (validate-host.sh) checks both slices through
# resource_slice_problems: an applied host passes, and each unsafe value fails.
applied="$work/matrix-desktop-16/etc/systemd/user"
[[ -z "$(resource_slice_problems "$applied/agent-work.slice" "$applied/agent.slice.d/50-agent-workstation-kit.conf" agent-01)" ]] ||
  fail "an applied host has slice problems: $(resource_slice_problems "$applied/agent-work.slice" "$applied/agent.slice.d/50-agent-workstation-kit.conf" agent-01)"
slice_problem() {
  local label=$1 pattern=$2 edit=$3 target=${4:-work} dir="$work/audit-$1"
  mkdir -p "$dir/agent.slice.d"
  cp "$applied/agent-work.slice" "$dir/"
  cp "$applied/agent.slice.d/50-agent-workstation-kit.conf" "$dir/agent.slice.d/"
  if [[ "$target" == work ]]; then
    sed "$edit" "$applied/agent-work.slice" >"$dir/agent-work.slice"
  else
    sed "$edit" "$applied/agent.slice.d/50-agent-workstation-kit.conf" >"$dir/agent.slice.d/50-agent-workstation-kit.conf"
  fi
  grep -Fq "$pattern" <<<"$(resource_slice_problems "$dir/agent-work.slice" "$dir/agent.slice.d/50-agent-workstation-kit.conf" agent-01)" ||
    fail "audit $label did not report: $pattern"
}
slice_problem max-below-2gib 'MemoryMax is missing or below 2 GiB' 's/^MemoryMax=.*/MemoryMax=1048576K/'
slice_problem high-equals-max 'MemoryHigh is missing or not below MemoryMax' 's/^MemoryHigh=.*/MemoryHigh=8053064K/'
slice_problem quota-below-100 'CPUQuota is missing or below 100%' 's/^CPUQuota=.*/CPUQuota=50%/'
slice_problem quota-overflow 'CPUQuota is missing or below 100%' 's/^CPUQuota=.*/CPUQuota=18446744073709551666%/'
slice_problem no-swap-max 'MemorySwapMax is missing' '/^MemorySwapMax=/d'
slice_problem weight-on-work 'sets CPUWeight, which belongs on agent.slice' 's/^ManagedOOMMemoryPressure=kill$/CPUWeight=50/'
slice_problem no-parent-weight 'agent.slice drop-in CPUWeight is missing' '/^CPUWeight=/d' parent
mkdir -p "$work/audit-parent-cu/agent.slice.d"
printf '[Unit]\nConditionUser=agent-01\n\n[Slice]\nCPUWeight=50\n' >"$work/audit-parent-cu/agent.slice.d/50-agent-workstation-kit.conf"
grep -Fq 'agent.slice drop-in sets ConditionUser' \
  <<<"$(resource_slice_problems "$applied/agent-work.slice" "$work/audit-parent-cu/agent.slice.d/50-agent-workstation-kit.conf" agent-01)" ||
  fail 'audit did not report ConditionUser on agent.slice drop-in'
mkdir -p "$work/audit-link-dir"
ln -s "$applied/agent.slice.d" "$work/audit-link-dir/agent.slice.d"
grep -Fq 'agent.slice drop-in is missing or is a symbolic link' \
  <<<"$(resource_slice_problems "$applied/agent-work.slice" "$work/audit-link-dir/agent.slice.d/50-agent-workstation-kit.conf" agent-01)" ||
  fail 'audit did not report symlinked agent.slice.d'

# 11. The terminal wrapper runs the shell directly when the policy is absent,
# and falls back to the plain shell with a warning when the scope fails.
wrap_dir="$work/wrapper"
mkdir -p "$wrap_dir/bin"
printf 'x\n' >"$wrap_dir/agent-work.slice"
printf '0::/user.slice/user-1001.slice/user@1001.service/app.slice/x.scope\n' >"$wrap_dir/cgroup"
[[ $(AGENT_WORK_SLICE_FILE="$wrap_dir/absent" SHELL=/bin/echo "$repo_dir/scripts/agent-work-shell" hello) == '-l hello' ]] ||
  fail 'agent-work-shell did not exec the shell without the policy'
printf '#!/bin/sh\nexit 1\n' >"$wrap_dir/bin/systemd-run"
chmod +x "$wrap_dir/bin/systemd-run"
out=$(PATH="$wrap_dir/bin:$PATH" AGENT_WORK_SLICE_FILE="$wrap_dir/agent-work.slice" AGENT_WORK_CGROUP_FILE="$wrap_dir/cgroup" \
  SHELL=/bin/echo "$repo_dir/scripts/agent-work-shell" hello 2>"$wrap_dir/err") || fail 'agent-work-shell failed when the scope failed'
[[ "$out" == '-l hello' ]] || fail "agent-work-shell did not fall back to the shell: $out"
grep -Fq 'runs outside the memory ceiling' "$wrap_dir/err" || fail 'agent-work-shell gave no warning on fallback'
# With a working systemd-run, the wrapper launches the shell inside the scope.
# shellcheck disable=SC2016 # the stub's own $1 and $@, not this script'
printf '#!/bin/sh\nwhile [ "$1" != "--" ]; do shift; done; shift; exec "$@"\n' >"$wrap_dir/bin/systemd-run"
out=$(PATH="$wrap_dir/bin:$PATH" AGENT_WORK_SLICE_FILE="$wrap_dir/agent-work.slice" AGENT_WORK_CGROUP_FILE="$wrap_dir/cgroup" \
  SHELL=/bin/echo "$repo_dir/scripts/agent-work-shell" hello 2>"$wrap_dir/err") || fail 'agent-work-shell failed with a working scope'
[[ "$out" == '-l hello' && ! -s "$wrap_dir/err" ]] || fail "agent-work-shell did not run in the scope: $out"

# 12. Explicit --swap-max-percent above 1 GiB on disk-only swap emits a warning.
host=$(new_host swap-override-warn 64 16 16)
swap_warn_out=$(policy "$host" --swap-max-percent 10 --apply 2>&1)
grep -Fq 'above the 1 GiB disk-only swap guardrail' <<<"$swap_warn_out" ||
  fail "expected disk-only swap > 1 GiB warning, got: $swap_warn_out"

# 13. A user service drop-in is opt-in and leaves the existing slice intact.
service_dir="$work/service fixture"
mkdir -p "$service_dir/bin"
cp "$stubs/uname" "$service_dir/bin/"
cat >"$service_dir/bin/id" <<'EOF'
#!/bin/sh
[ "$*" = '-un' ] && echo agent-01
EOF
cat >"$service_dir/bin/systemctl" <<'EOF'
#!/bin/sh
case "$*" in
  '--user show --property=Id,LoadState -- terminal-worker.service')
    printf 'Id=terminal-worker.service\nLoadState=%s\n' "${SERVICE_LOAD_STATE:-loaded}" ;;
  '--user cat -- agent-work.slice') printf 'ConditionUser=%s\n' "${SLICE_USER:-agent-01}" ;;
  '--user daemon-reload') printf 'reload\n' >>"$RELOAD_LOG"; exit "${RELOAD_STATUS:-0}" ;;
  '--user show --property=LoadState,DropInPaths,Slice -- terminal-worker.service')
    dropin="${XDG_CONFIG_HOME%/}/systemd/user/terminal-worker.service.d/50-agent-workstation-kit.conf"
    printf 'LoadState=loaded\nDropInPaths="%s"\nSlice=%s\n' "${LOADED_DROPIN-$dropin}" "${LOADED_SLICE:-agent-work.slice}" ;;
  '--user cat -- terminal-worker.service')
    dropin="${XDG_CONFIG_HOME%/}/systemd/user/terminal-worker.service.d/50-agent-workstation-kit.conf"
    printf '# %s\n[Service]\nSlice=agent-work.slice\n' "${CAT_DROPIN:-$dropin}" ;;
  '--user -M agent-01@ show --property=LoadState,DropInPaths,Slice,ActiveState,ControlGroup -- terminal-worker.service')
    printf '%s\n' "${SERVICE_AUDIT_STATE:?}" ;;
  *) exit 1 ;;
esac
EOF
chmod +x "$service_dir/bin/id" "$service_dir/bin/systemctl"

service=terminal-worker.service
dropin="$service_dir/config/systemd/user/$service.d/50-agent-workstation-kit.conf"
configure_service() {
  PATH="$service_dir/bin:$PATH" XDG_CONFIG_HOME="$service_dir/config/" RELOAD_LOG="$service_dir/reloads" \
    "$repo_dir/scripts/configure-agent-work-service-linux.sh" "$@"
}

out=$(configure_service "$service") || fail 'service preview failed'
grep -Fxq "Create $dropin" <<<"$out" || fail 'service preview omitted the drop-in path'
grep -Fxq 'Slice=agent-work.slice' <<<"$out" || fail 'service preview omitted its slice setting'
[[ ! -e "$service_dir/config" && ! -e "$service_dir/reloads" ]] || fail 'service preview made changes'
if configure_service '../terminal-worker.service' >/dev/null 2>&1; then fail 'service preview accepted a path'; fi
if SERVICE_LOAD_STATE=not-found configure_service "$service" >/dev/null 2>&1; then fail 'service preview accepted a missing unit'; fi
if SLICE_USER=agent-02 configure_service "$service" >/dev/null 2>&1; then fail 'service preview accepted a policy for a different account'; fi

if RELOAD_STATUS=1 configure_service "$service" --apply >/dev/null 2>&1; then fail 'service apply ignored a failed reload'; fi
cmp -s "$dropin" <(printf '[Service]\nSlice=agent-work.slice\n') || fail 'service apply wrote the wrong drop-in'
out=$(configure_service "$service" --apply) || fail 'service apply could not retry the reload'
grep -Fxq "Keep $dropin" <<<"$out" || fail 'repeat service apply did not keep the installed file'
[[ $(cat "$service_dir/reloads") == $'reload\nreload' ]] || fail 'service apply did not reload the user manager'
if out=$(LOADED_DROPIN='' configure_service "$service" --apply 2>&1); then fail 'service apply accepted a missing loaded drop-in'; fi
grep -Fq 'has not loaded the kit placement drop-in' <<<"$out" || fail 'service apply did not explain the missing drop-in'
if out=$(LOADED_SLICE=app.slice configure_service "$service" --apply 2>&1); then fail 'service apply accepted a slice override'; fi
grep -Fq 'does not have Slice=agent-work.slice' <<<"$out" || fail 'service apply did not explain the slice override'
if out=$(CAT_DROPIN=/etc/systemd/user/terminal-worker.service.d/50-agent-workstation-kit.conf configure_service "$service" --apply 2>&1); then
  fail 'service apply accepted a drop-in in a different config directory'
fi
grep -Fq 'loading the drop-in from a different path' <<<"$out" || fail 'service apply did not explain the path mismatch'
printf 'operator configuration\n' >"$dropin"
if configure_service "$service" --apply >/dev/null 2>&1; then fail 'service apply accepted conflicting configuration'; fi
grep -Fxq 'operator configuration' "$dropin" || fail 'service apply replaced existing configuration'
mv "$dropin" "$service_dir/operator.conf"
ln -s "$service_dir/operator.conf" "$dropin"
if configure_service "$service" --apply >/dev/null 2>&1; then fail 'service apply accepted a symlinked drop-in'; fi

service_audit() {
  PATH="$service_dir/bin:$PATH" SERVICE_AUDIT_STATE=$1 agent_work_service_problem agent-01 1001 "$service"
}
applied_state="LoadState=loaded
DropInPaths=\"$dropin\" /etc/systemd/user/terminal-worker.service.d/90-local.conf
Slice=agent-work.slice
ActiveState=active
ControlGroup=$manager/agent.slice/agent-work.slice/$service"
[[ -z $(service_audit "$applied_state") ]] || fail 'service audit rejected a correctly placed service'
grep -Fq 'has not loaded the kit placement drop-in' \
  <<<"$(service_audit "${applied_state/\"$dropin\" /}")" || fail 'service audit accepted a missing drop-in'
grep -Fq 'does not have Slice=agent-work.slice' \
  <<<"$(service_audit "${applied_state/Slice=agent-work.slice/Slice=app.slice}")" || fail 'service audit accepted an overridden slice'
grep -Fq 'has no live cgroup under agent-work.slice' \
  <<<"$(service_audit "${applied_state/ActiveState=active/ActiveState=inactive}")" || fail 'service audit accepted an inactive service'
grep -Fq 'has no live cgroup under agent-work.slice' \
  <<<"$(service_audit "${applied_state/agent.slice\/agent-work.slice/app.slice}")" || fail 'service audit accepted a service running in its old slice'
grep -Fq 'cannot inspect' <<<"$(service_audit '')" || fail 'service audit accepted an unavailable manager'
}

group_locks_part2() {
# 14. A11: a preview changes nothing; the undo leaves a setting that changed
# since the apply and keeps files in the state folder that the kit did not
# write; no apply deletes a file with the temporary name. Every command that
# changes the machine is a stand-in, and every path written is inside $work:
# the real host paths that the script writes are compared before and after.

host=$(new_host preview-only 64)
[[ "$host" == "$work"/* ]] || fail "fixture host $host is outside the test folder"
before=$(snapshot "$host")
policy "$host" >/dev/null || fail 'the preview failed'
[[ "$(snapshot "$host")" == "$before" ]] || fail 'the preview changed the fixture host'

host=$(new_host undo-changed 64)
[[ "$host" == "$work"/* ]] || fail "fixture host $host is outside the test folder"
policy "$host" --apply >/dev/null
[[ "$(cat "$host/proc/sys/vm/swappiness")" != 60 ]] || fail 'the apply did not change vm.swappiness'
[[ -f "$host.state/oomd-enabled" ]] || fail 'the apply did not turn on systemd-oomd'
printf '33\n' >"$host/proc/sys/vm/swappiness"
printf 'notes of a person\n' >"$host/var/lib/agent-workstation-kit/resource-policy/notes.txt"
before=$(snapshot "$host")
preview=$(STUB_OOMD_STATE=masked policy "$host" --revert)
[[ "$(snapshot "$host")" == "$before" ]] || fail 'the preview of the undo changed the fixture host'
grep -Fq 'leave vm.swappiness as it is: it changed since the apply' <<<"$preview" ||
  fail "the preview of the undo does not say that it leaves vm.swappiness: $preview"
grep -Fq 'leave systemd-oomd.service as it is: it changed since the apply' <<<"$preview" ||
  fail "the preview of the undo does not say that it leaves systemd-oomd: $preview"
: >"$host.state/systemctl.log"
STUB_OOMD_STATE=masked policy "$host" --revert --apply >"$work/undo-changed.out" 2>&1 ||
  fail "the undo failed: $(cat "$work/undo-changed.out")"
[[ "$(cat "$host/proc/sys/vm/swappiness")" == 33 ]] || fail 'the undo replaced a vm.swappiness that a person chose'
if grep -Fq 'disable systemd-oomd.service' "$host.state/systemctl.log" || \
   grep -Fq 'disable --now systemd-oomd.service' "$host.state/systemctl.log"; then
  fail 'the undo turned off systemd-oomd after a person changed it'
fi
[[ ! -e "$host/var/lib/systemd/linger/agent-01" ]] || fail 'the undo kept the linger that only the apply set'
[[ -f "$host/var/lib/agent-workstation-kit/resource-policy/notes.txt" ]] ||
  fail 'the undo deleted a file in the state folder that the kit did not write'
[[ ! -e "$(receipt_of "$host")" ]] || fail 'the undo kept its receipt'
[[ -z "$(ls -A "$host/var/lib/agent-workstation-kit/resource-policy/backups" 2>/dev/null)" ]] ||
  fail 'the undo kept its copies'
grep -Fq 'files that the kit did not write' "$work/undo-changed.out" ||
  fail "the undo did not say which folder stays: $(cat "$work/undo-changed.out")"

host=$(new_host tmp-name 64)
printf 'draft of a person\n' >"$host/etc/sysctl.d/60-agent-workstation-swap.conf.agent-workstation-tmp"
before=$(snapshot "$host")
if output=$(policy "$host" --apply 2>&1); then
  fail 'expected the apply to stop at a file with the temporary name'
fi
grep -Fq 'Nothing was changed' <<<"$output" || fail "the stop at a file with the temporary name printed: $output"
[[ "$(snapshot "$host")" == "$before" ]] || fail 'an apply that stopped at a file with the temporary name changed the fixture host'

# In its own state folder only the script writes, so the temporary file of a
# run that was cut off is replaced there.
host=$(new_host state-tmp 64)
mkdir -p "$host/var/lib/agent-workstation-kit/resource-policy"
printf 'cut-off run\n' >"$(receipt_of "$host").agent-workstation-tmp"
policy "$host" --apply >/dev/null 2>&1 || fail 'the apply stopped at a temporary file in its own state folder'
[[ ! -e "$(receipt_of "$host").agent-workstation-tmp" ]] || fail 'the apply kept the temporary file of a cut-off run'
grep -Fxq $'state\tcomplete' "$(receipt_of "$host")" || fail 'the apply after a cut-off run did not complete its receipt'

# Point 6: enable and start for systemd-oomd are two independent steps, each
# with its own recovery path.
# 14a. Interrupted apply where systemctl enable succeeded and systemctl start
# failed: revert must still disable systemd-oomd instead of skipping undo.
host=$(new_host oomd-interrupted-start 64)
fail_start_stubs="$work/fail-start-stubs"
mkdir -p "$fail_start_stubs"
cat >"$fail_start_stubs/systemctl" <<EOF
#!/bin/sh
if [ "\$*" = "start systemd-oomd.service" ]; then
  exit 1
fi
exec "$stubs/systemctl" "\$@"
EOF
chmod 0755 "$fail_start_stubs/systemctl"
if EXTRA_STUBS="$fail_start_stubs" policy "$host" --apply >/dev/null 2>&1; then
  fail 'apply succeeded despite failing systemctl start systemd-oomd.service'
fi
[[ -f "$host.state/oomd-enabled" && ! -f "$host.state/oomd-active" ]] || \
  fail 'interrupted apply did not leave oomd enabled and inactive'
: >"$host.state/systemctl.log"
policy "$host" --revert --apply >/dev/null
[[ ! -f "$host.state/oomd-enabled" && ! -f "$host.state/oomd-active" ]] || \
  fail 'revert after interrupted start left systemd-oomd enabled'
grep -Fxq 'disable systemd-oomd.service' "$host.state/systemctl.log" || \
  fail 'revert after interrupted start did not disable systemd-oomd'

# 14b. Someone stops systemd-oomd after apply (still enabled, now inactive):
# undo skips the start step (leaves it stopped) and disables the enable step.
host=$(new_host oomd-stopped-after 64)
policy "$host" --apply >/dev/null
[[ -f "$host.state/oomd-enabled" && -f "$host.state/oomd-active" ]] || fail 'apply did not enable and start systemd-oomd'
rm -f "$host.state/oomd-active"
: >"$host.state/systemctl.log"
policy "$host" --revert --apply >/dev/null
if grep -Fq 'stop systemd-oomd.service' "$host.state/systemctl.log"; then
  fail 'undo ran systemctl stop on an already-stopped systemd-oomd'
fi
grep -Fxq 'disable systemd-oomd.service' "$host.state/systemctl.log" || \
  fail 'undo did not disable systemd-oomd when enable state was unchanged'

# 14c. systemd-oomd was already running (active) before apply, but not enabled:
# apply enables it without restarting, and undo disables it without stopping it.
host=$(new_host oomd-running-before 64)
touch "$host.state/oomd-active"
: >"$host.state/systemctl.log"
policy "$host" --apply >/dev/null
grep -Fxq 'enable systemd-oomd.service' "$host.state/systemctl.log" || fail 'apply did not use enable for already-running oomd'
[[ -f "$host.state/oomd-enabled" && -f "$host.state/oomd-active" ]] || fail 'oomd should be enabled and active after apply'
: >"$host.state/systemctl.log"
policy "$host" --revert --apply >/dev/null
grep -Fxq 'disable systemd-oomd.service' "$host.state/systemctl.log" || fail 'undo did not disable without --now for pre-running oomd'
if grep -Fq 'disable --now systemd-oomd.service' "$host.state/systemctl.log" || grep -Fq 'stop systemd-oomd.service' "$host.state/systemctl.log"; then
  fail 'undo stopped a systemd-oomd that was already running before apply'
fi
[[ ! -f "$host.state/oomd-enabled" && -f "$host.state/oomd-active" ]] || fail 'undo did not leave pre-running oomd running'

# 14d. systemd-oomd was already enabled before apply, but stopped:
# apply starts it, and undo stops it without disabling it.
host=$(new_host oomd-enabled-before 64)
touch "$host.state/oomd-enabled"
: >"$host.state/systemctl.log"
policy "$host" --apply >/dev/null
grep -Fxq 'start systemd-oomd.service' "$host.state/systemctl.log" || fail 'apply did not start already-enabled oomd'
[[ -f "$host.state/oomd-enabled" && -f "$host.state/oomd-active" ]] || fail 'oomd should be enabled and active after apply'
: >"$host.state/systemctl.log"
policy "$host" --revert --apply >/dev/null
grep -Fxq 'stop systemd-oomd.service' "$host.state/systemctl.log" || fail 'undo did not stop without disabling for pre-enabled oomd'
if grep -Fq 'disable' "$host.state/systemctl.log"; then
  fail 'undo disabled a systemd-oomd that was already enabled before apply'
fi
[[ -f "$host.state/oomd-enabled" && ! -f "$host.state/oomd-active" ]] || fail 'undo did not restore pre-enabled stopped state'

# Point 7d: revert detects mode-only changes AND edits made after preflight
# directly before each file removal or restore.
host=$(new_host undo-mode-change 64)
policy "$host" --apply >/dev/null
chmod 0600 "$host/etc/systemd/user/agent-work.slice"
if out=$(policy "$host" --revert --apply 2>&1); then
  fail 'revert did not refuse a mode-only change on a managed file'
fi
grep -Fq 'identity or permissions changed after apply' <<<"$out" || \
  fail "unexpected output on mode-only change: $out"
[[ "$(file_mode "$host/etc/systemd/user/agent-work.slice")" == 600 ]] || \
  fail 'revert overwrote a file with a mode-only change'

# Edit made AFTER preflight passes (during an earlier revert step's loginctl call)
# must stop revert right before modifying the edited file.
host=$(new_host undo-mid-edit 64)
policy "$host" --apply >/dev/null
mid_edit_stubs="$work/mid-edit-stubs"
mkdir -p "$mid_edit_stubs"
cat >"$mid_edit_stubs/loginctl" <<EOF
#!/bin/sh
if [ "\$1" = "disable-linger" ]; then
  printf '# edited during revert\n' >>"$host/etc/systemd/user/agent-work.slice"
fi
exec "$stubs/loginctl" "\$@"
EOF
chmod 0755 "$mid_edit_stubs/loginctl"
if out=$(EXTRA_STUBS="$mid_edit_stubs" policy "$host" --revert --apply 2>&1); then
  fail 'revert did not stop when a managed file was edited after preflight'
fi
grep -Fq 'edited during revert' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'revert discarded an edit made after preflight'

# Final point 7: undo removes only the inode that the Kit published. If a user
# creates a file with the exact same bytes and mode 0644 right before link(2)
# fails (or replaces a created file with a different inode of identical bytes),
# undo must leave the user's file alone.
host=$(new_host undo-same-bytes-race 64)
same_bytes_stubs="$work/same-bytes-stubs"
mkdir -p "$same_bytes_stubs"
cat >"$same_bytes_stubs/python3" <<EOF
#!/bin/sh
if [ "\${1:-}" = "-c" ] && printf '%s' "\${2:-}" | grep -Fq 'os.link('; then
  if [ "\${4:-}" = "$host/etc/systemd/user/agent-work.slice" ] && [ ! -e "\$4" ]; then
    cp -- "\$3" "\$4"
    chmod 0644 "\$4"
  fi
fi
exec "$real_python3" -I -S -B "\$@"
EOF
chmod 0755 "$same_bytes_stubs/python3"
if EXTRA_STUBS="$same_bytes_stubs" policy "$host" --apply >/dev/null 2>&1; then
  fail 'apply succeeded despite user file appearing before link(2)'
fi
user_slice="$host/etc/systemd/user/agent-work.slice"
[[ -f "$user_slice" ]] || fail 'test setup did not plant user slice file'
user_slice_inode=$(file_inode "$user_slice")
if policy "$host" --revert --apply >/dev/null 2>&1; then
  fail 'revert accepted a user file with identical bytes that apply never published'
fi
[[ -f "$user_slice" && "$(file_inode "$user_slice")" == "$user_slice_inode" ]] || \
  fail 'revert deleted a user file with the same bytes as an unpublished step'

# KTR112 point 2: directly before replacing a live file, apply compares it with
# the backup copy taken earlier; if it differs, apply replaces nothing, removes
# the staged file, and stops with an explanation.
host=$(new_host apply-edit-before-replace 64)
mkdir -p "$host/etc/systemd/user"
printf '# original user slice\n' >"$host/etc/systemd/user/agent-work.slice"
edit_before_replace_stubs="$work/edit-before-replace-stubs"
mkdir -p "$edit_before_replace_stubs"
cat >"$edit_before_replace_stubs/sync" <<EOF
#!/bin/sh
for arg in "\$@"; do
  if [ "\$arg" = "$host/etc/systemd/user/agent-work.slice.agent-workstation-tmp" ]; then
    printf '# edited before replace\n' >>"$host/etc/systemd/user/agent-work.slice"
  fi
done
exec "$stubs/sync" "\$@"
EOF
chmod 0755 "$edit_before_replace_stubs/sync"
if out=$(EXTRA_STUBS="$edit_before_replace_stubs" policy "$host" --apply 2>&1); then
  fail 'apply replaced a live file that changed after its backup was taken'
fi
grep -Fq 'changed after its backup was taken' <<<"$out" || \
  fail "unexpected error when live file changed before replace: $out"
grep -Fq 'edited before replace' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'apply overwrote the edit made before replace'
[[ ! -e "$host/etc/systemd/user/agent-work.slice.agent-workstation-tmp" ]] || \
  fail 'apply left the staged temp file behind after refusing replacement'
# KTR118/KTR124 point 1 & 3: receipt must not mark the refused file as replaced;
# --revert preview must not say it removes the receipt/backup it keeps; and
# --revert --apply must put back all earlier steps while leaving BOTH the edited
# file and its backup (with receipt) in place and naming the backup path.
receipt_file="$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
skipped_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice"
grep -Eq '^skipped[[:space:]]+' "$receipt_file" || \
  fail "receipt did not record skipped intention: $(cat "$receipt_file")"
if grep -Fq $'\t/etc/systemd/user/agent-work.slice\treplaced\t' "$receipt_file"; then
  fail 'receipt recorded replaced before the replacement happened'
fi
skip_preview_out=$(policy "$host" --revert 2>&1) || \
  fail "revert preview failed after skipped replacement: $skip_preview_out"
grep -Fq 'keeping backup' <<<"$skip_preview_out" || \
  fail "revert preview did not say it keeps the skipped backup: $skip_preview_out"
if grep -Fq 'remove the receipt and the copies' <<<"$skip_preview_out"; then
  fail "revert preview contradicted itself by saying it removes the receipt and copies: $skip_preview_out"
fi
skip_revert_out=$(policy "$host" --revert --apply 2>&1) || \
  fail "revert failed after apply refused replacement of an edited live file: $skip_revert_out"
grep -Fq '/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice' <<<"$skip_revert_out" || \
  fail "revert did not name the kept backup path for skipped step: $skip_revert_out"
[[ ! -e "$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf" ]] || \
  fail 'revert did not put back earlier step agent.slice.d/50-agent-workstation-kit.conf'
[[ -f "$skipped_backup" ]] || fail 'revert deleted backup of skipped step whose live file was edited'
grep -Fq 'original user slice' "$skipped_backup" || fail 'kept backup content of skipped step was altered'
[[ -f "$receipt_file" ]] || fail 'revert deleted receipt while keeping backup of skipped step'
grep -Fq 'edited before replace' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'revert overwrote the edited file that apply never replaced'

# KTR120 point 2 & KTR124 point 3: apply cut off right between mv -T (rename)
# and record replaced, followed by a user edit to the live file. Preview must
# not say it removes what it keeps; undo must leave the edited file alone, keep
# its backup and receipt, warn in one sentence naming the backup path, and
# still revert all earlier steps.
host=$(new_host apply-cut-between-rename-and-receipt 64)
mkdir -p "$host/etc/systemd/user"
printf '# original before cut-off rename\n' >"$host/etc/systemd/user/agent-work.slice"
cut_rename_stubs="$work/cut-rename-stubs"
mkdir -p "$cut_rename_stubs"
cat >"$cut_rename_stubs/sync" <<EOF
#!/bin/sh
for arg in "\$@"; do
  if [ "\$arg" = "$host/etc/systemd/user" ] && \
     [ -f "$host/etc/systemd/user/agent-work.slice" ] && \
     ! grep -Fq 'original before cut-off rename' "$host/etc/systemd/user/agent-work.slice"; then
    exit 1
  fi
done
exec "$stubs/sync" "\$@"
EOF
chmod 0755 "$cut_rename_stubs/sync"
if EXTRA_STUBS="$cut_rename_stubs" policy "$host" --apply >/dev/null 2>&1; then
  fail 'apply did not stop between rename and receipt'
fi
cut_receipt="$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
cut_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice"
[[ -f "$cut_receipt" && -f "$cut_backup" ]] || fail 'cut-off apply missing receipt or backup'
if grep -Fq $'\t/etc/systemd/user/agent-work.slice\treplaced' "$cut_receipt"; then
  fail 'receipt recorded replaced despite cut-off right after rename'
fi
printf '# edited after cut-off rename\n' >>"$host/etc/systemd/user/agent-work.slice"
cut_preview_out=$(policy "$host" --revert 2>&1) || \
  fail "revert preview failed on unclear cut-off step: $cut_preview_out"
if grep -Fq 'remove the receipt and the copies' <<<"$cut_preview_out"; then
  fail "revert preview contradicted itself on unclear step: $cut_preview_out"
fi
cut_revert_out=$(policy "$host" --revert --apply 2>&1) || \
  fail "revert failed on unclear cut-off step: $cut_revert_out"
grep -Fq 'unclear' <<<"$cut_revert_out" || fail "revert did not say step is unclear: $cut_revert_out"
grep -Fq '/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice' <<<"$cut_revert_out" || \
  fail "revert did not name kept backup path: $cut_revert_out"
grep -Fq 'edited after cut-off rename' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'revert overwrote file edited after cut-off rename'
[[ -f "$cut_backup" ]] || fail 'revert deleted backup of unclear cut-off step'
grep -Fq 'original before cut-off rename' "$cut_backup" || fail 'kept backup content was altered'
[[ -f "$cut_receipt" ]] || fail 'revert deleted receipt of unclear cut-off step'
[[ ! -e "$host/etc/systemd/user/agent.slice.d/50-agent-workstation-kit.conf" ]] || \
  fail 'revert did not put back earlier step agent.slice.d/50-agent-workstation-kit.conf'

# KTR118 point 3: undo refuses a pipe (FIFO) at a managed file path before
# anything opens it (without hanging).
host=$(new_host revert-refuse-fifo 64)
policy "$host" --apply >/dev/null
rm -f "$host/etc/systemd/user/agent-work.slice"
mkfifo "$host/etc/systemd/user/agent-work.slice"
revert_fifo_out="$work/revert-refuse-fifo.out"
revert_fifo_rc=0
"$real_python3" -I -S -B - "$revert_fifo_out" "$BASH" "$script" "$host" "$stubs" "$work/tmp" <<'PY' || revert_fifo_rc=$?
import os, subprocess, sys
out_file, bash_bin, script_path, host, stubs, tmp_dir = sys.argv[1:7]
env = os.environ.copy()
env["PATH"] = f"{stubs}:{env['PATH']}"
env["STUB_STATE"] = f"{host}.state"
env["AWK_RESOURCE_TEST_ROOT"] = host
env["TMPDIR"] = tmp_dir
proc = subprocess.run(
    [bash_bin, script_path, "--agent", "agent-01", "--revert", "--apply"],
    env=env,
    stdout=subprocess.PIPE,
    stderr=subprocess.STDOUT,
    text=True,
    timeout=5,
    check=False,
)
open(out_file, "w", encoding="utf-8").write(proc.stdout)
sys.exit(proc.returncode)
PY
[[ "$revert_fifo_rc" -ne 0 ]] || fail 'revert did not refuse a FIFO at a managed file path'
grep -Fq 'is not a plain file' "$revert_fifo_out" || \
  fail "unexpected output on FIFO during revert: $(cat "$revert_fifo_out")"
[[ -p "$host/etc/systemd/user/agent-work.slice" ]] || fail 'revert modified or removed FIFO managed path'

# KTR112 point 3: refuse anything other than a plain regular file (pipe/FIFO,
# directory, socket) before anything opens it.
host=$(new_host refuse-fifo 64)
mkdir -p "$host/etc/systemd/user"
mkfifo "$host/etc/systemd/user/agent-work.slice"
fifo_out="$work/refuse-fifo.out"
fifo_rc=0
"$real_python3" -I -S -B - "$fifo_out" "$BASH" "$script" "$host" "$stubs" "$work/tmp" <<'PY' || fifo_rc=$?
import os, subprocess, sys
out_file, bash_bin, script_path, host, stubs, tmp_dir = sys.argv[1:7]
env = os.environ.copy()
env["PATH"] = f"{stubs}:{env['PATH']}"
env["STUB_STATE"] = f"{host}.state"
env["AWK_RESOURCE_TEST_ROOT"] = host
env["TMPDIR"] = tmp_dir
proc = subprocess.run(
    [bash_bin, script_path, "--agent", "agent-01"],
    env=env,
    stdout=subprocess.PIPE,
    stderr=subprocess.STDOUT,
    text=True,
    timeout=5,
    check=False,
)
open(out_file, "w", encoding="utf-8").write(proc.stdout)
sys.exit(proc.returncode)
PY
[[ "$fifo_rc" -ne 0 ]] || fail 'preview did not refuse a FIFO at a managed file path'
grep -Fq 'is not a plain file' "$fifo_out" || \
  fail "unexpected output on FIFO managed path: $(cat "$fifo_out")"

host=$(new_host refuse-dir 64)
mkdir -p "$host/etc/systemd/user/agent-work.slice"
if out=$(policy "$host" 2>&1); then
  fail 'preview did not refuse a directory at a managed file path'
fi
grep -Fq 'is not a plain file' <<<"$out" || \
  fail "unexpected output on directory managed path: $out"

host=$(new_host refuse-socket 64)
mkdir -p "$host/etc/systemd/user"
"$real_python3" -I -S -B - "$host/etc/systemd/user" <<'PY'
import os, socket, sys
os.chdir(sys.argv[1])
sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
sock.bind("agent-work.slice")
sock.close()
PY
if out=$(policy "$host" 2>&1); then
  fail 'preview did not refuse a socket at a managed file path'
fi
grep -Fq 'is not a plain file' <<<"$out" || \
  fail "unexpected output on socket managed path: $out"

# KTR126 point 1: a backup is never overwritten. First apply ends after taking
# the backup and before recording that step in the receipt (then revert clears
# earlier steps leaving the orphaned backup); the live file is edited; second
# apply keeps the older backup, writes a numbered backup (.1), names it in the
# receipt and warns; undo restores the second content while keeping the first
# backup untouched so both older contents are there.
host=$(new_host backup-no-clobber 64)
mkdir -p "$host/etc/systemd/user"
printf '# first version before interrupted apply\n' >"$host/etc/systemd/user/agent-work.slice"
cut_after_backup_stubs="$work/cut-after-backup-stubs"
mkdir -p "$cut_after_backup_stubs"
cat >"$cut_after_backup_stubs/sync" <<EOF
#!/bin/sh
for arg in "\$@"; do
  if [ "\$arg" = "$host/var/lib/agent-workstation-kit/resource-policy/installed/_etc_systemd_user_agent-work.slice.agent-workstation-tmp" ]; then
    exit 1
  fi
done
exec "$stubs/sync" "\$@"
EOF
chmod 0755 "$cut_after_backup_stubs/sync"
if EXTRA_STUBS="$cut_after_backup_stubs" policy "$host" --apply >/dev/null 2>&1; then
  fail 'first apply did not stop after backup and before recording step'
fi
first_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice"
[[ -f "$first_backup" ]] || fail 'first apply did not create backup before stopping'
policy "$host" --revert --apply >/dev/null 2>&1 || fail 'cleanup revert of earlier steps failed'
[[ -f "$first_backup" ]] || fail 'revert deleted orphaned backup from interrupted first apply'
printf '# second version edited before second apply\n' >"$host/etc/systemd/user/agent-work.slice"
second_apply_out=$(policy "$host" --apply 2>&1) || fail "second apply failed: $second_apply_out"
grep -Fq 'An older backup of /etc/systemd/user/agent-work.slice already lies at' <<<"$second_apply_out" || \
  fail "second apply did not warn about existing older backup: $second_apply_out"
second_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice.1"
[[ -f "$second_backup" ]] || fail 'second apply did not write numbered backup .1'
grep -Fq 'first version before interrupted apply' "$first_backup" || fail 'second apply overwrote the first backup'
grep -Fq 'second version edited before second apply' "$second_backup" || fail 'second backup lacks second version'
grep -Fq $'\t_etc_systemd_user_agent-work.slice.1\t' "$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv" || \
  fail 'receipt did not record numbered backup name .1'
policy "$host" --revert --apply >/dev/null 2>&1 || fail 'second undo failed'
grep -Fq 'second version edited before second apply' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'second undo did not restore second version'
[[ -f "$first_backup" ]] || fail 'second undo deleted the older first backup'
grep -Fq 'first version before interrupted apply' "$first_backup" || \
  fail 'older first backup content was altered during second undo'

# KTR126 point 2: when deleting a backup fails (read-only backups folder), the
# helper returns the fault, the receipt stays, and undo fails saying it is not
# complete.
if [[ "$(id -u)" -ne 0 ]]; then
  host=$(new_host backup-delete-fails 64)
  policy "$host" --apply >/dev/null
  backups_ro="$host/var/lib/agent-workstation-kit/resource-policy/backups"
  ro_receipt="$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
  chmod 0500 "$backups_ro"
  ro_rc=0
  ro_out=$(policy "$host" --revert --apply 2>&1) || ro_rc=$?
  chmod 0700 "$backups_ro"
  [[ "$ro_rc" -ne 0 ]] || fail "revert exited 0 despite failing to delete backup in unwritable folder: $ro_out"
  grep -Fq 'Revert is not complete' <<<"$ro_out" || fail "revert did not say it is not complete: $ro_out"
  [[ -f "$ro_receipt" ]] || fail 'receipt was deleted even though backup deletion failed'
  [[ -f "$backups_ro/_etc_sysctl.d_60-agent-workstation-swap.conf" ]] || fail 'expected backup file missing'
fi

# KTR131 point 1: an older backup with identical bytes but a different mode is
# never reused. Second apply allocates .1 with the live file's mode; undo
# restores the live file's own mode and keeps the older backup intact.
host=$(new_host backup-same-bytes-other-mode 64)
mkdir -p "$host/etc/systemd/user"
printf '# same bytes across both applies\n' >"$host/etc/systemd/user/agent-work.slice"
chmod 0600 "$host/etc/systemd/user/agent-work.slice"
cut_after_mode_backup_stubs="$work/cut-after-mode-backup-stubs"
mkdir -p "$cut_after_mode_backup_stubs"
cat >"$cut_after_mode_backup_stubs/sync" <<EOF
#!/bin/sh
for arg in "\$@"; do
  if [ "\$arg" = "$host/var/lib/agent-workstation-kit/resource-policy/installed/_etc_systemd_user_agent-work.slice.agent-workstation-tmp" ]; then
    exit 1
  fi
done
exec "$stubs/sync" "\$@"
EOF
chmod 0755 "$cut_after_mode_backup_stubs/sync"
if EXTRA_STUBS="$cut_after_mode_backup_stubs" policy "$host" --apply >/dev/null 2>&1; then
  fail 'first apply (same-bytes-other-mode) did not stop after backup'
fi
first_mode_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice"
[[ -f "$first_mode_backup" && "$(file_mode "$first_mode_backup")" == 600 ]] || \
  fail 'first apply did not save mode 600 backup'
policy "$host" --revert --apply >/dev/null 2>&1 || fail 'cleanup revert (same-bytes-other-mode) failed'
[[ -f "$first_mode_backup" && "$(file_mode "$first_mode_backup")" == 600 ]] || \
  fail 'cleanup revert altered or removed mode 600 backup'
chmod 0640 "$host/etc/systemd/user/agent-work.slice"
mode_apply_out=$(policy "$host" --apply 2>&1) || fail "second apply (same-bytes-other-mode) failed: $mode_apply_out"
grep -Fq 'An older backup of /etc/systemd/user/agent-work.slice already lies at' <<<"$mode_apply_out" || \
  fail "second apply did not warn about older backup with different mode: $mode_apply_out"
second_mode_backup="$host/var/lib/agent-workstation-kit/resource-policy/backups/_etc_systemd_user_agent-work.slice.1"
[[ -f "$second_mode_backup" && "$(file_mode "$second_mode_backup")" == 640 ]] || \
  fail 'second apply did not create numbered backup .1 with mode 640'
[[ "$(file_mode "$first_mode_backup")" == 600 ]] || \
  fail 'second apply altered older mode 600 backup'
grep -Fq $'\t_etc_systemd_user_agent-work.slice.1\t' "$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv" || \
  fail 'receipt did not record numbered backup .1 for different mode'
policy "$host" --revert --apply >/dev/null 2>&1 || fail 'second undo (same-bytes-other-mode) failed'
[[ "$(file_mode "$host/etc/systemd/user/agent-work.slice")" == 640 ]] || \
  fail "undo restored wrong mode on live file: $(file_mode "$host/etc/systemd/user/agent-work.slice")"
grep -Fq 'same bytes across both applies' "$host/etc/systemd/user/agent-work.slice" || \
  fail 'undo lost live file content'
[[ -f "$first_mode_backup" && "$(file_mode "$first_mode_backup")" == 600 ]] || \
  fail 'undo deleted or altered older mode 600 backup'
[[ ! -e "$second_mode_backup" ]] || \
  fail 'undo left behind the undone numbered backup .1'

# KTR141 path 1: after an interrupted removal (begin ... removed, no done), if
# the live file keeps the backup's bytes but its mode changed, revert must
# treat it as changed and leave it alone with the same message as changed bytes.
host=$(new_host interrupted-remove-rights 64)
policy "$host" --apply >/dev/null
rm_receipt="$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
rm_backups="$host/var/lib/agent-workstation-kit/resource-policy/backups"
mkdir -p "$host/etc/systemd/user"
printf '# original note\n' >"$rm_backups/_etc_systemd_user_removed-note.conf"
chmod 0640 "$rm_backups/_etc_systemd_user_removed-note.conf"
printf '# original note\n' >"$host/etc/systemd/user/removed-note.conf"
chmod 0600 "$host/etc/systemd/user/removed-note.conf"
grep -v $'^state\t' "$rm_receipt" >"$work/ktr141-rm-receipt.tmp"
printf 'begin\t99\tfile\t/etc/systemd/user/removed-note.conf\tremoved\t_etc_systemd_user_removed-note.conf\t-\n' >>"$work/ktr141-rm-receipt.tmp"
mv "$work/ktr141-rm-receipt.tmp" "$rm_receipt"
rm_rc=0
rm_out=$(policy "$host" --revert --apply 2>&1) || rm_rc=$?
[[ "$rm_rc" -ne 0 ]] || fail "revert overwrote file with changed mode after interrupted removal: $rm_out"
grep -Fq '/etc/systemd/user/removed-note.conf was recreated after apply' <<<"$rm_out" || \
  fail "unexpected message on interrupted removal mode change: $rm_out"
[[ "$(file_mode "$host/etc/systemd/user/removed-note.conf")" == 600 ]] || \
  fail "revert changed mode of live file after interrupted removal: $(file_mode "$host/etc/systemd/user/removed-note.conf")"

# KTR141 path 2: after an interrupted replacement/revert where live bytes match
# the backup but mode changed, revert must refuse with the same message as
# changed bytes and leave the live file untouched.
host=$(new_host interrupted-replace-rights 64)
policy "$host" --apply >/dev/null
rep_receipt="$host/var/lib/agent-workstation-kit/resource-policy/receipt.tsv"
stop_n=$(awk -F'\t' '$1=="begin"{ids[++n]=$2; p[n]=$4} END{for(i=n;i>=1;i--){k++; if(p[i]=="/etc/sysctl.d/60-agent-workstation-swap.conf"){print k; exit}}}' "$rep_receipt")
[[ -n "$stop_n" ]] || fail 'could not locate swap conf step in receipt'
if AWK_RESOURCE_TEST_STOP_AFTER=$stop_n policy "$host" --revert --apply >/dev/null 2>&1; then
  fail 'revert did not stop at swap conf step'
fi
chmod 0600 "$host/etc/sysctl.d/60-agent-workstation-swap.conf"
rep_rc=0
rep_out=$(policy "$host" --revert --apply 2>&1) || rep_rc=$?
[[ "$rep_rc" -ne 0 ]] || fail "revert overwrote file with changed mode after interrupted replacement: $rep_out"
grep -Fq '/etc/sysctl.d/60-agent-workstation-swap.conf changed after apply' <<<"$rep_out" || \
  fail "unexpected message on interrupted replacement mode change: $rep_out"
[[ "$(file_mode "$host/etc/sysctl.d/60-agent-workstation-swap.conf")" == 600 ]] || \
  fail "revert changed mode of live file after interrupted replacement: $(file_mode "$host/etc/sysctl.d/60-agent-workstation-swap.conf")"
}

group_core() {
  group_core_part1
  group_core_part2
}

group_locks_and_recovery() {
  group_locks_part1
  group_locks_part2
}

run_group() {
  local name=$1 fn=$2 log="$root_work/$1.log"
  (
    work="$root_work/$name"
    mkdir -p "$work/tmp"
    lock_pid=''
    # shellcheck disable=SC2016 # $PPID must expand in the child sh to get this subshell PID
    group_self_pid=${BASHPID:-$(sh -c 'echo "$PPID"')}
    # shellcheck disable=SC2329 # invoked by trap
    cleanup_group() {
      if stop_holder; then
        : >"$root_work/$name.ended"
      fi
    }
    trap cleanup_group EXIT
    "$fn"
    printf 'GROUP_DONE %s\n' "$name"
  ) >"$log" 2>&1 &
  group_names+=("$name")
  group_pids+=("$!")
}

: >"$root_work/go-on"
run_group group_core group_core
run_group group_faults group_faults
run_group group_locks_and_recovery group_locks_and_recovery

failed_groups=0
for i in "${!group_pids[@]}"; do
  name=${group_names[i]}
  pid=${group_pids[i]}
  [[ -n "$pid" ]] || continue
  log="$root_work/$name.log"
  rc=0
  wait "$pid" || rc=$?
  group_pids[i]=''
  last_line=''
  if [[ -f "$log" ]]; then
    last_line=$(tail -n 1 "$log" 2>/dev/null || true)
  fi
  if ((rc != 0)) || [[ "$last_line" != "GROUP_DONE $name" ]]; then
    failed_groups=1
    printf 'test_resource_policy: group %s failed (exit %d)\n' "$name" "$rc" >&2
    if [[ -s "$log" ]]; then
      cat "$log" >&2
    fi
  fi
done
((failed_groups == 0)) || exit 1

[[ "$(host_state)" == "$host_before" ]] || fail 'the resource policy tests changed a path outside the test folder'

printf 'Resource policy tests passed.\n'

#!/usr/bin/env bash
# Tests the boot-line editing of tune-kernel.sh on temporary files. Changes nothing on this machine.
set -euo pipefail
cd "$(dirname "$0")"
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
export PIQUANT_BOOT_DIR="$T" PIQUANT_KERNEL_CONFIG="$T/config"
. ./tune-kernel.sh
fail() { echo "FAIL: $1" >&2; exit 1; }
eq() { [[ "$2" == "$3" ]] || fail "$1
  want: $3
  got:  $2"; }

printf 'CONFIG_CPU_ISOLATION=y\n# CONFIG_NO_HZ_FULL is not set\n' >"$T/config"
base="console=tty1 root=PARTUUID=abc-02 rootwait quiet"
tuned="$base isolcpus=2,3 irqaffinity=0,1 audit=0"
eq "fresh line" "$(edit_cmdline "$base" add)" "$tuned"
eq "idempotent" "$(edit_cmdline "$tuned" add)" "$tuned"
eq "upgrade from the old version" "$(edit_cmdline "$base isolcpus=2,3 nohz_full=2,3 rcu_nocbs=2,3 irqaffinity=0,1 transparent_hugepage=always audit=0 nosoftlockup" add)" "$tuned"
eq "missing options are added one by one" "$(edit_cmdline "$base isolcpus=2,3" add)" "$tuned"
eq "owner's own value stays" "$(edit_cmdline "$base isolcpus=3" add)" "$base isolcpus=3 irqaffinity=0,1 audit=0"
eq "revert" "$(edit_cmdline "$tuned nosoftlockup" remove)" "$base"
printf 'CONFIG_CPU_ISOLATION=y\nCONFIG_NO_HZ_FULL=y\nCONFIG_RCU_NOCB_CPU=y\n' >"$T/config"
eq "a kernel that supports more" "$(edit_cmdline "$base" add)" "$tuned nohz_full=2,3 rcu_nocbs=2,3"

printf '%s' "$base" >"$T/cmdline.txt"      # no newline at the end, as on the Pi
cmdline_mode add >/dev/null
eq "file" "$(cat "$T/cmdline.txt")" "$tuned nohz_full=2,3 rcu_nocbs=2,3"
eq "backup" "$(cat "$T/cmdline.txt.piquant.bak")" "$base"
[[ $(wc -l <"$T/cmdline.txt") == 1 ]] || fail "one line expected"
sed -i 's/$/ added.later=1/' "$T/cmdline.txt"
cmdline_mode remove >/dev/null
eq "revert keeps later edits" "$(cat "$T/cmdline.txt")" "$base added.later=1"
echo "quiet" >"$T/cmdline.txt"
if (cmdline_mode add) >/dev/null 2>&1; then fail "a line without root= must be refused"; fi
eq "refused file untouched" "$(cat "$T/cmdline.txt")" "quiet"

printf '[pi5]\nkernel=kernel8.img\n' >"$T/config.txt"
apply_config_txt >/dev/null; apply_config_txt >/dev/null
[[ $(grep -c arm_boost=1 "$T/config.txt") == 1 ]] || fail "arm_boost added once"
grep -B1 arm_boost "$T/config.txt" | grep -qx '\[all\]' || fail "arm_boost must be under [all]"
echo "tune-kernel tests passed"

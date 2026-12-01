#!/usr/bin/env bash
# PiQuant — Low-Latency Linux Kernel & Hardware Tuning Script
# Designed for Raspberry Pi 5 (ARM64 BCM2712) & Low-Latency Linux Deployments
#
# What "apply" does (docs/KERNEL_TUNING.md has the reasons and the measured effect):
# 1. Keeps ordinary tasks and hardware interrupts off cores 2,3 (isolcpus, irqaffinity), which the services are
#    pinned to. Boot options this kernel was not built for are left out: it would ignore them silently.
# 2. Socket busy-polling, no slow start after an idle period, bigger socket buffers, rarer VM statistics work.
# 3. CPU governor "performance", and a shorter receive-interrupt delay on the Ethernet port.
# It only edits its own boot options and files, so "revert" undoes exactly that and keeps every other boot setting.
# No real-time priority: a FIFO thread on an isolated core can starve the kernel there and hang the Pi.

set -euo pipefail

BOOT_DIR="${PIQUANT_BOOT_DIR:-/boot/firmware}"
[[ -f "$BOOT_DIR/cmdline.txt" || -n "${PIQUANT_BOOT_DIR:-}" ]] || BOOT_DIR=/boot
CMDLINE_PATH="$BOOT_DIR/cmdline.txt"
CONFIG_TXT_PATH="$BOOT_DIR/config.txt"
KERNEL_CONFIG="${PIQUANT_KERNEL_CONFIG:-/boot/config-$(uname -r)}"

# Boot option and the kernel build option it needs ("-" = none).
BOOT_TOKENS=(
  "isolcpus=2,3 CONFIG_CPU_ISOLATION"
  "irqaffinity=0,1 -"
  "audit=0 -"
  "nohz_full=2,3 CONFIG_NO_HZ_FULL"
  "rcu_nocbs=2,3 CONFIG_RCU_NOCB_CPU"
)
# Written by earlier versions of this script: the first did nothing useful, the second hides kernel lockups.
RETIRED_TOKENS="transparent_hugepage=always nosoftlockup"

is_rpi() {
  local model
  model=$(tr -d '\0' 2>/dev/null </sys/firmware/devicetree/base/model) || return 1
  [[ "$model" == *"Raspberry Pi"* ]]
}

# kernel_has CONFIG_X: is the running kernel built with it? Unreadable configuration counts as no.
kernel_has() {
  [[ "$1" == "-" ]] && return 0
  if [[ -r "$KERNEL_CONFIG" ]]; then
    grep -q "^$1=y" "$KERNEL_CONFIG"
  elif [[ -r /proc/config.gz ]]; then
    [[ -n "$(zcat /proc/config.gz | grep "^$1=y")" ]]
  else
    return 1
  fi
}

# edit_cmdline "<line>" add|remove: print the line without our options, plus (add) the supported ones. An option the
# owner set to another value stays as it is.
edit_cmdline() {
  local line="$1" mode="$2" word entry token need out="" ours=" $RETIRED_TOKENS "
  for entry in "${BOOT_TOKENS[@]}"; do ours+="${entry%% *} "; done
  local -a words
  read -r -a words <<<"$line"
  for word in "${words[@]}"; do
    [[ "$ours" == *" $word "* ]] || out+="${out:+ }$word"
  done
  if [[ "$mode" == add ]]; then
    for entry in "${BOOT_TOKENS[@]}"; do
      token="${entry%% *}" need="${entry##* }"
      [[ " $out" == *" ${token%%=*}="* ]] && continue
      kernel_has "$need" && out+=" $token"
    done
  fi
  printf '%s\n' "$out"
}

# write_boot_line <file> <line>: keep the previous version in .piquant.bak and replace the file in one step, so a power
# cut cannot leave a half-written boot line.
write_boot_line() {
  local file="$1" line="$2"
  if [[ "$line" != *root=* ]]; then
    echo "    Refusing to write $file: the new line has no root= option." >&2
    return 1
  fi
  # Chained: "set -e" is off inside a function called from an "if" or "||", as install.sh does.
  cp "$file" "$file.piquant.bak" &&
    printf '%s\n' "$line" >"$file.piquant.tmp" &&
    sync "$file.piquant.tmp" &&
    mv "$file.piquant.tmp" "$file" &&
    sync
}

cmdline_mode() {  # cmdline_mode add|remove
  local mode="$1" old new
  if [[ ! -f "$CMDLINE_PATH" ]]; then
    echo "[!] $CMDLINE_PATH not found: boot options left alone."
    return 0
  fi
  old=$(tr '\n' ' ' <"$CMDLINE_PATH")
  new=$(edit_cmdline "$old" "$mode")
  local -a words
  read -r -a words <<<"$old"
  if [[ "${words[*]}" == "$new" ]]; then
    echo "    $CMDLINE_PATH already right."
    return 0
  fi
  write_boot_line "$CMDLINE_PATH" "$new" || return 1
  echo "    New $CMDLINE_PATH (previous one in $CMDLINE_PATH.piquant.bak), used from the next boot:"
  echo "      $new"
}

check_status() {
  echo ""
  echo "--- 1. Linux Kernel & Architecture ---"
  uname -a
  PAGE_SIZE=$(getconf PAGESIZE 2>/dev/null || echo "4096")
  echo "  Kernel Page Size: ${PAGE_SIZE} bytes"
  if [[ "$PAGE_SIZE" -eq 16384 ]]; then
    echo "    -> CONFIG_ARM64_16K_PAGES active (Raspberry Pi OS Bookworm 6.6+ default - optimal for Cortex-A76 TLB)"
  else
    echo "    -> Standard ${PAGE_SIZE}-byte page size"
  fi
  if [[ -f /proc/sys/kernel/sched_rt_runtime_us ]]; then
    echo "  kernel.sched_rt_runtime_us = $(cat /proc/sys/kernel/sched_rt_runtime_us) (-1 removes the brake on runaway real-time threads)"
  fi

  echo ""
  echo "--- 2. CPU Frequency Governor ---"
  for g in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
    if [[ -f "$g" ]]; then
      cpu_num="${g%/cpufreq/*}" cpu_num="${cpu_num##*/}"
      cur_gov=$(cat "$g")
      cur_freq=$(cat "${g/scaling_governor/scaling_cur_freq}" 2>/dev/null || echo "N/A")
      echo "  $cpu_num: governor=$cur_gov (${cur_freq} kHz)"
    fi
  done

  echo ""
  echo "--- 3. Kernel Core Isolation & Tickless State ---"
  if [[ -f /sys/devices/system/cpu/isolated ]]; then
    echo "  Isolated Cores (/sys/devices/system/cpu/isolated): $(cat /sys/devices/system/cpu/isolated 2>/dev/null || echo 'none')"
  fi
  echo "  Tickless cores: $(cat /sys/devices/system/cpu/nohz_full 2>/dev/null || echo 'none')"
  echo "  Current /proc/cmdline: $(cat /proc/cmdline)"
  local entry token need
  for entry in "${BOOT_TOKENS[@]}"; do
    token="${entry%% *}" need="${entry##* }"
    if ! kernel_has "$need"; then
      if [[ " $(cat /proc/cmdline) " == *" $token "* ]]; then
        echo "  $token: set, but this kernel ignores it (built without $need)"
      else
        echo "  $token: not available (kernel built without $need)"
      fi
    elif [[ " $(cat /proc/cmdline) " == *" $token "* ]]; then
      echo "  $token: active"
    else
      echo "  $token: not set"
    fi
  done
  for token in $RETIRED_TOKENS; do
    [[ " $(cat /proc/cmdline) " == *" $token "* ]] && echo "  $token: set, no longer used (apply removes it)"
  done
  echo ""
  echo "--- 4. Network Low-Latency & Busy-Polling ---"
  sysctl net.core.busy_poll net.core.busy_read net.core.rmem_max net.ipv4.tcp_slow_start_after_idle \
    vm.stat_interval vm.swappiness 2>/dev/null || true

  echo ""
  echo "--- 5. Real-Time Security Limits (/etc/security/limits.d/) ---"
  if [[ -f /etc/security/limits.d/99-piquant-rt.conf ]]; then
    cat /etc/security/limits.d/99-piquant-rt.conf
  else
    echo "  Not installed. Standard limits apply."
  fi
  echo "================================================================="
}

apply_sysctl() {
  echo "[+] Configuring low-latency sysctl parameters in /etc/sysctl.d/99-piquant-rt.conf..."
  cat <<'EOF' > /etc/sysctl.d/99-piquant-rt.conf
# PiQuant Low-Latency Kernel Tuning
# Hardware target: Raspberry Pi 5 (ARM64 BCM2712, RP1 southbridge, BCM54213PE Gigabit PHY)

# 1. Poll the network device for up to 50 us before sleeping on a socket
net.core.busy_poll = 50
net.core.busy_read = 50

# 2. Enlarged socket buffer queues (prevents packet drop during order flow bursts)
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216
net.core.rmem_default = 2097152
net.core.wmem_default = 2097152
net.ipv4.tcp_rmem = 4096 87380 16777216
net.ipv4.tcp_wmem = 4096 65536 16777216
net.ipv4.udp_rmem_min = 16384
net.ipv4.udp_wmem_min = 16384

# 3. Connections: keep the full send window after a quiet period
net.ipv4.tcp_slow_start_after_idle = 0
net.ipv4.tcp_fastopen = 3
net.core.netdev_max_backlog = 10000
net.core.optmem_max = 2048576

# 4. Memory management & Swappiness (prevent trading memory eviction)
vm.swappiness = 1
vm.dirty_background_ratio = 5
vm.dirty_ratio = 10

# 5. Per-CPU statistics work every 10 s instead of every second
vm.stat_interval = 10

# 6. Kernel default: real-time threads may use 95% of a CPU. An earlier version removed this brake (-1), with which
# one runaway FIFO thread hangs the machine.
kernel.sched_rt_runtime_us = 950000
EOF

  if sysctl -q -e -p /etc/sysctl.d/99-piquant-rt.conf; then
    echo "    sysctl parameters applied."
  else
    echo "    Warning: some sysctl parameters were refused (see above); the rest are applied." >&2
  fi
}

# Interactive shells only: systemd services take their limits from the unit (LimitMEMLOCK=, LimitRTPRIO=).
apply_limits() {
  echo "[+] Setting memory-lock limit in /etc/security/limits.d/99-piquant-rt.conf..."
  cat <<'EOF' > /etc/security/limits.d/99-piquant-rt.conf
# PiQuant memory locking
piquant          soft    memlock         unlimited
piquant          hard    memlock         unlimited
EOF
}

apply_governor() {
  echo "[+] Locking CPU frequency governor to 'performance'..."
  # Set immediate
  for g in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do
    if [[ -f "$g" ]]; then
      echo "performance" > "$g" 2>/dev/null || true
    fi
  done

  # Create persistent systemd service
  cat <<'EOF' > /etc/systemd/system/piquant-governor.service
[Unit]
Description=PiQuant CPU governor and Ethernet interrupt delay
After=network.target

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'for g in /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor; do [ ! -f "$g" ] || echo performance > "$g"; done'
# Receive interrupt after 8 us instead of 49 us. Ignored where the driver cannot do it.
ExecStart=-/bin/sh -c 'ethtool -C eth0 rx-usecs 8'
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
EOF

  systemctl daemon-reload
  systemctl reenable -q piquant-governor.service # reenable: older versions hooked it elsewhere
  systemctl restart piquant-governor.service
  echo "    CPU governor locked to 'performance' on all cores permanently."
}

apply_config_txt() {
  if [[ ! -f "$CONFIG_TXT_PATH" ]]; then
    echo "[!] $CONFIG_TXT_PATH not found: firmware settings left alone."
  elif grep -q "^arm_boost=" "$CONFIG_TXT_PATH"; then
    echo "    $(grep -m1 "^arm_boost=" "$CONFIG_TXT_PATH") is already in $CONFIG_TXT_PATH."
  else
    cp "$CONFIG_TXT_PATH" "$CONFIG_TXT_PATH.piquant.bak"
    # [all] first: the file may end inside a section for another board.
    printf '\n[all]\narm_boost=1 # piquant-tune\n' >>"$CONFIG_TXT_PATH"
    sync
    echo "    Added arm_boost=1 to $CONFIG_TXT_PATH."
  fi
}

apply_irq_affinity() {
  echo "[+] Steering hardware interrupts to CPUs 0 and 1..."
  local f refused=0
  echo 3 2>/dev/null >/proc/irq/default_smp_affinity || true
  for f in /proc/irq/*/smp_affinity; do
    { echo 3 >"$f"; } 2>/dev/null || refused=$((refused + 1))
  done
  echo "    Done ($refused interrupts are per-CPU and cannot move)."
}

apply_cmdline_isolation() {
  echo "[+] Boot options in $CMDLINE_PATH..."
  cmdline_mode add
}

install_rt_kernel() {
  local pkg=linux-image-rpi-v8-rt
  if ! is_rpi; then
    echo "[!] Not a Raspberry Pi: install your distribution's PREEMPT_RT package instead."
    return 1
  fi
  echo "[+] Installing $pkg (Raspberry Pi's own PREEMPT_RT kernel; Debian's linux-image-rt-arm64 lacks Pi drivers)..."
  apt-get update
  if [[ -z "$(apt-cache search --names-only "^$pkg\$")" ]]; then
    echo "    $pkg is not in the configured package sources." >&2
    return 1
  fi
  apt-get install -y "$pkg"
  echo "    Installed. config.txt decides which kernel boots; keep the present one until the new one has been tried."
}

revert_tuning() {
  echo "[-] Reverting kernel and hardware tuning..."
  rm -f /etc/sysctl.d/99-piquant-rt.conf
  rm -f /etc/security/limits.d/99-piquant-rt.conf
  systemctl disable --now piquant-governor.service 2>/dev/null || true
  rm -f /etc/systemd/system/piquant-governor.service
  systemctl daemon-reload
  # Removing the file does not undo live values; this is the one that matters before the next boot.
  sysctl -q -w kernel.sched_rt_runtime_us=950000 || true
  cmdline_mode remove
  if [[ -f "$CONFIG_TXT_PATH" ]] && grep -q '^arm_boost=1 # piquant-tune$' "$CONFIG_TXT_PATH"; then
    sed -i '/^arm_boost=1 # piquant-tune$/d' "$CONFIG_TXT_PATH"
  fi
  # Old backups are not restored: they predate later edits (overclock, root device) and could stop the Pi booting.
  echo "    Done. Reboot to return every kernel setting to its default."
}

# The test sources this file for its functions.
[[ "${BASH_SOURCE[0]}" == "$0" ]] || return 0

MODE="${1:-check}" # check | apply | revert | rt-kernel

case "$MODE" in
  apply|--apply|-a|rt-kernel|--rt-kernel|-rt|revert|--revert|-r)
    if [[ $EUID -ne 0 ]]; then
      echo "Error: $MODE changes system settings and must run as root: sudo $0 $MODE" >&2
      exit 1
    fi
    ;;
esac

case "$MODE" in
  check|--check|-c)
    check_status
    ;;
  apply|--apply|-a)
    apply_sysctl
    apply_limits
    apply_governor
    if is_rpi; then
      apply_config_txt
      apply_cmdline_isolation
      apply_irq_affinity
    else
      echo "[!] Not a Raspberry Pi: boot options, firmware and interrupts left alone."
    fi
    echo ""
    echo "=== Kernel Tuning Successfully Applied ==="
    echo "Run './scripts/tune-kernel.sh check' to inspect active state."
    ;;
  rt-kernel|--rt-kernel|-rt)
    install_rt_kernel
    ;;
  revert|--revert|-r)
    revert_tuning
    ;;
  *)
    echo "Usage: $0 {check|apply|revert|rt-kernel}" >&2
    exit 1
    ;;
esac

# PiQuant Low-Latency Linux Kernel & Hardware Tuning Guide

This document details how **low-latency kernel tuning**, **task scheduler bypass**, **core isolation**, and **real-time execution (`PREEMPT_RT`)** work in PiQuant when deploying to the target **Raspberry Pi 5** from a development PC.

---

## 1. Development PC vs. Target Hardware Architecture

| Characteristic | Development Host (Current Machine) | Target Node 1: Raspberry Pi 5 | Target Node 2: Raspberry Pi 3B |
|---|---|---|---|
| **Architecture** | x86_64 (AMD Ryzen 9 7950X) | ARM64 (`aarch64`, Cortex-A76) | ARMv7 (`armv7l`, Cortex-A53) |
| **Role** | Codebase development, testing & cross-compilation | High-Frequency Research Engine (`agent`) | Telemetry, UI & Worker Offload (`dashboard`) |
| **RAM** | 32+ GB DDR5 | 8 GB LPDDR4X | 1 GB LPDDR2 |
| **Target OS** | Linux / Ubuntu | Raspberry Pi OS 64-bit (Debian Bookworm) | Raspberry Pi OS 32-bit |
| **Clock Frequency** | Up to 5.7 GHz | 2.40 GHz (Overclockable to 2.80 GHz) | 1.20 GHz |

> [!IMPORTANT]
> You should **never rewrite the Linux operating system from scratch** for an algorithmic trading engine. Replacing the kernel entirely would break the Broadcom BCM2712 hardware device drivers, USB/PCIe root complexes, thermal regulation, and network PHY interfaces.
> 
> Instead, professional institutional quantitative systems achieve **Kernel Bypass** and **Zero-Jitter Execution** by configuring the Linux kernel to step out of the way: isolating CPU cores, disabling timer ticks, locking memory, steering interrupts, and utilizing POSIX Real-Time scheduling.

---

## 2. What the tuning does, and what it is worth

Measured on the Pi 5 on 2026-11-30 (kernel 6.18.60+rpt-rpi-v8, engine on core 3, recorder on core 2):

| Delay | Size |
|---|---|
| Network to the exchanges | tens to hundreds of **milliseconds** |
| Waiting for a CPU (average run-queue delay) | engine 0.5 µs, recorder 4.9 µs |
| Network card holding a received packet before its interrupt (`rx-usecs`) | up to 49 µs |
| Engine's old event loop: sleep-polling every 50 µs (removed 2026-11-30) | 51 µs on average on the desktop; now 1 µs |

So the kernel was already fast; the software's own waiting was the larger part, and the network dwarfs both. No kernel
setting can make the round trip to an exchange shorter.

1. **Core isolation (`isolcpus=2,3`)**: the scheduler puts no ordinary task on cores 2 and 3. The services are pinned
   there with `CPUAffinity=` (`scripts/pi_harden.sh`), so the desktop and Pi-hole on cores 0–1 never delay them.
2. **Interrupts on cores 0–1 (`irqaffinity=0,1`)**: per-CPU timers still run on every core.
3. **No audit (`audit=0`)**: skips the audit hook on system calls.
4. **Socket busy-polling** (`net.core.busy_poll=50`): poll the network device for up to 50 µs before sleeping.
5. **No slow start after a quiet period** (`tcp_slow_start_after_idle=0`): an order sent on an idle connection is not held
   to the initial window.
6. **Rarer VM statistics work** (`vm.stat_interval=10`), **little swapping** (`vm.swappiness=1`).
7. **`performance` governor** and **`rx-usecs 8`** (where the driver can), set at boot by `piquant-governor.service`.

Not used, on purpose:

- **`nohz_full`, `rcu_nocbs`**: the Pi's kernel is built without `CONFIG_NO_HZ_FULL` and `CONFIG_RCU_NOCB_CPU`, so it ignores
  both silently. The script adds them only to a kernel that has them; `check` says which options are ignored.
- **`transparent_hugepage`**: same kernel, built without it. **`nosoftlockup`** only hides lockups.
- **Real-time priority (FIFO/RR), `sched_rt_runtime_us=-1`**: one spinning FIFO thread on an isolated core can hang the
  whole Pi, for a saving of at most the few µs above. Earlier versions set `-1`; `apply` puts the default back.
- **Locked memory (`mlockall`)**: the programs do not call it. They use about 22 MB of 8 GB and no swap.
- **A custom-built kernel, DPDK or AF_XDP**: would save microseconds and can leave a remote Pi unbootable.

---

## 3. Automated Setup on the Raspberry Pi 5

When you transfer the release package from your development computer to the Raspberry Pi 5, the optimizations can be applied automatically or individually.

### Quick Automatic Installation (Includes Kernel Tuning):
```bash
# On your development PC, build the release bundle:
make package

# Transfer to Raspberry Pi 5:
scp bin/piquant-release.tar.gz pi@piquant-core.local:/tmp/

# SSH into the Raspberry Pi 5:
ssh pi@piquant-core.local
tar -xzvf /tmp/piquant-release.tar.gz
cd piquant-release

# Run installer (automatically detects Pi 5, applies tuning & installs systemd service):
sudo ./scripts/install.sh agent
```

---

## 4. Standalone Kernel Tuning Script (`scripts/tune-kernel.sh`)

```bash
./scripts/tune-kernel.sh check          # show the active state (default; needs no root)
sudo ./scripts/tune-kernel.sh apply     # apply; boot options take effect at the next reboot
sudo ./scripts/tune-kernel.sh revert    # take out exactly what apply put in
sudo ./scripts/tune-kernel.sh rt-kernel # install Raspberry Pi's PREEMPT_RT kernel (not recommended, see above)
scripts/test_tune_kernel.sh             # test the boot-line editing on temporary files
```

`apply` changes boot options, firmware settings and interrupts only on a Raspberry Pi. It edits its own options one by
one, keeps the previous boot line in `cmdline.txt.piquant.bak`, writes the new one in a single step and refuses a line
without `root=`. `revert` no longer restores `*.orig` files: those predate later edits such as the overclock.

## 5. Verification on the Raspberry Pi 5

```bash
cat /sys/devices/system/cpu/isolated                          # 2-3
cat /sys/devices/system/cpu/cpu*/cpufreq/scaling_governor     # performance
systemctl show -p CPUAffinity piquant piquant-collect         # 3 and 2
cat /proc/$(pgrep -ox piquant)/schedstat                      # ns running, ns waiting for a CPU, slices
```

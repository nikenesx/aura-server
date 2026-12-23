#!/bin/bash
# Limits the GPU's power on the GPU server, now and after every reboot: run
# there as root from this directory. To undo: systemctl disable --now aura-gpu-power
set -euo pipefail
cd "$(dirname "$0")"
install -m 0644 gpu-power.service /etc/systemd/system/aura-gpu-power.service
systemctl daemon-reload
systemctl enable --now aura-gpu-power.service
nvidia-smi --query-gpu=power.limit,persistence_mode --format=csv,noheader

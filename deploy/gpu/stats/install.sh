#!/bin/bash
# Installs the GPU readings service on the GPU server: run there as root from
# this directory. It listens on the WireGuard address only (10.8.0.2:9400).
set -euo pipefail
cd "$(dirname "$0")"
install -d /opt/aura-gpu-stats
install -m 0755 gpu-stats.py /opt/aura-gpu-stats/gpu-stats.py
install -m 0644 gpu-stats.service /etc/systemd/system/aura-gpu-stats.service
systemctl daemon-reload
systemctl enable --now aura-gpu-stats.service
sleep 1
curl -fsS http://10.8.0.2:9400/

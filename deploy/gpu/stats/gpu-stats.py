#!/usr/bin/env python3
"""Tells the API how the GPU is doing: GET / returns nvidia-smi's readings as
JSON. Standard library only; it serves the WireGuard address alone, so only the
API server reaches it. Install: deploy/gpu/stats/install.sh."""
import json
import os
import subprocess
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

FIELDS = ["utilization.gpu", "utilization.memory", "memory.used", "memory.total",
          "power.draw", "power.limit", "temperature.gpu"]
KEYS = ["util", "mem_util", "mem_used_mib", "mem_total_mib", "power_w", "power_limit_w", "temp_c"]


def read():
    out = subprocess.run(
        ["nvidia-smi", "--query-gpu=" + ",".join(FIELDS), "--format=csv,noheader,nounits"],
        capture_output=True, text=True, timeout=5, check=True).stdout
    gpus = []
    for line in out.strip().splitlines():
        vals = [v.strip() for v in line.split(",")]
        gpus.append({k: (float(v) if v not in ("", "[N/A]") else None) for k, v in zip(KEYS, vals)})
    return {"gpus": gpus}


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/":
            self.send_error(404)
            return
        try:
            body, code = json.dumps(read()).encode(), 200
        except Exception as e:  # nvidia-smi missing or hung
            body, code = json.dumps({"error": str(e)}).encode(), 503
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    addr = os.environ.get("GPU_STATS_ADDR", "10.8.0.2")
    port = int(os.environ.get("GPU_STATS_PORT", "9400"))
    ThreadingHTTPServer((addr, port), Handler).serve_forever()

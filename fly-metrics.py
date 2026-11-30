#!/usr/bin/env python3
"""Print Fly.io Prometheus metrics for the cyou-cliproxyapi Machine as a table.

Usage: fly-metrics.py {summary|cpu|disk} [minutes] [step_seconds]

  summary  CPU, burst balance, memory, swap, request rate, and latency
  cpu      CPU time by mode (user, system, iowait, steal, ...), in cores
  disk     Disk throughput, busy time, and volume rate-limiter throttling

Defaults: the last 90 minutes in 300-second steps. Times print in the local
timezone (set TZ to change it). Authenticates with `fly auth token`.
"""

import json
import subprocess
import sys
import time
import urllib.parse
import urllib.request

ORG = "personal"
APP = 'app="cyou-cliproxyapi"'

QUERIES = {
    "summary": {
        "cpu_busy_cores": f'sum(rate(fly_instance_cpu{{{APP},mode!="idle"}}[2m]))/100',
        "cpu_steal_cores": f'sum(rate(fly_instance_cpu{{{APP},mode="steal"}}[2m]))/100',
        "cpu_throttle": f"sum(rate(fly_instance_cpu_throttle{{{APP}}}[2m]))",
        "cpu_balance": f"sum(fly_instance_cpu_balance{{{APP}}})",
        "cpu_baseline": f"sum(fly_instance_cpu_baseline{{{APP}}})",
        "load1": f'max(fly_instance_load_average{{{APP},minutes="1"}})',
        "mem_used_mb": f"sum(fly_instance_memory_mem_total{{{APP}}}-fly_instance_memory_mem_available{{{APP}}})/1048576",
        "mem_total_mb": f"sum(fly_instance_memory_mem_total{{{APP}}})/1048576",
        "swap_used_mb": f"sum(fly_instance_memory_swap_total{{{APP}}}-fly_instance_memory_swap_free{{{APP}}})/1048576",
        "mem_pressure": f"sum(rate(fly_instance_memory_pressure_some{{{APP}}}[2m]))",
        "concurrency": f"sum(fly_app_concurrency{{{APP}}})",
        "req_per_min": f"sum(rate(fly_app_http_responses_count{{{APP}}}[5m]))*60",
        "resp_p50_s": f"histogram_quantile(0.5, sum(rate(fly_app_http_response_time_seconds_bucket{{{APP}}}[5m])) by (le))",
        "resp_p95_s": f"histogram_quantile(0.95, sum(rate(fly_app_http_response_time_seconds_bucket{{{APP}}}[5m])) by (le))",
        "connect_p95_s": f"histogram_quantile(0.95, sum(rate(fly_app_connect_time_seconds_bucket{{{APP}}}[5m])) by (le))",
        "soft_limit": f"sum(increase(fly_app_soft_limit_reached_count{{{APP}}}[5m]))",
        "hard_limit": f"sum(increase(fly_app_hard_limit_reached_count{{{APP}}}[5m]))",
    },
    # One column per series label value (mode or device).
    "cpu": {"": f"sum by (mode) (rate(fly_instance_cpu{{{APP}}}[2m]))/100"},
    "disk": {
        "write_MBps": f"sum by (device) (rate(fly_instance_disk_sectors_written{{{APP}}}[5m]))*512/1e6",
        "read_MBps": f"sum by (device) (rate(fly_instance_disk_sectors_read{{{APP}}}[5m]))*512/1e6",
        "busy": f"sum by (device) (rate(fly_instance_disk_time_io{{{APP}}}[5m]))/1000",
        "throttled": f"sum(rate(fly_instance_block_rate_limiter_throttled_events{{{APP}}}[5m]))",
    },
}


def query_range(token, query, start, end, step):
    url = f"https://api.fly.io/prometheus/{ORG}/api/v1/query_range?" + urllib.parse.urlencode(
        {"query": query, "start": start, "end": end, "step": step}
    )
    request = urllib.request.Request(url, headers={"Authorization": "FlyV1 " + token})
    with urllib.request.urlopen(request) as response:
        return json.load(response)["data"]["result"]


def main():
    if len(sys.argv) < 2 or sys.argv[1] not in QUERIES:
        sys.exit(__doc__)
    view = sys.argv[1]
    minutes = int(sys.argv[2]) if len(sys.argv) > 2 else 90
    step = int(sys.argv[3]) if len(sys.argv) > 3 else 300
    token = subprocess.run(["fly", "auth", "token"], capture_output=True, text=True, check=True).stdout.strip()

    end = time.time()
    rows, columns = {}, []
    for name, query in QUERIES[view].items():
        for series in query_range(token, query, end - minutes * 60, end, step):
            label = series["metric"].get("mode") or series["metric"].get("device")
            column = ":".join(part for part in (name, label) if part)
            columns.append(column)
            for timestamp, value in series["values"]:
                rows.setdefault(int(timestamp), {})[column] = float(value)

    width = max([12] + [len(column) for column in columns])
    print("time  " + " ".join(f"{column:>{width}}" for column in columns))
    for timestamp in sorted(rows):
        values = " ".join(f"{rows[timestamp].get(column, float('nan')):{width}.3f}" for column in columns)
        print(time.strftime("%H:%M", time.localtime(timestamp)) + " " + values)


if __name__ == "__main__":
    main()

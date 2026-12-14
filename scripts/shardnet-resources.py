#!/usr/bin/env python3
"""Sample CPU, memory and network of every running shardnet member.

usage: shardnet-resources.py <network.json> <seconds> [interval] [out.json]

CPU is `ps` %CPU (100 = one core), memory is RSS. Network bytes per process
come from `nettop` on macOS; elsewhere they are reported as null. Prints a
summary and writes per-member averages and peaks as JSON (shard 04).
"""
import json
import os
import platform
import subprocess
import sys
import time


def members(path):
    layout = json.load(open(path))
    for s in layout["shards"]:
        for n in s["nodes"]:
            pidfile = os.path.join(n["directory"], "node.pid")
            try:
                pid = int(open(pidfile).read().strip())
                os.kill(pid, 0)
            except (OSError, ValueError):
                continue
            yield n["member"], pid


def ps(pids):
    out = subprocess.run(["ps", "-o", "pid=,pcpu=,rss=", "-p", ",".join(map(str, pids))],
                         capture_output=True, text=True).stdout
    res = {}
    for line in out.splitlines():
        pid, cpu, rss = line.split()
        res[int(pid)] = (float(cpu), int(rss) * 1024)
    return res


def net(pids):
    if platform.system() != "Darwin":
        return None
    out = subprocess.run(["nettop", "-P", "-L", "1", "-n", "-x", "-J", "bytes_in,bytes_out"],
                         capture_output=True, text=True).stdout
    res = {}
    for line in out.splitlines()[1:]:
        parts = line.strip().strip(",").split(",")
        if len(parts) != 3 or "." not in parts[0]:
            continue
        pid = int(parts[0].rsplit(".", 1)[1])
        if pid in pids:
            res[pid] = (int(parts[1]), int(parts[2]))
    return res


def main():
    path, seconds = sys.argv[1], float(sys.argv[2])
    interval = float(sys.argv[3]) if len(sys.argv) > 3 else 5
    out = sys.argv[4] if len(sys.argv) > 4 else ""
    nodes = dict(members(path))
    pids = set(nodes.values())
    if not pids:
        sys.exit("no running members")
    start, net0 = time.time(), net(pids)
    samples = {m: [] for m in nodes}
    while time.time() - start < seconds:
        cur = ps(pids)
        for m, pid in nodes.items():
            if pid in cur:
                samples[m].append(cur[pid])
        time.sleep(interval)
    elapsed, net1 = time.time() - start, net(pids)
    report = {"seconds": round(elapsed, 1), "cpus": os.cpu_count(), "members": {}}
    for m, pid in sorted(nodes.items()):
        s = samples[m]
        if not s:
            continue
        r = {"cpuAvg": round(sum(c for c, _ in s) / len(s), 1), "cpuMax": max(c for c, _ in s),
             "rssMaxMiB": round(max(r for _, r in s) / 2**20, 1)}
        if net0 is not None and pid in net0 and pid in net1:
            r["netInKiBps"] = round((net1[pid][0] - net0[pid][0]) / elapsed / 1024, 1)
            r["netOutKiBps"] = round((net1[pid][1] - net0[pid][1]) / elapsed / 1024, 1)
        report["members"][m] = r
        print(m, r)
    vals = list(report["members"].values())
    report["total"] = {"cpuAvg": round(sum(v["cpuAvg"] for v in vals), 1),
                       "rssMaxMiB": round(sum(v["rssMaxMiB"] for v in vals), 1)}
    print("total", report["total"])
    if out:
        json.dump(report, open(out, "w"), indent=2)


if __name__ == "__main__":
    main()

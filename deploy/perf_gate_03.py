"""Collect and summarize the predeclared hosted identical-binary control."""

import argparse
import csv
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import statistics
import subprocess
import sys
import tempfile
import time


BLOCKS = 12
ITERATIONS = 200
CASES = {
    "durable": ("^BenchmarkIncidentRuntimeAndStore$/^durable_synthetic_run$",
                "BenchmarkIncidentRuntimeAndStore/durable_synthetic_run-2"),
    "first": ("^BenchmarkReconciliation$/^first-verification$", "BenchmarkReconciliation/first-verification-2"),
    "near": ("^BenchmarkReconciliation$/^near-record-limit$", "BenchmarkReconciliation/near-record-limit-2"),
}
COUNTERS = (
    "/proc/stat", "/proc/meminfo", "/proc/diskstats", "/proc/pressure/cpu", "/proc/pressure/io",
    "/proc/pressure/memory", "/sys/fs/cgroup/cpu.stat", "/sys/fs/cgroup/io.stat", "/sys/fs/cgroup/memory.events",
)
TRACE_CALLS = ("fdatasync", "fsync", "pwrite64")
TRACE_ROW = re.compile(r"-(\d+)\s+\[\d+\].*?\s(\d+\.\d+):\s+sys_(?:(enter|exit)_(\w+):|(\w+)(\(|\s+->))")
GC_ROW = re.compile(r"^gc \d+ @[^\n]+?: ([\d.]+)\+[\d.]+\+([\d.]+) ms clock", re.M)
LAUNCH = "import os,sys; fd=int(sys.argv[1]); go=os.read(fd,1); os.close(fd); go or sys.exit(125); os.execv(sys.argv[2],sys.argv[2:])"


def sha256(path):
    with path.open("rb") as handle:
        return hashlib.file_digest(handle, "sha256").hexdigest()


def dump(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n", encoding="utf-8")


def command(argv):
    result = subprocess.run(argv, capture_output=True, text=True, timeout=20, check=False)
    return {"exit": result.returncode, "stdout": result.stdout, "stderr": result.stderr}


def snapshot():
    return {name: Path(name).read_text() for name in COUNTERS if Path(name).is_file()}


def counter_values(before, after, seconds):
    def cpu(source):
        return [int(x) for x in source["/proc/stat"].splitlines()[0].split()[1:9]]

    user, nice, system, idle, iowait, irq, softirq, steal = (b - a for a, b in zip(cpu(before), cpu(after)))
    ticks = sum((user, nice, system, idle, iowait, irq, softirq, steal))
    result = {"host_cpu_busy_pct": 100 * (user + nice + system + irq + softirq) / ticks,
              "host_iowait_pct": 100 * iowait / ticks, "host_steal_pct": 100 * steal / ticks} if ticks else {}
    for resource in ("cpu", "io", "memory"):
        path = f"/proc/pressure/{resource}"
        for scope in ("some", "full"):
            pattern = rf"^{scope} .* total=(\d+)$"
            start = re.search(pattern, before.get(path, ""), re.M)
            end = re.search(pattern, after.get(path, ""), re.M)
            if start and end:
                delta = int(end[1]) - int(start[1])
                result[f"{resource}_{scope}_us"] = delta
                result[f"{resource}_{scope}_pct_wall"] = delta / (seconds * 10000)
    return result


def trace_metrics(text):
    outstanding = {}
    durations = {name: [] for name in TRACE_CALLS}
    incomplete = 0
    for pid, instant, event, name, pretty_name, pretty_marker in TRACE_ROW.findall(text):
        if pretty_name:
            name = pretty_name
            event = "enter" if pretty_marker == "(" else "exit"
        if name not in durations:
            continue
        key = pid, name
        whole, fraction = instant.split(".")
        ns = int(whole) * 10**9 + int(fraction.ljust(9, "0")[:9])
        if event == "enter":
            if key in outstanding:
                incomplete += 1
            outstanding[key] = ns
        else:
            start = outstanding.pop(key, None)
            if start is None or start > ns:
                incomplete += 1
            else:
                durations[name].append(ns - start)
    result = {"trace_unpaired_events": incomplete + len(outstanding)}
    ring = re.search(r"entries-in-buffer/entries-written:\s*(\d+)\s*/\s*(\d+)", text)
    if ring:
        result["trace_lost_events"] = int(ring[2]) - int(ring[1])
    for name, values in durations.items():
        ordered = sorted(values)
        result[f"{name}_calls"] = len(ordered)
        result[f"{name}_total_ns"] = sum(ordered)
        if ordered:
            result[f"{name}_p50_ns"] = statistics.median(ordered)
            result[f"{name}_p95_ns"] = ordered[(95 * len(ordered) - 1) // 100]
    return result


class Trace:
    def __init__(self):
        self.root = f"/sys/kernel/tracing/instances/causalatch-aa-{os.getpid()}"

    def root_call(self, script, *args):
        return command(["sudo", "-n", "bash", "-ec", script, "perf-gate-03", self.root, *args])

    def setup(self):
        return self.root_call('''
            mountpoint -q /sys/kernel/tracing || mount -t tracefs tracefs /sys/kernel/tracing
            mkdir "$1"
            cd "$1"
            echo 0 > tracing_on
            echo mono > trace_clock
            echo 8192 > buffer_size_kb
            echo 1 > options/event-fork
            for syscall in fdatasync fsync pwrite64; do
              echo 1 > "events/syscalls/sys_enter_$syscall/enable"
              echo 1 > "events/syscalls/sys_exit_$syscall/enable"
            done
        ''')

    def arm(self, pid):
        return self.root_call('cd "$1"; echo 0 > tracing_on; : > trace; echo "$2" > set_event_pid; echo 1 > tracing_on', str(pid))

    def read(self):
        return self.root_call('cd "$1"; echo 0 > tracing_on; cat trace')

    def close(self):
        return self.root_call('if test -d "$1"; then echo 0 > "$1/tracing_on"; rmdir "$1"; fi')


def sample(args, folder, env, trace):
    folder.mkdir()
    read_pipe, write_pipe = os.pipe()
    with (folder / "stdout.txt").open("wb") as stdout, (folder / "stderr.txt").open("wb") as stderr:
        try:
            proc = subprocess.Popen([sys.executable, "-c", LAUNCH, str(read_pipe), *args], env=env,
                                    stdout=stdout, stderr=stderr, pass_fds=(read_pipe,), start_new_session=True)
        finally:
            os.close(read_pipe)
        arm = trace.arm(proc.pid) if trace else None
        before = snapshot()
        start = time.monotonic()
        try:
            os.write(write_pipe, b"1")
        finally:
            os.close(write_pipe)
        while True:
            pid, status, usage = os.wait4(proc.pid, os.WNOHANG)
            if pid:
                proc.returncode = os.waitstatus_to_exitcode(status)
                break
            if time.monotonic() - start > 180:
                os.killpg(proc.pid, signal.SIGKILL)
                _, status, usage = os.wait4(proc.pid, 0)
                proc.returncode = 124
                break
            time.sleep(0.01)
        elapsed = time.monotonic() - start
        after = snapshot()
    result = {"exit": proc.returncode, "process_wall_s": elapsed, "process_user_s": usage.ru_utime,
              "process_system_s": usage.ru_stime, "rss_kib": usage.ru_maxrss,
              "major_faults": usage.ru_majflt, "minor_faults": usage.ru_minflt,
              "context_switches_voluntary": usage.ru_nvcsw, "context_switches_involuntary": usage.ru_nivcsw}
    result.update(counter_values(before, after, elapsed))
    dump(folder / "host-before.json", before)
    dump(folder / "host-after.json", after)
    if trace:
        dump(folder / "trace-arm.json", arm)
        output = trace.read()
        with gzip.open(folder / "syscalls.trace.gz", "wt", encoding="utf-8") as file:
            file.write(output["stdout"])
        result["trace_ok"] = arm["exit"] == output["exit"] == 0
        if result["trace_ok"]:
            result.update(trace_metrics(output["stdout"]))
        else:
            dump(folder / "trace-read-error.json", output)
    return result


def order_for(draw, block):
    return ("A", "B") if (draw + block) % 2 == 0 else ("B", "A")


def collect(binary, out, draw):
    out.mkdir(parents=True, exist_ok=True)
    expected = (binary.parent / "executable.sha256").read_text().split()[0]
    expected_model = re.search(r"^model name\s*:\s*(.+)$", Path("/proc/cpuinfo").read_text(), re.M)
    env = dict(os.environ, GOMAXPROCS="2", GOWORK="off", GODEBUG="gctrace=1")
    metadata = {"draw": draw, "sha256": expected, "GOMAXPROCS": 2, "GODEBUG": env["GODEBUG"],
                "blocks": BLOCKS, "iterations": ITERATIONS, "image": os.environ.get("ImageOS"),
                "image_version": os.environ.get("ImageVersion"), "architecture": os.uname().machine,
                "cpu_model": expected_model[1] if expected_model else None, "kernel": os.uname().release,
                "cpus_available": sorted(os.sched_getaffinity(0)),
                "orders": [order_for(draw, n) for n in range(1, BLOCKS + 1)],
                "system": {"lsblk": command(["lsblk", "-bJ", "-o", "NAME,MAJ:MIN,TYPE,SIZE,ROTA,MODEL,FSTYPE,MOUNTPOINTS"]),
                           "findmnt_tmp": command(["findmnt", "-J", "-T", "/tmp"]),
                           "df_tmp": command(["df", "-T", "-B1", "/tmp"]), "os_release": Path("/etc/os-release").read_text()}}
    dump(out / "environment.json", metadata)
    trace = Trace()
    try:
        setup = trace.setup()
        dump(out / "trace-setup.json", setup)
        active_trace = trace if setup["exit"] == 0 else None
        if active_trace:
            check = ('import os,tempfile,threading; f=tempfile.TemporaryFile(dir="/tmp"); fd=f.fileno(); '
                     't=threading.Thread(target=lambda:(os.pwrite(fd,b"a",0),os.fdatasync(fd),os.fsync(fd))); '
                     't.start(); t.join()')
            probe = sample([sys.executable, "-c", check], out / "trace-probe", env, trace)
            dump(out / "trace-probe.json", probe)
            if not all(probe.get(k) == 1 for k in ("fdatasync_calls", "fsync_calls", "pwrite64_calls")):
                active_trace = None
        with (out / "measurements.jsonl").open("x", encoding="utf-8") as rows:
            for block in range(1, BLOCKS + 1):
                observed = sha256(binary)
                if observed != expected:
                    raise RuntimeError(f"benchmark binary changed before block {block}: {observed}")
                for case, (selector, benchmark) in CASES.items():
                    for position, label in enumerate(order_for(draw, block), 1):
                        folder = out / f"{block:02d}-{case}-{position}-{label}"
                        args = [str(binary), "-test.run=^$", f"-test.bench={selector}", "-test.benchmem",
                                f"-test.benchtime={ITERATIONS}x"]
                        with tempfile.TemporaryDirectory(prefix="causalatch-hosted-aa-", dir="/tmp") as tmp:
                            row = sample(args, folder, env | {"TMPDIR": tmp}, active_trace)
                        row.update(draw=draw, block=block, case=case, position=position, label=label,
                                   executable_sha256=observed, directory=folder.name)
                        stdout = (folder / "stdout.txt").read_text()
                        stderr = (folder / "stderr.txt").read_text()
                        measured = re.findall(rf"^{re.escape(benchmark)}\s+(\d+)\s+(\d+) ns/op\s+(\d+) B/op\s+(\d+) allocs/op", stdout, re.M)
                        row["valid"] = row["exit"] == 0 and "PASS" in stdout.splitlines() and len(measured) == 1 and int(measured[0][0]) == ITERATIONS
                        if measured:
                            row.update(zip(("iterations", "ns_op", "B_op", "allocs_op"), map(int, measured[0])))
                        gc = GC_ROW.findall(stderr)
                        row.update(gc_cycles=len(gc), gc_stw_ms=sum(float(a) + float(b) for a, b in gc))
                        rows.write(json.dumps(row) + "\n")
                        rows.flush()
                        print(f"draw {draw} block {block:02d} {case} {label} valid={row['valid']} trace={row.get('trace_ok', False)}", flush=True)
    finally:
        dump(out / "trace-close.json", trace.close())
    result = summarize([out], out)
    return 0 if result == BLOCKS * len(CASES) else 1


def csv_output(path, rows):
    fields = list(dict.fromkeys(key for row in rows for key in row))
    with path.open("w", encoding="utf-8", newline="") as file:
        writer = csv.DictWriter(file, fields)
        writer.writeheader()
        writer.writerows(rows)


def ranks(values):
    ordered = sorted(values)
    return [(ordered.index(v) + len(ordered) - 1 - ordered[::-1].index(v)) / 2 for v in values]


def summarize(inputs, out):
    rows = [json.loads(line) for folder in inputs for line in (folder / "measurements.jsonl").read_text().splitlines()]
    assert len({(r["draw"], r["block"], r["case"], r["label"]) for r in rows}) == len(rows)
    csv_output(out / "measurements.csv", rows)
    pairs = []
    summaries = []
    for draw in sorted({row["draw"] for row in rows}):
        for case in CASES:
            group = [r for r in rows if r["draw"] == draw and r["case"] == case]
            valid_pairs = []
            for block in range(1, BLOCKS + 1):
                sample_rows = {r["label"]: r for r in group if r["block"] == block}
                if set(sample_rows) != {"A", "B"}:
                    continue
                a, b = sample_rows["A"], sample_rows["B"]
                pair = {"draw": draw, "case": case, "block": block, "first": order_for(draw, block)[0],
                        "valid": a["valid"] and b["valid"], "A_ns_op": a.get("ns_op"), "B_ns_op": b.get("ns_op")}
                if pair["valid"]:
                    assert a["executable_sha256"] == b["executable_sha256"]
                    assert (a["position"], b["position"]) == ((1, 2) if pair["first"] == "A" else (2, 1))
                    pair["B_vs_A_pct"] = 100 * (b["ns_op"] / a["ns_op"] - 1)
                    pair["slower_vs_faster_pct"] = 100 * (max(a["ns_op"], b["ns_op"]) / min(a["ns_op"], b["ns_op"]) - 1)
                    for key in ("cpu_some_pct_wall", "io_some_pct_wall", "memory_some_pct_wall", "host_iowait_pct", "host_steal_pct"):
                        if key in a and key in b:
                            pair[f"B_minus_A_{key}"] = b[key] - a[key]
                    valid_pairs.append(pair)
                pairs.append(pair)
            if not valid_pairs:
                continue
            deltas = sorted(p["B_vs_A_pct"] for p in valid_pairs)
            med = statistics.median(deltas)
            stats = {"draw": draw, "case": case, "pairs": len(deltas), "B_vs_A_median_pct": med,
                     "B_vs_A_mad_pct": statistics.median(abs(d - med) for d in deltas),
                     "B_vs_A_min_pct": deltas[0], "B_vs_A_max_pct": deltas[-1],
                     "either_direction_over_10": sum(max(p["A_ns_op"], p["B_ns_op"]) * 10 > min(p["A_ns_op"], p["B_ns_op"]) * 11 for p in valid_pairs)}
            if len(deltas) == 12:
                stats.update(nominal_96_14pct_median_interval_low=deltas[2], nominal_96_14pct_median_interval_high=deltas[9])
            for label in ("A", "B"):
                values = [r for r in group if r["valid"] and r["label"] == label]
                for key in ("ns_op", "B_op", "allocs_op", "process_user_s", "process_system_s", "gc_cycles", "gc_stw_ms",
                            "fdatasync_calls", "fdatasync_total_ns", "pwrite64_p95_ns"):
                    observations = [r[key] for r in values if key in r]
                    if observations:
                        stats[f"{label}_median_{key}"] = statistics.median(observations)
            for key in ("cpu_some_pct_wall", "io_some_pct_wall", "host_iowait_pct", "host_steal_pct", "memory_some_pct_wall"):
                matched = [(p["B_vs_A_pct"], p[f"B_minus_A_{key}"]) for p in valid_pairs if f"B_minus_A_{key}" in p]
                if len(matched) >= 3:
                    x, y = zip(*matched)
                    if len(set(x)) > 1 and len(set(y)) > 1:
                        stats[f"spearman_delta_vs_{key}"] = statistics.correlation(ranks(x), ranks(y))
            summaries.append(stats)
    csv_output(out / "matched-pairs.csv", pairs)
    dump(out / "summary.json", summaries)
    return sum(p["valid"] for p in pairs)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="mode", required=True)
    collect_args = sub.add_parser("collect")
    collect_args.add_argument("binary", type=Path)
    collect_args.add_argument("out", type=Path)
    collect_args.add_argument("--draw", type=int, choices=(1, 2, 3), required=True)
    report_args = sub.add_parser("summarize")
    report_args.add_argument("out", type=Path)
    report_args.add_argument("inputs", type=Path, nargs="+")
    args = parser.parse_args()
    if args.mode == "collect":
        return collect(args.binary.resolve(), args.out.resolve(), args.draw)
    args.out.mkdir(parents=True, exist_ok=True)
    print(f"Valid pairs: {summarize(args.inputs, args.out)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())

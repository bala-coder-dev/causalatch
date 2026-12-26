"""Measure local investigation latency while the real runtime CLI writes."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import json
from pathlib import Path
import socket
import subprocess
import tempfile
import time


def summary(values):
    ordered = sorted(values)
    return {f"p{p}_ms": round(1000 * ordered[(len(ordered) * p - 1) // 100], 3)
            for p in (50, 95, 99)} if ordered else {}


def trial(binary, duration, sustained):
    with tempfile.TemporaryDirectory(prefix="causalatch-contention-") as temp:
        path = Path(temp) / "runtime.db"
        command = [binary, "-db", str(path)]
        seed = subprocess.run(command, check=True, capture_output=True, timeout=10)
        incident = json.loads(seed.stdout)["replay"]["id"]
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            port = listener.getsockname()[1]
        endpoint = "/api/v1/incidents/" + incident
        server = subprocess.Popen(command + ["-listen", f"127.0.0.1:{port}"])
        try:
            def poll(connection):
                start = time.perf_counter()
                connection.request("GET", endpoint)
                response = connection.getresponse()
                body = response.read()
                if response.status == 200:
                    evidence = json.loads(body)
                    if evidence["runId"] != incident or evidence["ticketVersion"] != 2:
                        raise ValueError("investigation returned different authoritative evidence")
                return response.status, time.perf_counter() - start

            warmup = time.monotonic() + 10
            while True:
                try:
                    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
                    try:
                        if poll(connection)[0] == 200:
                            break
                    finally:
                        connection.close()
                except OSError:
                    if time.monotonic() >= warmup or server.poll() is not None:
                        raise
                if time.monotonic() >= warmup:
                    raise RuntimeError("investigation failed readiness")
                time.sleep(0.02)

            start = time.monotonic()
            stop = start + duration

            def readers(offset):
                connection = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
                samples = []
                try:
                    time.sleep(offset)
                    while time.monotonic() < stop:
                        samples.append(poll(connection))
                        time.sleep(0.04)
                finally:
                    connection.close()
                return samples

            def writes():
                timings = []
                while not timings or (sustained and time.monotonic() < stop):
                    started = time.perf_counter()
                    result = subprocess.run(command, check=True, capture_output=True, timeout=10)
                    if json.loads(result.stdout)["ticketVersion"] != 2:
                        raise ValueError("writer did not verify the new ticket version")
                    timings.append(time.perf_counter() - started)
                return timings

            with ThreadPoolExecutor(max_workers=5) as pool:
                writer = pool.submit(writes)
                workers = [pool.submit(readers, i * 0.01) for i in range(4)]
                reads = [sample for worker in workers for sample in worker.result()]
                timings = writer.result()
            statuses = {status: sum(code == status for code, _ in reads) for status in sorted({code for code, _ in reads})}
            return {"seconds": duration, "statuses": statuses,
                    "availability_pct": round(100 * statuses.get(200, 0) / len(reads), 3),
                    "reads": summary([elapsed for _, elapsed in reads]),
                    "reads_per_second": round(len(reads) / duration, 2),
                    "writes": summary(timings), "writer_runs": len(timings),
                    "file_bytes": path.stat().st_size}
        finally:
            server.terminate()
            server.wait(timeout=10)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, type=lambda value: str(Path(value).resolve()))
    parser.add_argument("--baseline", type=lambda value: str(Path(value).resolve()))
    parser.add_argument("--sustained-seconds", type=int, default=12)
    parser.add_argument("--trials", type=int, default=3)
    args = parser.parse_args()
    if args.trials < 1 or args.sustained_seconds < 2:
        parser.error("use at least one trial and two sustained seconds")
    revisions = [("candidate", args.binary)]
    if args.baseline:
        revisions.insert(0, ("baseline", args.baseline))
    for number in range(1, args.trials + 1):
        for label, duration, sustained in (("single", 2, False), ("sustained", args.sustained_seconds, True)):
            for revision, binary in (revisions if number % 2 else reversed(revisions)):
                print(json.dumps({"trial": number, "workload": label, "revision": revision,
                                  **trial(binary, duration, sustained)}), flush=True)


if __name__ == "__main__":
    main()

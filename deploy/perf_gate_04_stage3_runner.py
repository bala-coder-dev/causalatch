"""Guarded PERF-GATE-04 Stage 3 supervisor. Importing this module never runs benchmarks."""
import argparse, hashlib, json, os, shutil, signal, subprocess, sys, time
from pathlib import Path

GIB=1024**3
PREFIX="perf-gate-04-stage3-launch-"
MIN_FREE=GIB
DEADLINE=270*60

def launch_authorized(env):
    sha=env.get("GITHUB_SHA","")
    tag=env.get("GITHUB_REF_NAME","")
    return (env.get("GITHUB_REF","")=="refs/tags/"+tag and tag==PREFIX+sha
            and len(sha)==40 and env.get("GITHUB_RUN_ATTEMPT")=="1")

def sha256(path):
    h=hashlib.sha256()
    with Path(path).open("rb") as f:
        for chunk in iter(lambda:f.read(1024*1024),b""): h.update(chunk)
    return h.hexdigest()

def mount_identity(path):
    p=subprocess.run(["findmnt","--json","--target",str(path),"--output","TARGET,SOURCE,FSTYPE,OPTIONS"],
                     check=True,capture_output=True,text=True,timeout=10)
    rows=json.loads(p.stdout)["filesystems"]
    if len(rows)!=1: raise ValueError("scratch mount is not uniquely identifiable")
    return {k:rows[0][k] for k in ("target","source","fstype","options")}

def pressure_snapshot():
    stat=Path("/proc/stat").read_text().splitlines()[0].split()
    if stat[0]!="cpu" or len(stat)<9: raise ValueError("missing CPU counters")
    pressure={}
    for resource in ("cpu","io","memory"):
        rows={}
        for line in Path("/proc/pressure",resource).read_text().splitlines():
            f=line.split(); vals=dict(x.split("=",1) for x in f[1:]); rows[f[0]]=int(vals["total"])
        if set(rows)!={"some","full"}: raise ValueError("missing pressure counters")
        pressure[resource]=rows
    return time.monotonic_ns(),[int(x) for x in stat[1:9]],pressure

def pressure_delta(a,b):
    elapsed=(b[0]-a[0])/1000
    if elapsed<=0: raise ValueError("invalid pressure interval")
    out={}
    for r,rows in b[2].items():
        for k,v in rows.items():
            d=v-a[2][r][k]
            if d<0: raise ValueError("pressure counter regressed")
            out[f"{r}_{k}_pct"]=100*d/elapsed
    ticks=[y-x for x,y in zip(a[1],b[1],strict=True)]
    if min(ticks)<0 or sum(ticks)<=0: raise ValueError("invalid CPU ticks")
    total=sum(ticks)
    out["cpu_busy_pct"]=100*(total-sum(ticks[i] for i in (3,4,7)))/total
    out["cpu_iowait_pct"]=100*ticks[4]/total
    out["cpu_steal_pct"]=100*ticks[7]/total
    return out

def preflight(scratch,evidence,sleeper=time.sleep):
    scratch=Path(scratch).resolve(); evidence=Path(evidence).resolve()
    evidence.mkdir(parents=True,exist_ok=True)
    if not scratch.is_dir(): raise ValueError("scratch directory missing")
    mem={k:int(v.split()[0])*1024 for k,v in
         (line.split(":",1) for line in Path("/proc/meminfo").read_text().splitlines())}
    cpus=sorted(os.sched_getaffinity(0)); st=os.statvfs(scratch)
    free=st.f_bavail*st.f_frsize
    if len(cpus)<2 or mem["MemTotal"]<8*GIB or mem["MemAvailable"]<6*GIB:
        raise ValueError("CPU or memory minimum not met")
    if free<8*GIB or st.f_favail<100000: raise ValueError("scratch capacity/inode minimum not met")
    mount=mount_identity(scratch)
    if mount["fstype"] not in ("ext4","xfs"): raise ValueError("scratch must use ext4 or xfs")
    limits={"cpu_busy_pct":20,"cpu_steal_pct":2,"cpu_iowait_pct":5,
            "io_full_pct":5,"memory_full_pct":1}
    samples=[]; before=pressure_snapshot()
    for _ in range(3):
        sleeper(5); after=pressure_snapshot(); sample=pressure_delta(before,after)
        samples.append(sample); before=after
    if any(s[k]>v for s in samples for k,v in limits.items()): raise ValueError("idle resource guard failed")
    result={"cpu_affinity":cpus,"memory_total_bytes":mem["MemTotal"],
            "memory_available_bytes":mem["MemAvailable"],"scratch":str(scratch),
            "scratch_free_bytes":free,"scratch_free_inodes":st.f_favail,
            "mount":mount,"idle_limits_pct":limits,"idle_samples":samples,
            "production_qualification":False}
    (evidence/"preflight.json").write_text(json.dumps(result,indent=2,sort_keys=True)+"\n")
    return result

def oom_count():
    p=Path("/sys/fs/cgroup/memory.events")
    if not p.exists(): return None
    return int(dict(line.split() for line in p.read_text().splitlines()).get("oom_kill","0"))

def run_collector(command,evidence,scratch,timeout=DEADLINE,popen=subprocess.Popen,clock=time.monotonic,sleeper=time.sleep):
    evidence=Path(evidence); scratch=Path(scratch).resolve()
    mount=mount_identity(scratch); oom=oom_count(); start=clock(); reason=None
    with (evidence/"collector.stdout.log").open("xb") as out,(evidence/"collector.stderr.log").open("xb") as err:
        child=popen(command,stdout=out,stderr=err,start_new_session=True)
        while child.poll() is None:
            if clock()-start>timeout: reason="270-minute collector deadline exceeded"
            elif mount_identity(scratch)!=mount: reason="scratch mount changed"
            elif shutil.disk_usage(scratch).free<MIN_FREE: reason="scratch free space below 1 GiB"
            elif oom is not None and oom_count()!=oom: reason="cgroup OOM kill detected"
            if reason:
                try: os.killpg(child.pid,signal.SIGTERM)
                except ProcessLookupError: pass
                try: child.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    try: os.killpg(child.pid,signal.SIGKILL)
                    except ProcessLookupError: pass
                    child.wait()
                break
            sleeper(5)
        status=child.wait()
    receipt={"exit_code":status,"elapsed_seconds":clock()-start,"abort_reason":reason,
             "partial_logs_preserved":True}
    (evidence/"supervisor.json").write_text(json.dumps(receipt,indent=2,sort_keys=True)+"\n")
    if reason: raise RuntimeError(reason)
    if status: raise RuntimeError(f"collector exited {status}")
    return receipt

def make_manifest(root):
    root=Path(root); rows=[]
    for p in sorted(x for x in root.rglob("*") if x.is_file() and x.name!="SHA256SUMS"):
        rows.append(f"{sha256(p)}  {p.relative_to(root).as_posix()}")
    (root/"SHA256SUMS").write_text("\n".join(rows)+"\n")
    return len(rows)

def verify_manifest(root):
    root=Path(root); seen=set()
    for line in (root/"SHA256SUMS").read_text().splitlines():
        digest,rel=line.split("  ",1); p=Path(rel)
        if len(digest)!=64 or p.is_absolute() or ".." in p.parts or rel in seen:
            raise ValueError("invalid manifest entry")
        seen.add(rel)
        if not (root/p).is_file() or sha256(root/p)!=digest: raise ValueError("evidence hash mismatch")
    actual={p.relative_to(root).as_posix() for p in root.rglob("*") if p.is_file() and p.name!="SHA256SUMS"}
    if actual!=seen: raise ValueError("manifest does not cover evidence exactly")
    return len(seen)

def main():
    ap=argparse.ArgumentParser(); sub=ap.add_subparsers(dest="cmd",required=True)
    gate=sub.add_parser("check-launch"); pf=sub.add_parser("preflight")
    pf.add_argument("--scratch",required=True); pf.add_argument("--evidence",required=True)
    run=sub.add_parser("run"); run.add_argument("--seed",type=int,required=True)
    run.add_argument("--scratch",required=True); run.add_argument("--evidence",required=True)
    run.add_argument("--window-seconds",type=int,default=300)
    a=ap.parse_args()
    try:
        if a.cmd=="check-launch":
            if not launch_authorized(os.environ): raise ValueError("one-use launch tag rejected")
            print("Launch tag valid; no work started."); return 0
        if a.cmd=="preflight":
            preflight(a.scratch,a.evidence); print("Preflight passed; no plan or samples created."); return 0
        if not launch_authorized(os.environ): raise ValueError("campaign launch gate rejected")
        if not 0<=a.seed<2**64: raise ValueError("seed outside uint64")
        root=Path(a.evidence).resolve(); root.mkdir(parents=True,exist_ok=False)
        preflight(a.scratch,root)
        plan=root/"plan.json"
        subprocess.run([sys.executable,"deploy/perf_shadow.py","plan","--seed",str(a.seed),
                        "--window-seconds",str(a.window_seconds),"--out",str(plan)],check=True,timeout=30)
        (root/"plan.sha256").write_text(sha256(plan)+"\n")
        run_collector([sys.executable,"deploy/perf_shadow.py","collect","--plan",str(plan),
                       "--out",str(root/"collection")],root,a.scratch)
        subprocess.run([sys.executable,"deploy/perf_shadow.py","evaluate","--input",str(root/"collection"),
                        "--out",str(root/"report.json"),"--markdown",str(root/"report.md")],check=True,timeout=900)
        report=json.loads((root/"report.json").read_text())
        if report.get("production_qualification") is not False or report.get("metric_count")!=60:
            raise ValueError("shadow report contract failed")
        make_manifest(root); verify_manifest(root)
    except (OSError,ValueError,RuntimeError,subprocess.SubprocessError,KeyError) as e:
        print(f"Stage 3 supervisor: {e}",file=sys.stderr); return 1
    return 0

if __name__=="__main__": raise SystemExit(main())

"""Guarded PERF-GATE-04 Stage 3 supervisor. Importing this module never runs benchmarks."""
import argparse, hashlib, json, os, re, shutil, signal, subprocess, sys, tempfile, time
from contextlib import contextmanager
from pathlib import Path

from perf_gate_04_launch_ledger import GitHubLedger, Launch, PREFIX, launch_authorized, verify

GIB=1024**3
MIN_FREE=GIB
DEADLINE=270*60
GRACE=10

def sha256(path):
    h=hashlib.sha256()
    with Path(path).open("rb") as f:
        for chunk in iter(lambda:f.read(1024*1024),b""): h.update(chunk)
    return h.hexdigest()

def mount_identity(path):
    p=subprocess.run(["findmnt","--json","--target",str(path),"--output","ID,MAJ:MIN,TARGET,SOURCE,FSTYPE,OPTIONS"],
                     check=True,capture_output=True,text=True,timeout=10)
    rows=json.loads(p.stdout)["filesystems"]
    if len(rows)!=1: raise ValueError("scratch mount is not uniquely identifiable")
    return {k:rows[0][k] for k in ("id","maj:min","target","source","fstype","options")}

def mount_points():
    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        target=line.split()[4]
        yield Path(re.sub(r"\\([0-7]{3})",lambda match:chr(int(match[1],8)),target))

class Scratch:
    def __init__(self, path):
        self.root=Path(path).resolve(strict=True)
        if not self.root.is_dir():
            raise ValueError("scratch directory missing")
        self.mount=mount_identity(self.root)
        if self.mount["fstype"] not in ("ext4","xfs"):
            raise ValueError("scratch must use ext4 or xfs")

    def check(self, path):
        path=Path(path).resolve()
        if not path.is_relative_to(self.root):
            raise ValueError("path escapes monitored scratch")
        existing=path
        while not existing.exists():
            existing=existing.parent
        if mount_identity(existing)!=self.mount:
            raise ValueError(f"scratch mount changed or differs for {path}")
        return path

    def verify_preflight(self, receipt):
        data=json.loads(self.check(receipt).read_text())
        if data["scratch"]!=str(self.root) or data["mount"]!=self.mount:
            raise ValueError("scratch mount identity differs from workflow preflight")

    def check_submounts(self, *roots):
        for mount in mount_points():
            if any(mount!=root and mount.is_relative_to(root) for root in roots):
                raise ValueError(f"scratch mount changed: unexpected nested mount at {mount}")

    @property
    def go_cache(self):
        return self.root / "stage3-go-cache"

    @contextmanager
    def temporary_environment(self, evidence):
        self.check(evidence)
        self.check(self.root)
        temporary=self.check(tempfile.mkdtemp(prefix="stage3-tmp-",dir=self.root))
        for path in (self.go_cache, self.go_cache/"build", self.go_cache/"modules"):
            if path.is_symlink():
                raise ValueError("Go cache directory cannot be a symlink")
            self.check(path).mkdir(mode=0o700,exist_ok=True)
            self.check(path)
        self.check_submounts(self.go_cache)
        env=dict(os.environ,TMPDIR=str(temporary),TMP=str(temporary),TEMP=str(temporary),
                 GOTMPDIR=str(temporary),GOCACHE=str(self.go_cache/"build"),
                 GOMODCACHE=str(self.go_cache/"modules"))
        # This root belongs to the disposable runner. Leave it in place on failure
        # so a changed mount is never recursively cleaned by this supervisor.
        yield temporary,env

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
    evidence=scratch.check(evidence)
    evidence.mkdir(parents=True,exist_ok=True)
    scratch.check(evidence)
    mem={k:int(v.split()[0])*1024 for k,v in
         (line.split(":",1) for line in Path("/proc/meminfo").read_text().splitlines())}
    cpus=sorted(os.sched_getaffinity(0)); st=os.statvfs(scratch.root)
    free=st.f_bavail*st.f_frsize
    if len(cpus)<2 or mem["MemTotal"]<8*GIB or mem["MemAvailable"]<6*GIB:
        raise ValueError("CPU or memory minimum not met")
    if free<8*GIB or st.f_favail<100000: raise ValueError("scratch capacity/inode minimum not met")
    limits={"cpu_busy_pct":20,"cpu_steal_pct":2,"cpu_iowait_pct":5,
            "io_full_pct":5,"memory_full_pct":1}
    samples=[]; before=pressure_snapshot()
    for _ in range(3):
        sleeper(5); after=pressure_snapshot(); sample=pressure_delta(before,after)
        samples.append(sample); before=after
    scratch.check(scratch.root)
    scratch.check(evidence)
    if any(s[k]>v for s in samples for k,v in limits.items()): raise ValueError("idle resource guard failed")
    result={"cpu_affinity":cpus,"memory_total_bytes":mem["MemTotal"],
            "memory_available_bytes":mem["MemAvailable"],"scratch":str(scratch.root),
            "scratch_free_bytes":free,"scratch_free_inodes":st.f_favail,
            "mount":scratch.mount,"idle_limits_pct":limits,"idle_samples":samples,
            "production_qualification":False}
    (evidence/"preflight.json").write_text(json.dumps(result,indent=2,sort_keys=True)+"\n")
    return result

def oom_count():
    for line in Path("/proc/self/cgroup").read_text().splitlines():
        if line.startswith("0::/"):
            group=Path("/sys/fs/cgroup")/line.removeprefix("0::/")
            events=dict(row.split() for row in (group/"memory.events").read_text().splitlines())
            return int(events["oom"]),int(events["oom_kill"])
    raise ValueError("missing cgroup v2 memory event counters")

@contextmanager
def deferred_interruptions():
    previous={}
    interrupted=[]

    def remember(signum, _frame):
        interrupted.append(signum)

    try:
        for name in ("SIGINT","SIGTERM","SIGHUP"):
            signum=getattr(signal,name,None)
            if signum is not None:
                previous[signum]=signal.signal(signum,remember)
        yield interrupted
    finally:
        for signum,handler in previous.items():
            signal.signal(signum,handler)

def signal_group(pid,signum):
    try:
        os.killpg(pid,signum)
    except ProcessLookupError:
        return False
    return True

def stop_collector(child,clock,sleeper):
    try:
        signal_group(child.pid,signal.SIGTERM)
        until=clock()+GRACE
        try:
            child.wait(timeout=max(0,until-clock()))
        except subprocess.TimeoutExpired:
            pass
        # Children can survive the leader's exit. Use the original group ID
        # throughout the grace period, even after wait() has reaped the leader.
        while signal_group(child.pid,0):
            remaining=until-clock()
            if remaining<=0:
                signal_group(child.pid,signal.SIGKILL)
                break
            sleeper(min(0.1,remaining))
    except BaseException:
        signal_group(child.pid,signal.SIGKILL)
        raise
    finally:
        child.wait()

def guard_storage(scratch,evidence,temporary):
    for path in (scratch.root,evidence,evidence/"collection",temporary,scratch.go_cache):
        scratch.check(path)
    scratch.check_submounts(evidence,temporary,scratch.go_cache)
    if shutil.disk_usage(scratch.root).free<MIN_FREE:
        raise RuntimeError("scratch free space below 1 GiB")
    if os.statvfs(scratch.root).f_favail==0:
        raise RuntimeError("scratch inodes exhausted")

def run_collector(command,evidence,scratch,timeout=DEADLINE,popen=subprocess.Popen,clock=time.monotonic,sleeper=time.sleep):
    evidence=Path(evidence)
    child=None
    status=None
    failure=None
    errors=[]
    receipt=None
    start=time.monotonic()
    with deferred_interruptions() as interrupted:
        try:
            with scratch.temporary_environment(evidence) as (temporary,env):
                guard_storage(scratch,evidence,temporary)
                oom=oom_count()
                deadline=clock()+timeout
                with (evidence/"collector.stdout.log").open("xb") as out, (evidence/"collector.stderr.log").open("xb") as err:
                    if interrupted:
                        raise RuntimeError(f"collector supervisor interrupted by signal {interrupted[0]}")
                    child=popen(command,stdout=out,stderr=err,env=env,start_new_session=True)
                    while True:
                        if interrupted:
                            raise RuntimeError(f"collector supervisor interrupted by signal {interrupted[0]}")
                        if clock()>=deadline:
                            raise RuntimeError(f"collector deadline exceeded ({timeout} seconds)")
                        guard_storage(scratch,evidence,temporary)
                        if oom_count()!=oom:
                            raise RuntimeError("cgroup OOM counter changed")
                        if child.poll() is not None:
                            status=child.wait()
                            if status:
                                raise RuntimeError(f"collector exited {status}")
                            if signal_group(child.pid,0):
                                raise RuntimeError("collector exited with subprocesses still running")
                            break
                        sleeper(min(5,max(0,deadline-clock())))
        except BaseException as exc:
            failure=exc
            if child is not None:
                try:
                    stop_collector(child,clock,sleeper)
                except BaseException as cleanup_error:
                    errors.append(f"process cleanup: {cleanup_error}")
                status=child.returncode
        finally:
            if failure is None and interrupted:
                failure=RuntimeError(f"collector supervisor interrupted by signal {interrupted[0]}")
            receipt={"exit_code":status,"elapsed_seconds":time.monotonic()-start,
                     "abort_reason":f"{type(failure).__name__}: {failure}" if failure else None,
                     "cleanup_errors":errors,
                     "partial_logs_preserved":all((evidence/name).is_file() for name in
                                                  ("collector.stdout.log","collector.stderr.log"))}
            try:
                scratch.check(evidence)
                with (evidence/"supervisor.json").open("x") as output:
                    output.write(json.dumps(receipt,indent=2,sort_keys=True)+"\n")
            except Exception as exc:
                print(f"Could not preserve supervisor receipt: {exc}",file=sys.stderr)
                if failure is None:
                    raise
    if failure is None and interrupted:
        failure=RuntimeError(f"collector supervisor interrupted by signal {interrupted[0]}")
    if failure is not None:
        for error in errors:
            failure.add_note(error)
        raise failure
    return receipt

def evidence_files(root):
    for path in sorted(root.rglob("*")):
        if path.is_symlink() or not (path.is_file() or path.is_dir()):
            raise ValueError(f"invalid evidence file type: {path}")
        if path.is_file() and path != root/"SHA256SUMS":
            yield path


def make_manifest(root):
    root=Path(root); rows=[]
    for p in evidence_files(root):
        rows.append(f"{sha256(p)}  {p.relative_to(root).as_posix()}")
    with (root/"SHA256SUMS").open("x",encoding="utf-8") as manifest:
        manifest.write("\n".join(rows)+"\n")
    return len(rows)

def verify_manifest(root):
    root=Path(root); seen=set()
    actual={p.relative_to(root).as_posix() for p in evidence_files(root)}
    for line in (root/"SHA256SUMS").read_text(encoding="utf-8").splitlines():
        digest,rel=line.split("  ",1); p=Path(rel)
        if not re.fullmatch(r"[0-9a-f]{64}",digest) or p.is_absolute() or ".." in p.parts or rel in seen:
            raise ValueError("invalid manifest entry")
        seen.add(rel)
        if rel not in actual or sha256(root/p)!=digest: raise ValueError("evidence hash mismatch")
    if actual!=seen: raise ValueError("manifest does not cover evidence exactly")
    return len(seen)

def seal_evidence(scratch,evidence):
    if Path(evidence).is_symlink():
        raise ValueError("evidence directory cannot be a symlink")
    evidence=scratch.check(evidence)
    scratch.check_submounts(evidence)
    scratch.verify_preflight(evidence/"preflight.json")
    make_manifest(evidence)
    count=verify_manifest(evidence)
    scratch.check_submounts(evidence)
    scratch.verify_preflight(evidence/"preflight.json")
    return count


def compile_only(scratch,evidence):
    from perf_shadow import inventory, prepare_builds, revisions, write_json

    manifest=inventory()
    if revisions(manifest)!={"A":os.environ["BASELINE"],"B":os.environ["CANDIDATE"]}:
        raise ValueError("frozen revision mismatch")
    with scratch.temporary_environment(evidence) as (temporary,env):
        scratch.check_submounts(evidence,temporary,scratch.go_cache)
        builds,trees,binaries=prepare_builds(manifest,temporary,evidence,env)
        for path in (*trees.values(),*binaries.values()):
            scratch.check(path)
        if shutil.disk_usage(temporary).free<4*GIB:
            raise ValueError("insufficient scratch headroom after both builds")
        scratch.check(evidence)
        scratch.check_submounts(evidence,temporary,scratch.go_cache)
        write_json(evidence/"compile-only-builds.json",builds)

def main():
    ap=argparse.ArgumentParser(); sub=ap.add_subparsers(dest="cmd",required=True)
    gate=sub.add_parser("check-launch"); pf=sub.add_parser("preflight")
    pf.add_argument("--scratch",required=True); pf.add_argument("--evidence",required=True)
    build=sub.add_parser("compile-only")
    build.add_argument("--scratch",required=True); build.add_argument("--evidence",required=True)
    seal=sub.add_parser("seal-evidence")
    seal.add_argument("--scratch",required=True); seal.add_argument("--evidence",required=True)
    run=sub.add_parser("run"); run.add_argument("--seed",type=int,required=True)
    run.add_argument("--scratch",required=True); run.add_argument("--evidence",required=True)
    run.add_argument("--preflight",required=True)
    run.add_argument("--window-seconds",type=int,default=300)
    a=ap.parse_args()
    try:
        if a.cmd=="check-launch":
            if not launch_authorized(os.environ): raise ValueError("one-use launch tag rejected")
            print("Launch tag valid; no work started."); return 0
        if a.cmd=="preflight":
            preflight(Scratch(a.scratch),a.evidence); print("Preflight passed; no plan or samples created."); return 0
        if a.cmd=="compile-only":
            scratch=Scratch(a.scratch)
            evidence=scratch.check(a.evidence)
            scratch.verify_preflight(evidence/"preflight.json")
            compile_only(scratch,evidence)
            print("Both revisions compiled; no benchmark binary executed."); return 0
        if a.cmd=="seal-evidence":
            print(f"Verified {seal_evidence(Scratch(a.scratch),a.evidence)} evidence files."); return 0
        launch=Launch.from_env(os.environ)
        ledger_token=os.environ.pop("LAUNCH_LEDGER_TOKEN","")
        marker=verify(GitHubLedger(ledger_token),launch,os.environ.get("LAUNCH_LEDGER_RECEIPT",""))
        os.environ.pop("PERF_GATE_04_SEED",None)
        if not 0<=a.seed<2**64: raise ValueError("seed outside uint64")
        scratch=Scratch(a.scratch)
        scratch.verify_preflight(a.preflight)
        root=scratch.check(a.evidence); root.mkdir(parents=True,exist_ok=False)
        (root/"launch-consumption.json").write_text(json.dumps(
            launch.evidence() | {"ref":launch.ref,"receipt":marker},indent=2,sort_keys=True)+"\n")
        preflight(scratch,root)
        with scratch.temporary_environment(root) as (temporary,env):
            plan=root/"plan.json"
            subprocess.run([sys.executable,"deploy/perf_shadow.py","plan","--seed",str(a.seed),
                            "--window-seconds",str(a.window_seconds),"--out",str(plan)],env=env,check=True,timeout=30)
            scratch.check(plan)
            (root/"plan.sha256").write_text(sha256(plan)+"\n")
            run_collector([sys.executable,"deploy/perf_shadow.py","collect","--plan",str(plan),
                           "--out",str(root/"collection")],root,scratch)
            guard_storage(scratch,root,temporary)
            subprocess.run([sys.executable,"deploy/perf_shadow.py","evaluate","--input",str(root/"collection"),
                            "--out",str(root/"report.json"),"--markdown",str(root/"report.md")],
                           env=env,check=True,timeout=900)
            guard_storage(scratch,root,temporary)
        report=json.loads((root/"report.json").read_text())
        if report.get("production_qualification") is not False or report.get("metric_count")!=60:
            raise ValueError("shadow report contract failed")
        make_manifest(root); verify_manifest(root)
    except (OSError,ValueError,RuntimeError,subprocess.SubprocessError,KeyError) as e:
        print(f"Stage 3 supervisor: {e}",file=sys.stderr); return 1
    return 0

if __name__=="__main__": raise SystemExit(main())

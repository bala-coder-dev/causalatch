import json
import os
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
import perf_gate_04_stage3_runner as r

class LaunchGate(unittest.TestCase):
    def env(self):
        sha="a"*40; tag=r.PREFIX+sha
        return {"GITHUB_REF":"refs/tags/"+tag,"GITHUB_REF_NAME":tag,
                "GITHUB_SHA":sha,"GITHUB_RUN_ATTEMPT":"1"}
    def test_exact_tag(self): self.assertTrue(r.launch_authorized(self.env()))
    def test_branch_push_rejected(self):
        e=self.env(); e["GITHUB_REF"]="refs/heads/experiment/test"
        self.assertFalse(r.launch_authorized(e))
    def test_tag_sha_mismatch(self):
        e=self.env(); e["GITHUB_SHA"]="b"*40
        self.assertFalse(r.launch_authorized(e))
    def test_rerun_rejected(self):
        e=self.env(); e["GITHUB_RUN_ATTEMPT"]="2"
        self.assertFalse(r.launch_authorized(e))
    def test_wrong_tag_namespace(self):
        e=self.env(); e["GITHUB_REF_NAME"]="release-"+("a"*40)
        self.assertFalse(r.launch_authorized(e))

class Manifest(unittest.TestCase):
    def test_round_trip(self):
        with tempfile.TemporaryDirectory() as d:
            p=Path(d); (p/"a").write_text("abc")
            self.assertEqual(r.make_manifest(p),1); self.assertEqual(r.verify_manifest(p),1)
    def test_tampering(self):
        with tempfile.TemporaryDirectory() as d:
            p=Path(d); (p/"a").write_text("abc"); r.make_manifest(p); (p/"a").write_text("bad")
            with self.assertRaisesRegex(ValueError,"hash"): r.verify_manifest(p)
    def test_unmanifested_file(self):
        with tempfile.TemporaryDirectory() as d:
            p=Path(d); (p/"a").write_text("abc"); r.make_manifest(p); (p/"b").write_text("extra")
            with self.assertRaisesRegex(ValueError,"exactly"): r.verify_manifest(p)
    def test_traversal(self):
        with tempfile.TemporaryDirectory() as d:
            p=Path(d); (p/"SHA256SUMS").write_text("0"*64+"  ../escape\n")
            with self.assertRaisesRegex(ValueError,"invalid"): r.verify_manifest(p)
    def test_duplicate(self):
        with tempfile.TemporaryDirectory() as d:
            p=Path(d); (p/"a").write_text("abc"); h=r.sha256(p/"a")
            (p/"SHA256SUMS").write_text(f"{h}  a\n{h}  a\n")
            with self.assertRaisesRegex(ValueError,"invalid"): r.verify_manifest(p)

    def test_outer_manifest_covers_nested_manifest_and_cannot_be_overwritten(self):
        with tempfile.TemporaryDirectory() as d:
            root=Path(d)
            final=root/"final"
            final.mkdir()
            (final/"report.json").write_text("{}")
            r.make_manifest(final)
            self.assertEqual(r.make_manifest(root),2)
            with self.assertRaises(FileExistsError):
                r.make_manifest(root)
            (final/"SHA256SUMS").write_text("tampered\n")
            with self.assertRaisesRegex(ValueError,"hash mismatch"):
                r.verify_manifest(root)

class Pressure(unittest.TestCase):
    def test_negative_counter_rejected(self):
        a=(1,[1]*8,{"cpu":{"some":0,"full":0},"io":{"some":2,"full":0},"memory":{"some":0,"full":0}})
        b=(2,[2]*8,{"cpu":{"some":0,"full":0},"io":{"some":1,"full":0},"memory":{"some":0,"full":0}})
        with self.assertRaisesRegex(ValueError,"regressed"): r.pressure_delta(a,b)

    def test_oom_reads_the_supervisors_cgroup(self):
        def read(path):
            files={"/proc/self/cgroup":"0::/runner/job\n",
                   "/sys/fs/cgroup/runner/job/memory.events":"oom 3\noom_kill 2\n"}
            return files[path.as_posix()]
        with patch.object(Path,"read_text",read):
            self.assertEqual(r.oom_count(),(3,2))

class ScratchOwnership(unittest.TestCase):
    def setUp(self):
        directory=tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root=Path(directory.name).resolve()
        self.mount={"id":10,"fstype":"ext4"}

    def test_temporary_paths_and_child_environment_use_the_same_mount(self):
        with (patch.object(r,"mount_identity",return_value=self.mount) as lookup,
              patch.object(r,"mount_points",return_value=())):
            scratch=r.Scratch(self.root)
            with scratch.temporary_environment(self.root/"evidence") as (temporary,env):
                self.assertEqual(temporary.parent,self.root)
                self.assertTrue(temporary.is_dir())
                self.assertIn(temporary, [call.args[0] for call in lookup.call_args_list])
                for variable in ("TMPDIR","TMP","TEMP","GOTMPDIR"):
                    self.assertEqual(env[variable],str(temporary))
                self.assertEqual(Path(env["GOCACHE"]),scratch.go_cache/"build")
                self.assertEqual(Path(env["GOMODCACHE"]),scratch.go_cache/"modules")

    def test_cache_mount_is_checked_before_using_it(self):
        def inspect(path):
            if path == self.root/"stage3-go-cache":
                return {"id":11,"fstype":"ext4"}
            return self.mount
        (self.root/"stage3-go-cache").mkdir()
        with patch.object(r,"mount_identity",side_effect=inspect):
            with self.assertRaisesRegex(ValueError,"scratch mount changed"):
                with r.Scratch(self.root).temporary_environment(self.root/"evidence"):
                    self.fail("unverified Go cache was exposed")

    def test_evidence_seal_rejects_changed_and_nested_mounts(self):
        evidence=self.root/"evidence"
        evidence.mkdir()
        receipt=evidence/"preflight.json"
        receipt.write_text(json.dumps({"scratch":str(self.root),"mount":self.mount}))
        for mount,nested in (({"id":11,"fstype":"ext4"},()),(self.mount,(evidence/"final",))):
            with (self.subTest(mount=mount,nested=nested),
                  patch.object(r,"mount_identity",return_value=mount),
                  patch.object(r,"mount_points",return_value=nested)):
                with self.assertRaisesRegex(ValueError,"mount"):
                    r.seal_evidence(r.Scratch(self.root),evidence)
                self.assertFalse((evidence/"SHA256SUMS").exists())
        with (patch.object(r,"mount_identity",return_value=self.mount),
              patch.object(r,"mount_points",return_value=())):
            self.assertEqual(r.seal_evidence(r.Scratch(self.root),evidence),1)

    def test_temporary_directory_on_another_mount_is_rejected(self):
        def inspect(path):
            return self.mount if path==self.root else {"id":11,"fstype":"ext4"}
        with patch.object(r,"mount_identity",side_effect=inspect):
            scratch=r.Scratch(self.root)
            with self.assertRaisesRegex(ValueError,"scratch mount changed"):
                with scratch.temporary_environment(self.root/"evidence"):
                    self.fail("unverified temporary directory was exposed")

    def test_outside_evidence_is_rejected_before_creation(self):
        outside=self.root.parent/(self.root.name+"-outside")
        with patch.object(r,"mount_identity",return_value=self.mount):
            scratch=r.Scratch(self.root)
            with self.assertRaisesRegex(ValueError,"escapes monitored scratch"):
                scratch.check(outside)
        self.assertFalse(outside.exists())

    def test_mount_replacement_between_workflow_phases_is_rejected(self):
        receipt=self.root/"preflight.json"
        receipt.write_text(json.dumps({"scratch":str(self.root),"mount":self.mount}))
        with patch.object(r,"mount_identity",return_value={"id":11,"fstype":"ext4"}):
            scratch=r.Scratch(self.root)
            with self.assertRaisesRegex(ValueError,"differs from workflow preflight"):
                scratch.verify_preflight(receipt)

    def test_compile_only_passes_owned_scratch_to_the_frozen_builder(self):
        evidence=self.root/"evidence"
        evidence.mkdir()
        revisions={"A":"a"*40,"B":"b"*40}
        manifest={"revisions":{"baseline":revisions["A"],"candidate":revisions["B"]}}

        def build(actual,temporary,destination,env):
            self.assertIs(actual,manifest)
            self.assertEqual(temporary.parent,self.root)
            self.assertEqual(destination,evidence)
            self.assertTrue(all(env[k]==str(temporary) for k in ("TMPDIR","TMP","TEMP","GOTMPDIR")))
            binary=temporary/"A.test"
            binary.write_bytes(b"synthetic build identity")
            return {"sides":revisions},{"A":temporary},{"A":binary}

        with (patch.object(r,"mount_identity",return_value=self.mount),
              patch.object(r,"mount_points",return_value=()),
              patch.object(r.shutil,"disk_usage",return_value=SimpleNamespace(free=4*r.GIB)),
              patch.dict(os.environ,{"BASELINE":revisions["A"],"CANDIDATE":revisions["B"]}),
              patch("perf_shadow.inventory",return_value=manifest),
              patch("perf_shadow.prepare_builds",side_effect=build)):
            r.compile_only(r.Scratch(self.root),evidence)
        self.assertEqual(json.loads((evidence/"compile-only-builds.json").read_text()),
                         {"sides":revisions})


class SyntheticChild:
    pid=42

    def __init__(self):
        self.returncode=None
        self.wait_calls=[]

    def poll(self):
        return self.returncode

    def wait(self,timeout=None):
        self.wait_calls.append(timeout)
        if self.returncode is None:
            if timeout is None:
                raise AssertionError("unbounded wait before terminating synthetic child")
            raise subprocess.TimeoutExpired("synthetic collector",timeout)
        return self.returncode


class CollectorLifecycle(unittest.TestCase):
    def setUp(self):
        directory=tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root=Path(directory.name).resolve()
        self.evidence=self.root/"evidence"
        self.evidence.mkdir()
        self.mount={"id":10,"fstype":"ext4"}
        self.mounts={}
        self.nested_mounts=[]
        self.now=0
        self.free=8*r.GIB
        self.inodes=100000
        self.oom=(0,0)
        self.child=SyntheticChild()
        self.group_running=True
        self.kill_on_term=True
        self.signals=[]
        self.on_spawn=lambda:None
        self.on_sleep=lambda:None
        self.patch(r,"mount_identity",side_effect=lambda path:self.mounts.get(path,self.mount))
        self.patch(r,"mount_points",side_effect=lambda:iter(self.nested_mounts))
        self.patch(r,"oom_count",side_effect=lambda:self.oom)
        self.patch(r.shutil,"disk_usage",side_effect=lambda _:SimpleNamespace(free=self.free))
        self.patch(r.os,"statvfs",create=True,side_effect=lambda _:SimpleNamespace(f_favail=self.inodes))
        self.patch(r.os,"killpg",create=True,side_effect=self.killpg)
        self.patch(r.signal,"SIGKILL",9,create=True)
        self.scratch=r.Scratch(self.root)

    def patch(self,*args,**kwargs):
        patcher=patch.object(*args,**kwargs)
        self.addCleanup(patcher.stop)
        return patcher.start()

    def spawn(self,command,*,stdout,stderr,env,start_new_session):
        self.assertEqual(command,["synthetic-collector"])
        self.assertTrue(start_new_session)
        self.temporary=Path(env["TMPDIR"])
        self.assertEqual(self.temporary.parent,self.root)
        self.assertTrue(all(env[k]==str(self.temporary) for k in ("TMP","TEMP","GOTMPDIR")))
        stdout.write(b"partial stdout\n")
        stderr.write(b"partial stderr\n")
        self.on_spawn()
        return self.child

    def killpg(self,pid,signum):
        self.assertEqual(pid,self.child.pid)
        if not self.group_running:
            raise ProcessLookupError
        if signum==0:
            return
        self.signals.append(signum)
        if signum==signal.SIGKILL or self.kill_on_term:
            self.group_running=False
            if self.child.returncode is None:
                self.child.returncode=-int(signum)

    def sleep(self,seconds):
        self.now+=seconds
        self.on_sleep()

    def run_collector(self,timeout=30):
        return r.run_collector(["synthetic-collector"],self.evidence,self.scratch,timeout=timeout,
                               popen=self.spawn,clock=lambda:self.now,sleeper=self.sleep)

    def failure(self,message,error=RuntimeError):
        with self.assertRaisesRegex(error,message):
            self.run_collector(timeout=2)
        receipt=json.loads((self.evidence/"supervisor.json").read_text())
        self.assertIn(message,receipt["abort_reason"])
        self.assertTrue(receipt["partial_logs_preserved"])
        self.assertEqual(receipt["exit_code"],self.child.returncode)
        self.assertEqual(receipt["cleanup_errors"],[])
        self.assertEqual((self.evidence/"collector.stdout.log").read_text(),"partial stdout\n")
        self.assertEqual((self.evidence/"collector.stderr.log").read_text(),"partial stderr\n")
        self.assertIn(None,self.child.wait_calls)
        self.assertFalse(self.group_running)

    def test_timeout_sends_term_preserves_logs_and_reaps(self):
        self.failure("deadline exceeded")
        self.assertEqual(self.signals,[signal.SIGTERM])

    def test_term_escalates_to_kill_after_bounded_grace(self):
        self.kill_on_term=False
        self.failure("deadline exceeded")
        self.assertEqual(self.signals,[signal.SIGTERM,signal.SIGKILL])
        self.assertEqual(self.now,2+r.GRACE)

    def test_escalates_when_leader_exited_but_group_remains(self):
        self.kill_on_term=False
        self.on_spawn=lambda:setattr(self.child,"returncode",1)
        self.failure("collector exited 1")
        self.assertEqual(self.signals,[signal.SIGTERM,signal.SIGKILL])

    def test_unexpected_supervisor_exception_terminates_group(self):
        def fail():
            raise OSError("synthetic guard failure")
        self.on_sleep=fail
        self.failure("synthetic guard failure",OSError)
        self.assertEqual(self.signals,[signal.SIGTERM])

    def test_cleanup_clock_failure_still_kills_and_reaps(self):
        self.kill_on_term=False
        def broken_clock():
            raise OSError("synthetic clock failure")
        with self.assertRaisesRegex(OSError,"synthetic clock failure"):
            r.stop_collector(self.child,broken_clock,self.sleep)
        self.assertEqual(self.signals,[signal.SIGTERM,signal.SIGKILL])
        self.assertEqual(self.child.wait_calls,[None])

    def test_signal_interrupt_terminates_group_during_spawn(self):
        self.on_spawn=lambda:signal.raise_signal(signal.SIGTERM)
        self.failure("interrupted by signal")
        self.assertEqual(self.signals,[signal.SIGTERM])

    def test_disk_threshold_terminates_group(self):
        self.on_spawn=lambda:setattr(self,"free",r.MIN_FREE-1)
        self.failure("free space below")
        self.assertEqual(self.signals,[signal.SIGTERM])

    def test_inode_exhaustion_terminates_group(self):
        self.on_spawn=lambda:setattr(self,"inodes",0)
        self.failure("inodes exhausted")

    def test_changed_temporary_mount_terminates_group(self):
        self.on_spawn=lambda:self.mounts.update({self.temporary:{"id":11,"fstype":"ext4"}})
        self.failure("scratch mount changed",ValueError)
        self.assertEqual(self.signals,[signal.SIGTERM])

    def test_nested_mount_below_build_tree_terminates_group(self):
        self.on_spawn=lambda:self.nested_mounts.append(self.temporary/"build"/"A")
        self.failure("unexpected nested mount",ValueError)

    def test_nested_mount_below_go_cache_terminates_group(self):
        self.on_spawn=lambda:self.nested_mounts.append(self.scratch.go_cache/"modules")
        self.failure("unexpected nested mount",ValueError)

    def test_changed_root_mount_terminates_without_writing_unverified_receipt(self):
        self.on_spawn=lambda:setattr(self,"mount",{"id":11,"fstype":"ext4"})
        with patch("sys.stderr"):
            with self.assertRaisesRegex(ValueError,"scratch mount changed"):
                self.run_collector()
        self.assertFalse(self.group_running)
        self.assertIn(None,self.child.wait_calls)
        self.assertFalse((self.evidence/"supervisor.json").exists())
        self.assertTrue((self.evidence/"collector.stdout.log").exists())

    def test_oom_counter_change_terminates_group(self):
        self.on_spawn=lambda:setattr(self,"oom",(1,0))
        self.failure("OOM counter changed")

    def test_successful_completion_reaps_without_sending_signals(self):
        def complete():
            self.child.returncode=0
            self.group_running=False
        self.on_sleep=complete
        receipt=self.run_collector()
        self.assertEqual(receipt["exit_code"],0)
        self.assertIsNone(receipt["abort_reason"])
        self.assertEqual(self.signals,[])
        self.assertEqual(self.child.wait_calls,[None])

    def test_signal_arriving_as_collector_exits_aborts(self):
        def finished_group(_pid, _signum):
            signal.raise_signal(signal.SIGTERM)
            return False
        self.child.returncode=0
        self.group_running=False
        with patch.object(r,"signal_group",side_effect=finished_group):
            self.failure("interrupted by signal")


@unittest.skipUnless(sys.platform=="linux","uses actual Linux process groups and /proc")
class LinuxProcessGroup(unittest.TestCase):
    def test_kills_term_ignoring_descendant_after_leader_exits(self):
        script=(
            "import os, pathlib, signal, sys\n"
            "if os.fork() == 0:\n"
            "    signal.signal(signal.SIGTERM, signal.SIG_IGN)\n"
            "    pathlib.Path(sys.argv[1]).write_text(str(os.getpid()))\n"
            "while True: signal.pause()\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            ready=Path(directory)/"ready"
            child=subprocess.Popen([sys.executable,"-B","-c",script,str(ready)],start_new_session=True)
            try:
                deadline=time.monotonic()+5
                pid=""
                while time.monotonic()<deadline and not pid:
                    if ready.exists():
                        pid=ready.read_text()
                    if not pid:
                        time.sleep(0.01)
                self.assertTrue(pid,"synthetic descendant did not report readiness")
                with patch.object(r,"GRACE",0.25):
                    r.stop_collector(child,time.monotonic,time.sleep)
                self.assertEqual(child.returncode,-signal.SIGTERM)
                stat=Path("/proc")/pid/"stat"
                deadline=time.monotonic()+5
                while time.monotonic()<deadline:
                    try:
                        if stat.read_text().rsplit(")",1)[1].split()[0]=="Z":
                            break
                    except FileNotFoundError:
                        break
                    time.sleep(0.01)
                else:
                    self.fail("TERM-ignoring descendant is still alive after escalation")
            finally:
                r.signal_group(child.pid,signal.SIGKILL)
                child.wait(timeout=5)

if __name__=="__main__": unittest.main()

import tempfile
import unittest
from pathlib import Path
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

class Pressure(unittest.TestCase):
    def test_negative_counter_rejected(self):
        a=(1,[1]*8,{"cpu":{"some":0,"full":0},"io":{"some":2,"full":0},"memory":{"some":0,"full":0}})
        b=(2,[2]*8,{"cpu":{"some":0,"full":0},"io":{"some":1,"full":0},"memory":{"some":0,"full":0}})
        with self.assertRaisesRegex(ValueError,"regressed"): r.pressure_delta(a,b)

if __name__=="__main__": unittest.main()

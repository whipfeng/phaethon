"""deploy-identity 计划函数的幂等语义单测（无网络，设计 §12 S8）。"""

import argparse
import importlib.util
import sys
import tempfile
import unittest
from pathlib import Path

# CLI 文件名含连字符（不可直接 import），用 importlib 按路径加载。
_spec = importlib.util.spec_from_file_location(
    "deploy_identity", Path(__file__).resolve().parent / "deploy-identity.py")
deploy_identity = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(deploy_identity)
plan_actions = deploy_identity.plan_actions


def mkargs(**kw):
    base = dict(node="vm", host="vm.phn", remote_dir="/opt/phaethon")
    base.update(kw)
    return argparse.Namespace(**base)


class PlanActionsTest(unittest.TestCase):
    def test_idempotent_when_remote_exists(self):
        actions = plan_actions(mkargs(), True, Path(tempfile.mkdtemp()))
        self.assertEqual(len(actions), 1)
        self.assertEqual(actions[0][0], "skip")

    def test_issue_first_when_local_missing(self):
        actions = plan_actions(mkargs(), False, Path(tempfile.mkdtemp()))
        kinds = [a[0] for a in actions]
        self.assertEqual(kinds[0], "issue")
        self.assertEqual(kinds.count("push"), 3)
        pushed = [a[2] for a in actions if a[0] == "push"]
        self.assertEqual(pushed, ["node.key", "node.crt", "ca.crt"])
        self.assertIn("chmod", kinds)
        self.assertIn("hint", kinds)
        # 签发在 mkdir/push 之前。
        self.assertLess(kinds.index("issue"), kinds.index("push"))

    def test_no_issue_when_local_ready(self):
        d = Path(tempfile.mkdtemp())
        (d / "node.crt").write_text("x")
        actions = plan_actions(mkargs(), False, d)
        kinds = [a[0] for a in actions]
        self.assertNotIn("issue", kinds)
        self.assertEqual(kinds.count("push"), 3)

    def test_remote_dir_in_desc(self):
        actions = plan_actions(mkargs(remote_dir="/home/x/deploy"), False, Path(tempfile.mkdtemp()))
        chmod = next(a for a in actions if a[0] == "chmod")
        self.assertIn("/home/x/deploy/identity/node.key", chmod[1])


if __name__ == "__main__":
    unittest.main()

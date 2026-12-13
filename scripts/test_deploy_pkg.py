"""deploy-pkg 的 LIP 计算与目标校验单测（无网络）。"""

import importlib.util
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

_spec = importlib.util.spec_from_file_location(
    "deploy_pkg", Path(__file__).resolve().parent / "deploy-pkg.py")
deploy_pkg = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(deploy_pkg)


class ConsoleLIPTest(unittest.TestCase):
    def test_known_subnets(self):
        self.assertEqual(deploy_pkg.console_lip("192.0.2.0/24"), "192.0.2.9")
        self.assertEqual(deploy_pkg.console_lip("198.51.100.0/24"), "198.51.100.9")
        self.assertEqual(deploy_pkg.console_lip("203.0.113.0/24"), "203.0.113.9")

    def test_invalid(self):
        self.assertIsNone(deploy_pkg.console_lip("not-a-cidr"))
        self.assertIsNone(deploy_pkg.console_lip("2001:db8::/32"))


class ResolveNodeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.policy = Path(self.tmp.name) / "policy.json"
        self.policy.write_text(json.dumps({"entries": [
            {"nodeId": "ylaig", "subnet": "192.0.2.0/24"},
            {"nodeId": "qg", "subnet": "198.51.100.0/24"},
        ]}), encoding="utf-8")

    def tearDown(self):
        self.tmp.cleanup()

    def test_policy_preferred_over_dns(self):
        env = {"PHAETHON_POLICY_JSON": str(self.policy)}
        with mock.patch.dict(os.environ, env, clear=False), \
                mock.patch.object(deploy_pkg, "dns_query_a",
                                  side_effect=AssertionError("DNS must not be used")):
            os.environ.pop("PHAETHON_DEPLOY_DIR", None)
            self.assertEqual(deploy_pkg.resolve_node("ylaig", None, None), ("192.0.2.9", 443))

    def test_vm_is_local_loopback(self):
        self.assertEqual(deploy_pkg.resolve_node("vm", None, None), ("127.0.0.1", 39999))

    def test_explicit_host_wins(self):
        self.assertEqual(deploy_pkg.resolve_node("ylaig", "10.0.0.5", 8443), ("10.0.0.5", 8443))

    def test_invalid_policy_subnet_fails_closed(self):
        self.policy.write_text(json.dumps({"entries": [
            {"nodeId": "ylaig", "subnet": "bad"},
        ]}), encoding="utf-8")
        with mock.patch.dict(os.environ, {"PHAETHON_POLICY_JSON": str(self.policy)}, clear=False):
            os.environ.pop("PHAETHON_DEPLOY_DIR", None)
            with self.assertRaises(SystemExit):
                deploy_pkg.resolve_node("ylaig", None, None)


if __name__ == "__main__":
    unittest.main()

#!/usr/bin/env python3
"""deploy-identity.py — 节点身份签发前置与推送（设计 §4/§12 S8）。

职责：确保目标节点工作目录 identity/（node.key/node.crt/ca.crt）就位。
发布包保持通用；身份文件经内建 SSH 单独推送（节点间纪律：传文件走内建
SSH 通道）。流程：

  1. 查询远端 identity/node.crt 是否已存在（幂等：已存在则跳过签发）
  2. 缺失 → ca-issue issue 签发三文件（CA 不存在先 init）
  3. 经 ssh/scp 推送到远端工作目录 identity/，node.key 收紧权限 0600
  4. 提示重启生效（身份在启动时加载）

用法：
  python scripts/deploy-identity.py --node vm --host vm.phn --remote-dir /opt/phaethon
  python scripts/deploy-identity.py --node vm --host vm.phn --remote-dir /opt/phaethon --dry-run
"""

import argparse
import subprocess
import sys
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent


def run(cmd, **kw):
    print("+", " ".join(cmd))
    return subprocess.run(cmd, **kw)


def ca_tool():
    """ca-issue 调用方式：优先本地二进制，其次 go run。"""
    import shutil
    if shutil.which("ca-issue"):
        return ["ca-issue"]
    return ["go", "run", "./tools/ca-issue"]


def plan_actions(args, remote_has_identity, local_identity_dir):
    """根据远端/本地状态决定动作序列（纯函数，单测锁定幂等语义）。

    返回 (kind, desc, arg) 三元组列表；arg 仅 push 使用（文件名）。
    """
    actions = []
    if remote_has_identity:
        actions.append(("skip", f"远端已有 {args.remote_dir}/identity/node.crt（幂等跳过）", None))
        return actions
    if not (Path(local_identity_dir) / "node.crt").exists():
        actions.append(("issue", f"ca-issue issue --node {args.node} --out {local_identity_dir}", None))
    actions.append(("mkdir", f"ssh {args.host} mkdir -p {args.remote_dir}/identity", None))
    for name in ("node.key", "node.crt", "ca.crt"):
        actions.append(("push", f"scp {local_identity_dir}/{name} → {args.remote_dir}/identity/{name}", name))
    actions.append(("chmod", f"chmod 600 {args.remote_dir}/identity/node.key", None))
    actions.append(("hint", "重启节点后生效（身份在启动时加载；required 模式下未部署会被拒绝入网）", None))
    return actions


def remote_has_identity_file(args):
    cmd = ["ssh", *args.ssh_opts, f"{args.ssh_user}{args.host}",
           f"test -f {args.remote_dir}/identity/node.crt && echo YES || echo NO"]
    res = run(cmd, capture_output=True, text=True)
    if res.returncode != 0:
        print(f"!! 远端探测失败（exit {res.returncode}）：{res.stderr.strip()}", file=sys.stderr)
        return False
    return res.stdout.strip().endswith("YES")


def main():
    ap = argparse.ArgumentParser(description="节点身份签发与推送（identity/ 与发布包解耦）")
    ap.add_argument("--node", required=True, help="nodeID（证书 CN，须在 CA 注册清单规划内）")
    ap.add_argument("--host", required=True, help="内建 SSH 主机（如 vm.phn）")
    ap.add_argument("--remote-dir", required=True, help="节点工作目录（identity/ 的父目录）")
    ap.add_argument("--ca-dir", default=str(REPO / "scripts" / ".ca"))
    ap.add_argument("--out-dir", default="", help="本地 identity 产物目录（缺省 dist/identity/<node>）")
    ap.add_argument("--ssh-user", default="")
    ap.add_argument("--ssh-opts", nargs="*", default=[], help="额外 ssh/scp 参数（如 -i keyfile、-J jump）")
    ap.add_argument("--dry-run", action="store_true", help="只打印动作序列，不执行")
    args = ap.parse_args()

    if args.node == "all":
        print("!! nodeID 'all' 为运维证书保留名", file=sys.stderr)
        return 2
    out_dir = Path(args.out_dir) if args.out_dir else REPO / "dist" / "identity" / args.node
    remote_has = remote_has_identity_file(args) if not args.dry_run else False
    actions = plan_actions(args, remote_has, out_dir)

    for kind, desc, _arg in actions:
        print(f"[{kind}] {desc}")

    if args.dry_run:
        print("dry-run：未执行任何动作")
        return 0

    for kind, _desc, arg in actions:
        if kind == "issue":
            r = run(ca_tool() + ["issue", "--ca-dir", args.ca_dir, "--node", args.node,
                                 "--out", str(out_dir)])
            if r.returncode != 0:
                return r.returncode
        elif kind == "mkdir":
            run(["ssh", *args.ssh_opts, f"{args.ssh_user}{args.host}",
                 f"mkdir -p {args.remote_dir}/identity"])
        elif kind == "push":
            run(["scp", *args.ssh_opts, str(out_dir / arg),
                 f"{args.ssh_user}{args.host}:{args.remote_dir}/identity/{arg}"])
        elif kind == "chmod":
            run(["ssh", *args.ssh_opts, f"{args.ssh_user}{args.host}",
                 f"chmod 600 {args.remote_dir}/identity/node.key"])
    return 0


if __name__ == "__main__":
    sys.exit(main())

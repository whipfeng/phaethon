#!/usr/bin/env python3
"""敏感信息扫描器（pre-commit / 全量审计共用）。

设计要点：
- 仓库是公开仓库，环境相关的真实地址、端口、用户名、路径、MAC、令牌均属敏感信息。
- 特征值只以 SHA-256 形式存放在 .githooks/sensitive-hashes.txt，明文不入库。
  * ip4:<sha>            完整 IPv4
  * p24:<sha>            /24 前缀（a.b.c）
  * p16:<sha>            /16 前缀（a.b）
  * str:<len>:<sha>      任意固定长度字符串（用户名、路径、端口、MAC、IPv6 等）
- 默认不回显命中的明文，避免日志二次泄漏。

用法：
  python3 scripts/sensitive-scan.py --staged        # pre-commit：扫描暂存区新增行
  python3 scripts/sensitive-scan.py --tree          # 扫描当前 HEAD 全量文件
  python3 scripts/sensitive-scan.py --history       # 扫描全部历史新增行（慢）
  python3 scripts/sensitive-scan.py --add-ip 1.2.3.4
  python3 scripts/sensitive-scan.py --add-prefix24 1.2.3
  python3 scripts/sensitive-scan.py --add-prefix16 1.2
  python3 scripts/sensitive-scan.py --add-literal "user@"
"""

import argparse
import hashlib
import os
import re
import subprocess
import sys

HASH_REL = os.path.join(".githooks", "sensitive-hashes.txt")
HEADER = "# format: ip4:<sha256> | p24:<sha256> | p16:<sha256> | str:<len>:<sha256>\n"

IPV4_RE = re.compile(r"(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])")
FILE_RE = re.compile(r"[^\s'\"]+")

CRED_RULES = [
    (re.compile(r"-----BEGIN (?:RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----"), "私钥块"),
    (re.compile(r"\bphk_[A-Za-z0-9]{8,}\b"), "peer token"),
    (
        re.compile(
            r"(?i)\b(?:password|passwd|secret|token|api[_-]?key)\s*[:=]\s*"
            r"[\"']?(?!\*|<|\$|\{|xxx|your|change|test|example|placeholder|redacted)"
            r"[^\s\"',;]{8,}"
        ),
        "疑似口令",
    ),
]


def sha(text):
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def repo_root():
    try:
        out = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], text=True)
        return out.strip()
    except subprocess.CalledProcessError:
        return os.getcwd()


class Hashes:
    def __init__(self, path):
        self.path = path
        self.ip4 = set()
        self.p24 = set()
        self.p16 = set()
        self.strs = {}  # length -> set(sha)
        self.load()

    def load(self):
        if not os.path.exists(self.path):
            return
        with open(self.path, encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if not line or line.startswith("#"):
                    continue
                parts = line.split(":")
                if parts[0] == "ip4" and len(parts) == 2:
                    self.ip4.add(parts[1])
                elif parts[0] == "p24" and len(parts) == 2:
                    self.p24.add(parts[1])
                elif parts[0] == "p16" and len(parts) == 2:
                    self.p16.add(parts[1])
                elif parts[0] == "str" and len(parts) == 3:
                    self.strs.setdefault(int(parts[1]), set()).add(parts[2])

    def add_ip4(self, ip):
        self.ip4.add(sha(ip))

    def add_p24(self, prefix):
        self.p24.add(sha(prefix))

    def add_p16(self, prefix):
        self.p16.add(sha(prefix))

    def add_str(self, value):
        self.strs.setdefault(len(value), set()).add(sha(value))

    def save(self):
        lines = [HEADER.rstrip("\n")]
        for h in sorted(self.ip4):
            lines.append("ip4:" + h)
        for h in sorted(self.p24):
            lines.append("p24:" + h)
        for h in sorted(self.p16):
            lines.append("p16:" + h)
        for length in sorted(self.strs):
            for h in sorted(self.strs[length]):
                lines.append("str:%d:%s" % (length, h))
        with open(self.path, "w", encoding="utf-8") as f:
            f.write("\n".join(lines) + "\n")


def check_line(line, hashes):
    labels = []
    for rx, label in CRED_RULES:
        if rx.search(line):
            labels.append(label)
    for m in IPV4_RE.finditer(line):
        ip = m.group(0)
        if sha(ip) in hashes.ip4:
            labels.append("环境 IP")
            continue
        parts = ip.split(".")
        if sha(".".join(parts[:3])) in hashes.p24:
            labels.append("环境网段")
            continue
        if sha(".".join(parts[:2])) in hashes.p16:
            labels.append("环境网段")
    for length, shas in hashes.strs.items():
        if len(line) < length:
            continue
        for i in range(len(line) - length + 1):
            if sha(line[i : i + length]) in shas:
                labels.append("环境特征串")
                break
    return labels


def is_binary_data(data):
    return b"\0" in data[:8192]


def scan_added_lines(iterable, hashes, findings, source_kind="staged"):
    for source, lineno, line in iterable:
        labels = check_line(line, hashes)
        if labels:
            findings.append((source_kind, source, lineno, sorted(set(labels))))


def staged_iter():
    files = subprocess.check_output(
        ["git", "diff", "--cached", "--name-only", "--diff-filter=ACMR"], text=True
    ).splitlines()
    for path in files:
        stat = subprocess.check_output(["git", "diff", "--cached", "--numstat", "--", path], text=True)
        if stat.strip().startswith("-\t"):
            continue
        yield ("<path>", 0, path)
        diff = subprocess.check_output(
            ["git", "diff", "--cached", "-U0", "--", path], text=True, errors="replace"
        )
        for line in diff.splitlines():
            if line.startswith("+") and not line.startswith("+++"):
                yield (path, 0, line[1:])


def tree_iter():
    files = subprocess.check_output(["git", "ls-files"], text=True).splitlines()
    for path in files:
        if not os.path.isfile(path):
            continue
        try:
            if os.path.getsize(path) > 4 * 1024 * 1024:
                continue
            with open(path, "rb") as f:
                data = f.read()
        except OSError:
            continue
        if is_binary_data(data):
            continue
        yield ("<path>", 0, path)
        for i, line in enumerate(data.decode("utf-8", errors="replace").splitlines(), 1):
            yield (path, i, line)


def history_iter():
    proc = subprocess.Popen(
        ["git", "log", "-p", "--all", "--no-color", "--format=commit %H"],
        stdout=subprocess.PIPE,
        text=True,
        errors="replace",
    )
    commit = "?"
    for line in proc.stdout:
        if line.startswith("commit "):
            commit = line.strip().split(" ", 1)[1]
            continue
        if line.startswith("+") and not line.startswith("+++"):
            yield (commit, 0, line[1:])
    proc.wait()


def print_findings(findings):
    if not findings:
        print("✓ 敏感信息扫描通过")
        return True
    print("✗ 敏感信息扫描命中 %d 处（明文已隐去）:" % len(findings))
    for kind, source, lineno, labels in findings[:50]:
        loc = source if lineno == 0 else "%s:%d" % (source, lineno)
        print("  [%s] %s -> %s" % (kind, loc, "/".join(labels)))
    if len(findings) > 50:
        print("  ... 另有 %d 处未显示" % (len(findings) - 50))
    return False


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--staged", action="store_true")
    ap.add_argument("--tree", action="store_true")
    ap.add_argument("--history", action="store_true")
    ap.add_argument("--add-ip")
    ap.add_argument("--add-prefix24")
    ap.add_argument("--add-prefix16")
    ap.add_argument("--add-literal")
    args = ap.parse_args()

    root = repo_root()
    hash_path = os.path.join(root, HASH_REL)
    hashes = Hashes(hash_path)

    changed = False
    if args.add_ip:
        hashes.add_ip4(args.add_ip)
        changed = True
    if args.add_prefix24:
        hashes.add_p24(args.add_prefix24)
        changed = True
    if args.add_prefix16:
        hashes.add_p16(args.add_prefix16)
        changed = True
    if args.add_literal:
        hashes.add_str(args.add_literal)
        changed = True
    if changed:
        os.makedirs(os.path.dirname(hash_path), exist_ok=True)
        hashes.save()
        print("✓ 已写入特征哈希: %s" % os.path.relpath(hash_path, root))
        return 0

    findings = []
    if args.staged:
        scan_added_lines(staged_iter(), hashes, findings, "staged")
    elif args.tree:
        scan_added_lines(tree_iter(), hashes, findings, "tree")
    elif args.history:
        scan_added_lines(history_iter(), hashes, findings, "history")
    else:
        ap.print_help()
        return 2
    return 0 if print_findings(findings) else 1


if __name__ == "__main__":
    sys.exit(main())

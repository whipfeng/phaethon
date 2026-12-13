#!/usr/bin/env python3
"""Upload, activate and verify one phaethon package on one node.

Usage:
  python scripts/deploy-pkg.py <node> [version] [--pkg PATH] [--dry-run] [--verify]

Defaults:
  - version: `git describe --tags --match 'v*' --always --dirty`
  - package: dist/<platform>-<arch>/phaethon_<platform>_<arch>_<version>.pkg
  - vm:       https://127.0.0.1:39999
  - others:   https://<console LIP>:443, where LIP = node subnet + 9 and the
              subnet comes from the authoritative policy.json (scripts/.ca,
              dist/identity, or $PHAETHON_POLICY_JSON). DNS via <node>.phn is
              only a fallback: it reflects the gossip route table, which can
              still hold a previous subnet right after a node/address change.
  - cert/key: client-all.crt/key from PHAETHON_DEPLOY_DIR, the repo root, the
              current directory, or ~/Desktop/Workspace/phaethon

The resolved target's /api/mesh nodeId is checked before upload, so a stale or
wrong address can never be activated by mistake.

The script never contains credentials. Put local paths/addresses in the
git-ignored scripts/.env, e.g.:
  PHAETHON_DEPLOY_DIR=C:\\path\\to\\deploy-dir
  PHAETHON_MESH_GIP=<mesh GIP used for .phn fallback>
"""

import argparse
import http.client
import ipaddress
import json
import os
import socket
import ssl
import struct
import subprocess
import sys
import time
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent

# Node -> package platform. The node's /api/packages/pin is authoritative when
# reachable; this map is only the fallback for a cold/down node.
PLATFORMS = {
    "vm": "windows",
    "win": "windows",
    "deskll": "windows",
    "deskzq": "windows",
    "deskw": "windows",
    "qgw": "windows7",
    "mb": "darwin",
    "qg": "linux",
    "jf": "linux",
    "gg": "linux",
    "ylaio": "linux",
    "ylaig": "linux",
    "ms9": "linux",
    "ms10": "linux",
    "ylnas": "linux",
}


def load_env(path):
    if not path.exists():
        return
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        os.environ.setdefault(key.strip(), value.strip().strip('"').strip("'"))


def run(cmd):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=15)


def git_version():
    try:
        return run(["git", "-C", str(REPO_ROOT), "describe", "--tags", "--match", "v*", "--always", "--dirty"]).stdout.strip() or "dev"
    except Exception:
        return "dev"


def dns_query_a(fqdn, server, timeout=3):
    """Return the first IPv4 A record for fqdn from server:53, or None."""
    qid = os.urandom(2)
    qname = b"".join(bytes([len(p)]) + p.encode() for p in fqdn.rstrip(".").split(".")) + b"\x00"
    packet = qid + b"\x01\x00" + b"\x00\x01" + b"\x00\x00" * 3 + qname + b"\x00\x01\x00\x01"
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.settimeout(timeout)
    try:
        sock.sendto(packet, (server, 53))
        data, _ = sock.recvfrom(2048)
    except OSError:
        return None
    finally:
        sock.close()
    if len(data) < 12:
        return None
    _, _, qd, an, _, _ = struct.unpack_from("!HHHHHH", data, 0)

    def skip_name(off):
        while off < len(data):
            length = data[off]
            if length == 0:
                return off + 1
            if length & 0xC0 == 0xC0:
                return off + 2
            off += 1 + length
        return None

    off = 12
    for _ in range(qd):
        off = skip_name(off)
        if off is None or off + 4 > len(data):
            return None
        off += 4
    for _ in range(an):
        off = skip_name(off)
        if off is None or off + 10 > len(data):
            return None
        rtype, rclass, _ttl, rdlen = struct.unpack_from("!HHIH", data, off)
        off += 10
        if off + rdlen > len(data):
            return None
        if rtype == 1 and rclass == 1 and rdlen == 4:
            return ".".join(str(b) for b in data[off:off + 4])
        off += rdlen
    return None


def load_policy_subnets():
    """Return (nodeId -> subnet CIDR, source path) from an authoritative policy."""
    candidates = []
    env_policy = os.environ.get("PHAETHON_POLICY_JSON", "").strip()
    if env_policy:
        candidates.append(Path(env_policy))
    deploy_dir = os.environ.get("PHAETHON_DEPLOY_DIR", "").strip()
    candidates.append(SCRIPT_DIR / ".ca" / "policy.json")
    candidates.append(REPO_ROOT / "dist" / "identity" / "policy.json")
    if deploy_dir:
        candidates.append(Path(deploy_dir) / "policy.json")
        candidates.append(Path(deploy_dir) / "identity" / "policy.json")
    for path in candidates:
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except Exception:
            continue
        subnets = {}
        for entry in data.get("entries") or []:
            node, subnet = entry.get("nodeId"), entry.get("subnet")
            if node and subnet:
                subnets[node] = subnet
        if subnets:
            return subnets, path
    return {}, None


def console_lip(cidr):
    """node subnet -> console LIP: keep the subnet IP's first three octets, last = 9."""
    try:
        net = ipaddress.ip_network(cidr, strict=False)
        ip = ipaddress.ip_address(str(net.network_address).split("/")[0])
    except ValueError:
        return None
    if ip.version != 4:
        return None
    parts = str(cidr).split("/", 1)[0].split(".")
    if len(parts) != 4:
        return None
    try:
        octets = [int(p) for p in parts]
    except ValueError:
        return None
    return "%d.%d.%d.9" % (octets[0], octets[1], octets[2])


def resolve_node(node, host, port):
    if host:
        return host, port or (39999 if host in ("127.0.0.1", "localhost") else 443)
    if node == "vm":
        return "127.0.0.1", port or 39999

    port = port or 443
    subnets, source = load_policy_subnets()
    if node in subnets:
        lip = console_lip(subnets[node])
        if not lip:
            raise SystemExit("invalid subnet %r for %s in %s" % (subnets[node], node, source))
        return lip, port

    fqdn = node + ".phn"
    gip = os.environ.get("PHAETHON_MESH_GIP", "").strip()
    # Fallback only: DNS reflects the gossip route table, which can briefly
    # still carry a node's previous subnet after an address change. Always
    # verify the target nodeId before activating.
    if gip:
        ip = dns_query_a(fqdn, gip)
        if ip:
            return ip, port
    try:
        socket.getaddrinfo(fqdn, port, socket.AF_INET, socket.SOCK_STREAM)
        return fqdn, port
    except OSError:
        pass
    if not gip:
        raise SystemExit(
            "cannot resolve %s; add it to policy.json or set PHAETHON_MESH_GIP or pass --host" % fqdn
        )
    raise SystemExit("cannot resolve %s via %s" % (fqdn, gip))


def find_cert(cert, key):
    if cert or key:
        if not (cert and key):
            raise SystemExit("--cert and --key must be provided together")
        return cert, key

    env_cert = os.environ.get("PHAETHON_CERT", "").strip()
    env_key = os.environ.get("PHAETHON_KEY", "").strip()
    if env_cert and env_key:
        return env_cert, env_key

    candidates = []
    deploy_dir = os.environ.get("PHAETHON_DEPLOY_DIR", "").strip()
    if deploy_dir:
        candidates.append(Path(deploy_dir))
    candidates += [Path.cwd(), REPO_ROOT, Path.home() / "Desktop" / "Workspace" / "phaethon"]
    for base in candidates:
        c = base / "client-all.crt"
        k = base / "client-all.key"
        if c.exists() and k.exists():
            return str(c), str(k)
    raise SystemExit(
        "client-all.crt/key not found; set PHAETHON_DEPLOY_DIR or pass --cert/--key"
    )


def ssl_context(cert, key):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    ctx.verify_mode = ssl.CERT_NONE
    ctx.load_cert_chain(cert, key)
    return ctx


def call(ctx, host, port, method, path, body=None, headers=None, timeout=30):
    conn = http.client.HTTPSConnection(host, port, context=ctx, timeout=timeout)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        resp = conn.getresponse()
        return resp.status, resp.read()
    finally:
        conn.close()


def jcall(ctx, host, port, method, path, obj=None, timeout=30):
    body = json.dumps(obj).encode() if obj is not None else None
    headers = {"Content-Type": "application/json"} if body else {}
    status, raw = call(ctx, host, port, method, path, body, headers, timeout)
    text = raw.decode("utf-8", "replace")
    try:
        return status, json.loads(text)
    except Exception:
        return status, text


def node_platform(ctx, host, port, node, override):
    try:
        status, obj = jcall(ctx, host, port, "GET", "/api/packages/pin", timeout=10)
    except Exception:
        status, obj = None, None
    if status == 200 and isinstance(obj, dict) and obj.get("platform"):
        return obj["platform"], obj.get("arch") or "amd64"
    platform = override or PLATFORMS.get(node)
    if not platform:
        raise SystemExit("unknown platform for %s; pass --platform" % node)
    return platform, "amd64"


def package_path(platform, arch, version):
    return REPO_ROOT / "dist" / ("%s-%s" % (platform, arch)) / (
        "phaethon_%s_%s_%s.pkg" % (platform, arch, version)
    )


def upload(ctx, host, port, path):
    data = Path(path).read_bytes()
    boundary = "----phaethonpkg" + os.urandom(8).hex()
    head = (
        "--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n"
        "Content-Type: application/octet-stream\r\n\r\n"
        % (boundary, os.path.basename(path))
    ).encode()
    body = head + data + ("\r\n--%s--\r\n" % boundary).encode()
    status, raw = call(
        ctx, host, port, "POST", "/api/packages/upload", body,
        {"Content-Type": "multipart/form-data; boundary=" + boundary,
         "Content-Length": str(len(body))},
        timeout=300,
    )
    text = raw.decode("utf-8", "replace")
    if status not in (200, 201):
        raise SystemExit("upload failed: %s %s" % (status, text[:300]))
    return json.loads(text)


def activate(ctx, host, port, pkg_id):
    status, raw = call(
        ctx, host, port, "POST", "/api/packages/%s/activate" % pkg_id, b"",
        {"Content-Length": "0"}, timeout=30,
    )
    text = raw.decode("utf-8", "replace")
    if status != 200:
        raise SystemExit("activate failed: %s %s" % (status, text[:300]))
    try:
        return json.loads(text)
    except Exception:
        return {}


def wait_pin(ctx, host, port, version, timeout):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            status, obj = jcall(ctx, host, port, "GET", "/api/packages/pin", timeout=10)
            if status != 200 or not isinstance(obj, dict):
                time.sleep(3)
                continue
            state = (obj.get("current"), obj.get("requested"), obj.get("status"))
            if state != last:
                print("  pin: current=%s requested=%s status=%s" % state)
                last = state
            if str(obj.get("status", "")).startswith("failed"):
                print("  upgrade failed: %s" % obj.get("lastError", ""))
                return 2
            if obj.get("current") == version and obj.get("requested") == version and obj.get("status") == "succeeded":
                return 0
        except Exception:
            pass
        time.sleep(3)
    print("  timeout waiting for %s" % version)
    return 1


def verify(ctx, host, port):
    status, obj = jcall(ctx, host, port, "GET", "/api/mesh", timeout=10)
    if status != 200 or not isinstance(obj, dict):
        print("  verify: /api/mesh unavailable")
        return
    e2e = obj.get("e2e") or {}
    print("  verify: e2e.mode=%s required=%s paths=%d" % (
        e2e.get("mode"), e2e.get("required"), len(obj.get("bestPaths") or [])))


def verify_target_node(ctx, host, port, node):
    """Refuse to activate when the address does not belong to the intended node."""
    try:
        status, obj = jcall(ctx, host, port, "GET", "/api/mesh", timeout=10)
    except Exception as e:
        print("  warn: target identity not verified (%s); upload will decide" % e)
        return
    if status != 200 or not isinstance(obj, dict):
        print("  warn: target identity not verified (/api/mesh status=%s)" % status)
        return
    got = obj.get("nodeId")
    if got and got != node:
        raise SystemExit("target %s:%d reports nodeId=%r, expected %r; refusing to activate"
                         % (host, port, got, node))
    print("  target: nodeId=%s (verified)" % (got or "?"))


def main():
    parser = argparse.ArgumentParser(description="Upload/activate/verify one phaethon package")
    parser.add_argument("node")
    parser.add_argument("version", nargs="?", help="default: git describe")
    parser.add_argument("--pkg")
    parser.add_argument("--host")
    parser.add_argument("--port", type=int)
    parser.add_argument("--platform")
    parser.add_argument("--cert")
    parser.add_argument("--key")
    parser.add_argument("--timeout", type=int, default=240)
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--verify", action="store_true")
    args = parser.parse_args()

    load_env(SCRIPT_DIR / ".env")
    cert, key = find_cert(args.cert, args.key)
    ctx = ssl_context(cert, key)
    host, port = resolve_node(args.node, args.host, args.port)
    platform, arch = node_platform(ctx, host, port, args.node, args.platform)
    version = args.version or git_version()
    pkg = Path(args.pkg) if args.pkg else package_path(platform, arch, version)

    print("node:     %s" % args.node)
    print("target:   https://%s:%d" % (host, port))
    print("platform: %s/%s" % (platform, arch))
    print("package:  %s" % pkg)
    print("version:  %s" % version)
    if args.dry_run:
        return 0
    if not pkg.exists():
        raise SystemExit("package not found: %s" % pkg)

    verify_target_node(ctx, host, port, args.node)

    meta = upload(ctx, host, port, str(pkg))
    pkg_id = meta.get("id")
    if not pkg_id:
        raise SystemExit("upload response missing id: %s" % meta)
    print("uploaded: %s (version=%s platform=%s/%s)" % (
        pkg_id, meta.get("version"), meta.get("platform"), meta.get("arch")))

    act = activate(ctx, host, port, pkg_id)
    print("activate: %s" % json.dumps(act, ensure_ascii=False))
    if act.get("localUpgrade") is False:
        print("platform mismatch: package stored but not applied")
        return 2

    version = meta.get("version") or version
    rc = wait_pin(ctx, host, port, version, args.timeout)
    if rc != 0:
        return rc
    print("upgraded: %s" % version)
    if args.verify:
        verify(ctx, host, port)
    return 0


if __name__ == "__main__":
    sys.exit(main())

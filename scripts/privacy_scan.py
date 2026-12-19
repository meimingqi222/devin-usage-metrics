#!/usr/bin/env python3
"""Privacy gate: fail on personal data in the working tree, the index or history.

Personal data means private e-mail addresses, live session tokens, real home
directories and provider account identifiers. Values that are known to be
documentation, fixtures or placeholders live in privacy_allowlist.txt; every
line there is a reviewed promise, so keep it short.

    python scripts/privacy_scan.py             # tracked files
    python scripts/privacy_scan.py --staged    # what the commit would add
    python scripts/privacy_scan.py --history   # every commit, message and blob
    python scripts/privacy_scan.py --install   # install the pre-commit hook

Findings print masked, so a log never republishes the value it complains about.
"""

import argparse
import re
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent
ALLOWLIST = HERE / "privacy_allowlist.txt"

# Rules are (name, kind, pattern). A token prefix is assembled from fragments so
# this file never contains a string that looks like the credential it hunts for.
RULES = [
    ("email", "email", re.compile(r"[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}")),
    ("home-dir", "home", re.compile(r"[A-Za-z]:\\{1,2}(?:Users|users)\\{1,2}([^\\\s\"'`]+)")),
    ("home-dir", "home", re.compile(r"/(?:Users|home)/([^/\s\"'`]+)")),
    # Real session tokens are hundreds of characters; the fixtures in this
    # repository name themselves and stay under the threshold.
    ("session-token", "token", re.compile("devin-session" + r"-token\$[A-Za-z0-9+/=_\-]{32,}")),
    ("auth1-token", "token", re.compile("auth" + r"1_[A-Za-z0-9+/=_\-]{16,}")),
    ("windsurf-key", "token", re.compile("sk-ws-01" + r"-[A-Za-z0-9+/=_\-]{16,}")),
    ("github-token", "token", re.compile("(?:ghp|gho|ghs|ghu|github" + r"_pat)_[A-Za-z0-9_]{20,}")),
    ("aws-key", "token", re.compile(r"AKIA[0-9A-Z]{16}")),
    ("devin-identity", "token", re.compile(r"(?:org|account|user)-[0-9a-f]{24,}")),
    # PEM private keys: the header alone marks the block as a credential.
    ("private-key", "token", re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----")),
    # Common provider API keys and tokens. Prefixes are assembled from
    # fragments so this file never contains a string that looks like the
    # credential it hunts for.
    ("openai-key", "token", re.compile("sk-" + r"(?:proj-|svcacct-|ant-)?[A-Za-z0-9_\-]{20,}")),
    ("google-key", "token", re.compile("AIza" + r"[0-9A-Za-z_\-]{35}")),
    ("slack-token", "token", re.compile("xox" + r"[baprs]-[0-9A-Za-z\-]{10,}")),
    ("stripe-key", "token", re.compile("[sr]k_(?:live|test)_" + r"[0-9a-zA-Z]{16,}")),
    # JWTs are three base64url segments; the eyJ head is the encoded '{"'.
    ("jwt", "token", re.compile(r"eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}")),
]


def mask(value):
    """Keep enough of a value to locate it without publishing it."""
    return "*" * len(value) if len(value) <= 3 else value[:3] + "***"


class Allowlist:
    def __init__(self, text):
        self.files, self.domains, self.emails, self.homes, self.texts = [], [], set(), set(), set()
        for line in text.splitlines():
            line = line.strip()
            if not line or line.startswith("#") or ":" not in line:
                continue
            kind, value = line.split(":", 1)
            value = value.strip()
            if kind == "file":
                self.files.append(value)
            elif kind == "domain":
                self.domains.append(value.lower())
            elif kind == "email":
                self.emails.add(value.lower())
            elif kind == "home":
                self.homes.add(value)
            elif kind == "text":
                self.texts.add(value)

    def skips(self, path):
        return any(path.startswith(prefix) for prefix in self.files)

    def explains(self, kind, subject, match):
        if match in self.texts or subject in self.texts:
            return True
        if kind == "email":
            lower = subject.lower()
            if lower in self.emails:
                return True
            local, _, domain = lower.rpartition("@")
            if local in ("git",) or local.startswith("https"):
                return True  # part of a URL, not an address
            return any(domain == d or domain.endswith("." + d) for d in self.domains)
        if kind == "home":
            return subject in self.homes
        return False


def scan_text(where, text, allow):
    findings = []
    for name, kind, pattern in RULES:
        for match in pattern.finditer(text):
            subject = match.group(0)
            if kind == "home" and match.groups():
                subject = match.group(1)
            if not allow.explains(kind, subject, match.group(0)):
                findings.append((where, name, mask(match.group(0))))
    return findings


def git(*args, binary=False):
    result = subprocess.run(["git", *args], cwd=REPO, capture_output=True)
    if result.returncode != 0:
        raise SystemExit(f"git {' '.join(args)} failed: {result.stderr.decode(errors='replace').strip()}")
    return result.stdout if binary else result.stdout.decode("utf-8", "replace")


def is_binary(data):
    return b"\0" in data[:4096]


def tracked_files():
    return [p for p in git("ls-files", "-z").split("\0") if p]


def staged_files():
    return [p for p in git("diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR").split("\0") if p]


def scan_tracked(allow):
    findings = []
    for rel in tracked_files():
        if allow.skips(rel):
            continue
        data = (REPO / rel).read_bytes()
        if is_binary(data):
            continue
        findings += scan_text(rel, data.decode("utf-8", "replace"), allow)
    return findings


def git_optional(*args):
    result = subprocess.run(["git", *args], cwd=REPO, capture_output=True)
    return result.stdout.decode("utf-8", "replace").strip() if result.returncode == 0 else ""


def identity_findings(allow):
    """The commit the hook is about to make carries its author identity, so a
    personal address there is refused as well — it cannot be scrubbed without
    another history rewrite."""
    email = git_optional("config", "--get", "user.email")
    if not email:
        return []
    name = git_optional("config", "--get", "user.name")
    return scan_text("<commit identity>", f"{name} <{email}>", allow)


def scan_staged(allow):
    findings = []
    for rel in staged_files():
        if allow.skips(rel):
            continue
        data = git("show", f":{rel}", binary=True)
        if is_binary(data):
            continue
        findings += scan_text(rel, data.decode("utf-8", "replace"), allow)
    return findings


def scan_history(allow):
    findings = []
    objects = {}
    for line in git("rev-list", "--all", "--objects").splitlines():
        oid, _, path = line.partition(" ")
        if path and oid not in objects:
            objects[oid] = path
    blobs = subprocess.run(
        ["git", "cat-file", "--batch"],
        cwd=REPO,
        input="\n".join(objects).encode(),
        capture_output=True,
    ).stdout
    position = 0
    while position < len(blobs):
        end = blobs.index(b"\n", position)
        header = blobs[position:end].decode("utf-8", "replace").split()
        position = end + 1
        if len(header) < 3:
            break
        size = int(header[2])
        body = blobs[position:position + size]
        position += size + 1  # the blob plus its trailing newline
        if header[1] != "blob" or is_binary(body):
            continue
        path = objects.get(header[0], header[0])
        if allow.skips(path):
            continue
        findings += scan_text(path, body.decode("utf-8", "replace"), allow)
    findings += scan_text("<commit message>", git("log", "--all", "--format=%B"), allow)
    findings += scan_text("<commit identity>", git("log", "--all", "--format=%an <%ae>%n%cn <%ce>"), allow)
    return findings


def install_hook():
    git("config", "core.hooksPath", ".githooks")
    print("privacy: core.hooksPath=.githooks; the pre-commit gate is active")


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--staged", action="store_true", help="scan what the next commit would add")
    mode.add_argument("--history", action="store_true", help="scan every commit, message and blob")
    mode.add_argument("--install", action="store_true", help="install the pre-commit hook")
    args = parser.parse_args(argv)

    if args.install:
        install_hook()
        return 0

    allow = Allowlist(ALLOWLIST.read_text(encoding="utf-8"))
    if args.staged:
        findings = scan_staged(allow) + identity_findings(allow)
    elif args.history:
        findings = scan_history(allow)
    else:
        findings = scan_tracked(allow)

    if not findings:
        print("privacy: no personal data found")
        return 0
    for where, pattern, masked in findings:
        print(f"privacy: {where}: {pattern}: {masked!r}")
    print(
        f"privacy: {len(findings)} finding(s); scrub the value or explain it in "
        f"{ALLOWLIST.relative_to(REPO)}",
        file=sys.stderr,
    )
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

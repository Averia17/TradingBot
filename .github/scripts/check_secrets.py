"""Check staged files and local Git history without printing secret material."""

import fnmatch
import re
import subprocess
import sys
import tempfile
from collections import Counter

ENV_FILES = (".env", ".env.*", "*.env", "*.env.*")
KEY_FILES = (
    "*.key",
    "*.pem",
    "*.p12",
    "*.pfx",
    "*.pkcs8",
    "*.dpapi",
    "id_rsa",
    "id_dsa",
    "id_ecdsa",
    "id_ecdsa_sk",
    "id_ed25519",
    "id_ed25519_sk",
    "id.json",
    "keypair.json",
    "wallet-keypair.json",
    "wallet-key",
    "signer-key",
)
PATTERNS = {
    "private key block": rb"-----BEGIN (?:OPENSSH |RSA |EC |DSA |ENCRYPTED )?PRIVATE KEY-----\r?\n",
    "OpenAI token": rb"\bsk-(?:(?:proj|svcacct|admin)-)?[A-Za-z0-9_-]{32,}\b",
    "GitHub token": rb"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{55,})\b",
    "Telegram token": rb"\b[0-9]{7,14}:[A-Za-z0-9_-]{35}\b",
    "AWS access key ID": rb"\b(?:AKIA|ASIA)[A-Z0-9]{16}\b",
    "Google API key": rb"\bAIza[A-Za-z0-9_-]{35}\b",
    "Slack token": rb"\bxox[aboprs]-[A-Za-z0-9-]{15,}\b",
}
ASSIGNMENT = re.compile(
    rb"(?m)^[ \t]*(?:export[ \t]+)?(?:[A-Z_][A-Z_0-9]*_)?"
    rb"(?:PRIVATE_KEY|WALLET_SEED_B64|APPROVAL_SEED_B64|SEED_PHRASE|MNEMONIC|"
    rb"API_KEY|SECRET_ACCESS_KEY|BOT_TOKEN|REFRESH_TOKEN|WORKER_TOKEN|"
    rb"SCHEDULER_TOKEN|RESERVATION_TOKEN|DB_PASSWORD)[ \t]*=[ \t]*"
    rb"(['\"]?)([A-Za-z0-9_+./@%:-]{16,}={0,2})\1[ \t]*(?:#[^\r\n]*)?\r?$"
)


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL)


def sensitive_path(path):
    # Git paths use slash separators on every platform.
    parts = path.decode("utf-8", errors="replace").casefold().split("/")
    name = parts[-1]
    if ".secrets" in parts or any(fnmatch.fnmatchcase(name, pattern) for pattern in KEY_FILES):
        return True
    return not name.endswith(".example") and any(
        fnmatch.fnmatchcase(name, pattern) for pattern in ENV_FILES
    )


def git_objects(object_ids):
    if not object_ids:
        return
    with tempfile.TemporaryFile() as batch:
        batch.write(b"\n".join(sorted(object_ids)) + b"\n")
        batch.seek(0)
        with subprocess.Popen(
            ["git", "cat-file", "--batch"],
            stdin=batch,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
        ) as process:
            while header := process.stdout.readline():
                object_id, kind, size = header.split()
                content = process.stdout.read(int(size))
                if len(content) != int(size) or process.stdout.read(1) != b"\n":
                    raise ValueError("incomplete Git object")
                if kind in (b"blob", b"commit"):
                    yield object_id, content
            if process.wait():
                raise ValueError("unable to read Git objects")


def content_findings(content):
    for label, pattern in PATTERNS.items():
        if re.search(pattern, content):
            yield label
    for match in ASSIGNMENT.finditer(content):
        value = match[2].lower()
        if not value.startswith((b"replace-", b"example-", b"placeholder-")):
            yield "literal secret assignment"
            break


def check():
    history = git(
        "log",
        "--all",
        "--reflog",
        "--full-history",
        "-m",
        "--format=",
        "--name-only",
        "-z",
    )
    paths = {path.lstrip(b"\n") for path in history.split(b"\0")}
    object_ids = set(
        git("rev-list", "--all", "--reflog", "--objects", "--no-object-names").splitlines()
    )
    for entry in git("ls-files", "--stage", "-z").split(b"\0"):
        if entry:
            metadata, path = entry.split(b"\t", 1)
            mode, object_id, _ = metadata.split()
            paths.add(path)
            if mode != b"160000":  # A submodule commit belongs to the upstream repository.
                object_ids.add(object_id)

    blocked = sum(sensitive_path(path) for path in paths)
    if blocked:
        print(
            f"Secret guard: {blocked} environment or private-key path(s) in Git.",
            file=sys.stderr,
        )

    findings = Counter()
    for object_id, content in git_objects(object_ids):
        for label in content_findings(content):
            findings[label] += 1
            print(
                f"Secret guard: {label} candidate in Git object {object_id.decode('ascii')[:12]}.",
                file=sys.stderr,
            )

    if blocked or findings:
        print(
            "Review the index and Git history locally. File names and values are withheld.",
            file=sys.stderr,
        )
        return 1
    print("Secret guard: no matching secret filenames or values in the index or local history.")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(check())
    except (OSError, ValueError, subprocess.SubprocessError):
        sys.exit("Secret guard could not read the Git index or history.")

#!/usr/bin/env python3
"""Exercise the real CLI using isolated vaults and synthetic values only."""

import base64
import hashlib
import os
from pathlib import Path
import json
import subprocess
import sys
import tempfile
import urllib.request


def profiles(binary, root, password):
    """Use a temporary home: profiles are never looked up with --dir."""
    home = root / "home"
    project = home / "project"
    project.mkdir(parents=True, mode=0o700)
    config = home / ".config" / "workbench"
    env = {k: v for k, v in os.environ.items() if k != "WKB_PROFILE"} | {"HOME": str(home)}
    # The passphrase file also keeps every vault here out of the macOS Keychain.
    base = [str(binary), "--password-file", str(password)]

    def run(*args, cwd=project, data=None, code=0, **extra):
        result = subprocess.run([*base, *args], input=data, capture_output=True, cwd=cwd, env=env | extra, timeout=45)
        assert result.returncode == code, (args, result.returncode, result.stderr.decode())
        assert b"synthetic-secret" not in result.stdout + result.stderr, "plaintext disclosure"
        return (result.stdout + result.stderr).decode()

    def files(folder):
        return {p.name: p.read_bytes() for p in folder.iterdir() if p.is_file()}

    run("init", "--password")
    run("set", "app.token", "--stdin", data=b"synthetic-secret")
    run("set", "app.host", "--stdin", "--public", data=b"api.example.com")
    run("set", "personal.token", "--stdin", data=b"synthetic-secret")
    before = files(config)
    (project / ".wkb-profile").write_text("utremi\n")
    assert "wkb profile create utremi" in run("list", code=1), "missing profile fell back"
    run("profile", "create", "utremi", "--password")
    assert run("list") == "", "a new profile is not empty"
    assert "utremi\t" in run("profile", "current")
    assert files(config) == before, "default vault changed"
    assert "default" in run("profile", "current", WKB_PROFILE="default")
    run("list", WKB_PROFILE="../utremi", code=1)
    run("--profile", "default", "profile", "move", "app", "--to", "utremi", "--yes")
    assert run("list") == ".app.host\tstring\tpublic\n.app.token\tstring\tsecret\n"
    assert run("list", cwd=home) == ".personal.token\tstring\tsecret\n"
    assert "in profile utremi" in run("require", "personal.token", code=1)
    child = [sys.executable, "-c", "import os,sys; sys.exit(17 if os.environ['SMOKE_TOKEN']=='synthetic-secret' else 1)"]
    run("exec", "app.token=SMOKE_TOKEN", "--", *child, code=17)

    ui = subprocess.Popen([*base, "ui", "--no-open"], stdout=subprocess.PIPE, text=True, cwd=project, env=env)
    try:
        assert ui.stdout.readline() == "Profile: utremi\n"
        origin = ui.stdout.readline().split()[-1]
        launcher = Path(ui.stdout.readline().split(": ", 1)[1].strip())
        assert launcher.parent == config / "profiles" / "utremi"
        token = launcher.read_text().split("/#", 1)[1].split('"', 1)[0]
        headers = {"Origin": origin, "Content-Type": "application/json"}
        # An empty ProxyHandler keeps the loopback request away from any proxy.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPCookieProcessor())
        login = urllib.request.Request(origin + "/api/session", json.dumps({"token": token}).encode(), headers)
        headers["X-Workbench-CSRF"] = json.load(opener.open(login, timeout=10))["csrf"]
        listed = json.load(opener.open(urllib.request.Request(origin + "/api/list", headers=headers), timeout=10))
        assert listed["profile"] == "utremi" and [e["path"] for e in listed["entries"]] == [".app.host", ".app.token"]
    finally:
        ui.terminate()
        ui.wait(timeout=10)


def main():
    binary = Path(sys.argv[1]).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="workbench-smoke-") as directory:
        root = Path(directory)
        root.chmod(0o700)
        password = root / "passphrase"
        password.write_text("synthetic-smoke-passphrase-only")
        password.chmod(0o600)
        env = dict(os.environ)

        def run(vault, *args, data=None, code=0):
            result = subprocess.run(
                [str(binary), "--dir", str(root / vault), "--password-file", str(password), *args],
                input=data, capture_output=True, env=env, timeout=45,
            )
            assert result.returncode == code, (args, result.returncode, result.stderr.decode())
            assert b"synthetic-secret" not in result.stdout + result.stderr, "plaintext disclosure"
            return result.stdout

        run("sender", "init", "--password")
        run("recipient", "init", "--password")
        run("sender", "set", "service.token", "--stdin", data=b"synthetic-secret\n")
        run("sender", "set", "service.host", "--stdin", "--public", data=b"api.example.com")
        assert run("sender", "get", "service.token").strip() == b"***"
        assert run("sender", "get", "service.host").strip() == b"api.example.com"
        child = [sys.executable, "-c", "import os,sys; sys.exit(17 if os.environ['SMOKE_TOKEN']=='synthetic-secret\\n' else 1)"]
        run("sender", "exec", "service.token=SMOKE_TOKEN", "--", *child, code=17)

        def snapshot():
            return {p.name: hashlib.sha256(p.read_bytes()).digest() for p in (root / "sender").iterdir()}

        before = snapshot()
        sealed = run("sender", "seal", "--stdin", data=b"synthetic-secret\n")
        assert snapshot() == before, "seal persisted a value"
        body = b"".join(sealed.splitlines()[1:-1])
        assert base64.b64decode(body).startswith(b"age-encryption.org/v1\n")
        run("sender", "use", "-", "--env", "SMOKE_TOKEN", "--", *child, data=body, code=17)
        assert snapshot() == before, "use modified the vault"
        run("recipient", "use", "-", "--env", "SMOKE_TOKEN", "--", *child, data=body, code=1)
        corrupt = bytearray(base64.b64decode(body))
        corrupt[-1] ^= 1
        run("sender", "use", "-", "--env", "SMOKE_TOKEN", "--", *child, data=base64.b64encode(corrupt), code=1)
        run("recipient", "import", "-", "--yes", data=sealed, code=1)
        identity = run("recipient", "identity").decode().strip()
        shared = run("sender", "share", "service.token", "--to", identity)
        run("recipient", "import", "-", "--as", "received.token", "--yes", data=shared)
        run("recipient", "exec", "received.token=SMOKE_TOKEN", "--", *child, code=17)

        recovery = root / "recovery.wb"
        run("sender", "backup", "--out", str(recovery), "--backup-password-file", str(password))
        run("restored", "restore", str(recovery), "--password", "--backup-password-file", str(password))
        assert run("restored", "identity") == run("sender", "identity"), "recovery lost identity"
        run("restored", "exec", "service.token=SMOKE_TOKEN", "--", *child, code=17)
        run("restored", "use", "-", "--env", "SMOKE_TOKEN", "--", *child, data=body, code=17)
        run("sender", "install", "--dir", str(root / "bin"))
        installed = root / "bin" / "wkb"
        assert installed.read_bytes() == binary.read_bytes(), "installer changed the binary"
        run("sender", "skill", "install", "--dir", str(root / "skills"))
        assert (root / "skills" / "workbench" / "SKILL.md").is_file()
        run("sender", "doctor")
        profiles(binary, root, password)

        if sys.platform.startswith("linux"):
            def without_terminal(*args, stdin=subprocess.DEVNULL):
                return subprocess.run([str(binary), "--dir", str(root / "sender"), *args],
                                      stdin=stdin, capture_output=True, env=env, timeout=45)

            agent = ["exec", "service.token=SMOKE_TOKEN", "--", *child]
            locked = without_terminal(*agent)
            assert locked.returncode == 1 and b"wkb unlock" in locked.stderr, "locked vault opened"
            primary, secondary = os.openpty()
            try:
                os.write(primary, b"synthetic-smoke-passphrase-only\n")
                unlock = without_terminal("unlock", "--ttl", "1m", stdin=secondary)
            finally:
                os.close(secondary)
                os.close(primary)
            assert unlock.returncode == 0, unlock.stderr.decode()
            assert without_terminal(*agent).returncode == 17, "unlock did not reach another process"
            run("sender", "lock")
            assert without_terminal(*agent).returncode == 1, "lock kept the vault open"
    print("CLI smoke test passed: isolated vaults, transient use, sharing, recovery, installation and profiles.")


if __name__ == "__main__":
    main()

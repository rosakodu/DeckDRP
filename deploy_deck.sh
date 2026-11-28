#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "$0")"

host=${1:-10.42.0.2}
[[ "$host" =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || { echo "Invalid SSH hostname" >&2; exit 2; }
remote="deck@$host"
ssh_options=(-o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=5)

sudo_command="sudo -n"
tty=()
if ! ssh "${ssh_options[@]}" "$remote" 'sudo -n true 2>/dev/null'; then
    if [[ ! -t 0 ]]; then
        echo "Run deployment from a terminal to authorize sudo on Steam Deck." >&2
        exit 1
    fi
    sudo_command="sudo"
    tty=(-t)
fi
./package.sh
archive=$(ssh "${ssh_options[@]}" "$remote" 'mktemp --suffix=.zip /tmp/DeckDRD.XXXXXXXX')
[[ "$archive" =~ ^/tmp/DeckDRD\.[A-Za-z0-9]+\.zip$ ]]
cleanup() {
    ssh "${ssh_options[@]}" "$remote" "unlink '$archive'" || true
}
trap cleanup EXIT
scp "${ssh_options[@]}" DeckDRD.zip "$remote:$archive"

deployer=$(cat <<'PY'
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import zipfile
from pathlib import Path

home = Path("/home/deck/homebrew")
target = home / "plugins/DeckDRD"
settings = home / "settings/DeckDRD"
history = home / ".deckdrd-releases"
history.mkdir(mode=0o700, exist_ok=True)
release = Path(tempfile.mkdtemp(prefix="release-", dir=history))
previous = release / "previous"
settings_backup = release / "settings.json"
health = settings / "health.json"

def restart():
    subprocess.run(["systemctl", "restart", "plugin_loader"], check=True, timeout=30)

with tempfile.TemporaryDirectory(prefix="staging-", dir=history) as directory:
    working = Path(directory)
    with zipfile.ZipFile(sys.argv[1]) as z:
        required = {"DeckDRD/main.py", "DeckDRD/plugin.json", "DeckDRD/dist/index.js", "DeckDRD/bin/deckdrd-smb"}
        if not required.issubset(z.namelist()) or len(set(z.namelist())) != len(z.namelist()):
            raise ValueError("Invalid DeckDRD archive")
        for info in z.infolist():
            path = Path(info.filename)
            if not path.parts or path.parts[0] != "DeckDRD" or ".." in path.parts:
                raise ValueError("Archive entry outside DeckDRD")
            if stat.S_ISLNK(info.external_attr >> 16):
                raise ValueError("Archive contains a symbolic link")
        if z.testzip() is not None:
            raise ValueError("Damaged DeckDRD archive")
        z.extractall(working)
    incoming = working / "DeckDRD"
    if json.loads((incoming / "plugin.json").read_text())["name"] != "DeckDRD":
        raise ValueError("Unexpected plugin name")
    binary = incoming / "bin/deckdrd-smb"
    unpacked_mode = stat.S_IMODE(binary.stat().st_mode)
    try:
        binary.chmod(0o755)
        subprocess.run([binary, "-help"], check=True, timeout=5)
    finally:
        binary.chmod(unpacked_mode)

    settings_file = settings / "settings.json"
    had_settings = settings_file.is_file()
    if had_settings:
        shutil.copy2(settings_file, settings_backup)
        settings_backup.chmod(0o600)
    had_previous = target.exists()
    if had_previous:
        os.replace(target, previous)
    installed = False
    try:
        os.replace(incoming, target)
        installed = True
        started = time.time()
        restart()
        for _ in range(20):
            try:
                report = json.loads(health.read_text())
                if report["time"] >= started:
                    os.kill(report["pid"], 0)
                    if report["phase"] in ("running", "stopped", "waiting_for_network"):
                        print("DeckDRD status:", report["phase"])
                        print("Backup:", release)
                        break
                    if report["phase"] == "error":
                        raise RuntimeError(report["last_error"])
            except (OSError, ValueError, KeyError):
                pass
            time.sleep(1)
        else:
            raise RuntimeError("New DeckDRD did not report readiness")
    except (Exception, KeyboardInterrupt):
        subprocess.run(["systemctl", "stop", "plugin_loader"], timeout=30)
        if installed:
            os.replace(target, release / "failed")
        if had_previous:
            os.replace(previous, target)
        if had_settings:
            shutil.copy2(settings_backup, settings_file)
        else:
            settings_file.unlink(missing_ok=True)
        restart()
        raise
PY

)
quoted_deployer=$(python3 -c 'import shlex,sys; print(shlex.quote(sys.stdin.read()))' <<< "$deployer")
ssh "${ssh_options[@]}" "${tty[@]}" "$remote" "$sudo_command python3 -c $quoted_deployer '$archive'"

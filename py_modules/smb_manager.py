import errno
import json
import os
import pwd
import select
import stat
import struct
import subprocess
import tempfile
from pathlib import Path

from py_modules.network import Firewall


def write_json(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}-")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            json.dump(value, stream, indent=2)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        Path(temporary).unlink(missing_ok=True)


# Linux VFS capability revision 2, with only CAP_NET_BIND_SERVICE effective.
BIND_SERVICE_CAPABILITY = struct.pack("<IIIII", 0x02000001, 1 << 10, 0, 0, 0)


def prepare_server_binary(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o7022:
            raise PermissionError("Бинарник SMB должен принадлежать root и быть доступен для записи только ему")
        if stat.S_IMODE(info.st_mode) != 0o755:
            os.fchmod(fd, 0o755)
        try:
            capability = os.getxattr(fd, "security.capability")
        except OSError as error:
            if error.errno != errno.ENODATA:
                raise
            capability = None
        if capability != BIND_SERVICE_CAPABILITY:
            os.setxattr(fd, "security.capability", BIND_SERVICE_CAPABILITY)
    finally:
        os.close(fd)


class SmbManager:
    def __init__(self, plugin_dir, settings_dir, logger=None):
        self.bin_path = Path(plugin_dir) / "bin/deckdrd-smb"
        self.log_path = Path(settings_dir) / "smb.log"
        self.logger = logger
        self.proc = None
        self.firewall = Firewall()
        self.endpoints = []
        self.shares = []
        self.port = 445
        self.auth = None

    def is_running(self):
        return self.proc is not None and self.proc.poll() is None

    def _reply(self):
        if not select.select([self.proc.stdout], [], [], 4)[0]:
            raise TimeoutError("SMB не подтвердил готовность сокетов")
        response = self.proc.stdout.readline()
        if not response:
            detail = self.log_path.read_text(errors="replace").splitlines()[-1:]
            raise RuntimeError(detail[0] if detail else "SMB завершился при запуске")
        error = json.loads(response)["error"]
        if error:
            raise ValueError(error)

    def _start(self, state, auth):
        self.stop()
        options = {}
        if os.geteuid() == 0:
            prepare_server_binary(self.bin_path)
            account = pwd.getpwnam("deck")
            owner = (account.pw_uid, account.pw_gid)
            options = {"user": owner[0], "group": owner[1], "extra_groups": []}
        fd, temporary = tempfile.mkstemp(dir=self.log_path.parent, prefix=".smb-log-")
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as log:
                os.replace(temporary, self.log_path)
                self.proc = subprocess.Popen(
                    [self.bin_path, "-config", "-", "-control"],
                    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, **options,
                )
            self._send({**state, **auth})
        finally:
            Path(temporary).unlink(missing_ok=True)

    def _send(self, state):
        self.proc.stdin.write(json.dumps(state).encode() + b"\n")
        self.proc.stdin.flush()
        self._reply()

    @staticmethod
    def _state(endpoints, port, shares):
        interfaces = {}
        for endpoint in endpoints:
            entry = f'{endpoint["ip"]}:{port}'
            interface = endpoint["interface"]
            if entry in interfaces and interfaces[entry] != interface:
                raise ValueError(f"IPv4 {endpoint['ip']} назначен нескольким интерфейсам")
            interfaces[entry] = interface
        return {"listen": sorted(interfaces), "interfaces": interfaces, "shares": shares}

    def apply(self, settings, endpoints, shares):
        if not endpoints or not shares:
            self.stop()
            return
        port = settings["port"]
        auth = {
            "guest": settings["guest_mode"],
            "username": settings["username"],
            "password": settings["pin"],
            "device_id": settings["device_id"],
        }
        state = self._state(endpoints, port, shares)
        reconfigure = self.is_running() and self.auth == {**auth, "password": self.auth["password"]}
        pin_changed = reconfigure and self.auth["password"] != auth["password"]
        if pin_changed:
            state["pin_update"] = auth["password"]
        changed = self.endpoints != endpoints or self.shares != shares or self.port != port
        try:
            if reconfigure:
                if changed or pin_changed:
                    self._send(state)
            else:
                self._start(state, auth)
        except ValueError:
            if not reconfigure:
                self.stop()
            raise
        except Exception:
            self.stop()
            raise
        try:
            self.firewall.set_endpoints(endpoints, port)
        except Exception:
            if reconfigure:
                try:
                    if changed or pin_changed:
                        previous = self._state(self.endpoints, self.port, self.shares)
                        if pin_changed:
                            previous["pin_update"] = self.auth["password"]
                        self._send(previous)
                    self.firewall.set_endpoints(self.endpoints, self.port)
                except Exception:
                    self.stop()
            else:
                self.stop()
            raise
        self.endpoints, self.shares, self.port, self.auth = endpoints, shares, port, auth

    def stop(self):
        proc, self.proc = self.proc, None
        self.endpoints = []
        self.shares = []
        self.auth = None
        if proc is not None:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
            proc.stdin.close()
            proc.stdout.close()
        self.firewall.set_endpoints([], self.port)

import asyncio
import hashlib
import importlib
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import types
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from py_modules import dhcp, network
from py_modules.smb_manager import SmbManager


ROOT = Path(__file__).resolve().parents[1]
DECKY = types.SimpleNamespace(DECKY_PLUGIN_DIR=str(ROOT), logger=Mock())


def endpoint(ip="127.0.0.1"):
    return {"interface": "lo", "ip": ip}


def usb(connected, ip=""):
    return {
        "usb_connected": connected,
        "usb_endpoints": [endpoint(ip)] if ip else [],
        "wifi_endpoints": [],
    }


class TestDeckDrd(unittest.TestCase):
    def test_usb_dhcp_offers_and_acks_only_the_usb_address(self):
        header = bytearray(236)
        header[:4] = b"\x01\x01\x06\x00"
        header[4:8] = b"test"
        header[28:34] = b"\x02\x00\x00\x00\x00\x01"
        discover = bytes(header) + dhcp.COOKIE + bytes((53, 1, 1, 255))
        offer, destination = dhcp.make_reply(discover)
        self.assertEqual(destination, "255.255.255.255")
        self.assertEqual(offer[4:8], b"test")
        self.assertEqual(offer[16:20], dhcp.CLIENT)
        options = dhcp.decode_options(offer[240:])
        self.assertEqual(options[53], b"\x02")
        self.assertNotIn(3, options)
        self.assertNotIn(6, options)
        request = bytes(header) + dhcp.COOKIE + bytes((53, 1, 3, 50, 4)) + dhcp.CLIENT
        self.assertIsNone(dhcp.make_reply(request + bytes((54, 4)) + bytes(4) + b"\xff"))
        ack, _ = dhcp.make_reply(request + bytes((54, 4)) + dhcp.SERVER + b"\xff")
        self.assertEqual(dhcp.decode_options(ack[240:])[53], b"\x05")
        self.assertIsNone(dhcp.make_reply(discover[:-2]))

    def test_saved_address_does_not_mean_connected(self):
        link = {"ifname": "usb0", "flags": ["UP"], "addr_info": [
            {"family": "inet", "scope": "global", "local": "10.42.0.2"},
        ]}
        with patch.object(network, "_ip_links", return_value=[link]), patch.object(network, "_read_text", return_value="0"):
            status = network.get_usb_drd_status()
        self.assertFalse(status["usb_connected"])
        self.assertEqual(status["usb_endpoints"], [])

    def test_firewall_keeps_preexisting_rule_and_checks_errors(self):
        firewall = network.Firewall()
        result = lambda code=0, stdout="": subprocess.CompletedProcess([], code, stdout, "")
        with patch.object(network.shutil, "which", return_value="/usr/bin/firewall-cmd"),                 patch.object(firewall, "_run", side_effect=[result(), result(stdout="public"), result()]) as run:
            firewall.set_endpoints([endpoint()], 4445)
            self.assertIn('port="4445"', run.call_args.args[-1])
            self.assertEqual(firewall.owned, set())
            firewall.set_endpoints([], 4445)
            self.assertEqual(run.call_count, 3)
        with patch.object(network.shutil, "which", return_value="/usr/bin/firewall-cmd"),                 patch.object(firewall, "_run", return_value=result(7)):
            with self.assertRaises(subprocess.CalledProcessError):
                firewall.set_endpoints([endpoint()], 4445)


class TestPlugin(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        DECKY.DECKY_PLUGIN_SETTINGS_DIR = self.tmp.name
        with patch.dict(sys.modules, {"decky": DECKY}):
            self.module = importlib.import_module("main")
        self.plugin = self.module.Plugin()
        self.smb = Mock()
        self.smb.is_running.return_value = False
        self.scan = Mock(return_value=(usb(True, "10.42.0.2"), [], ""))
        self.plugin._scan = self.scan
        with patch.object(self.module, "SmbManager", return_value=self.smb):
            await self.plugin._main()
        self.addAsyncCleanup(self.plugin._unload)
        await asyncio.sleep(0)
        async with self.plugin.lock:
            pass

    async def test_autostart_on_load_and_manual_stop_until_reconnect(self):
        self.smb.apply.assert_called_once()
        await self.plugin.toggle_server(False)
        self.assertTrue(self.plugin.manual_off)
        self.smb.apply.reset_mock()
        self.plugin._refresh(self.plugin.settings, True)
        self.smb.apply.assert_not_called()
        self.scan.return_value = (usb(False), [], "")
        self.plugin._refresh(self.plugin.settings)
        self.scan.return_value = (usb(True, "10.42.0.2"), [], "")
        self.plugin._refresh(self.plugin.settings)
        self.smb.apply.assert_called_once()

    async def test_address_arrives_after_link_and_sd_share_is_reconfigured(self):
        self.scan.return_value = (usb(True), [], "")
        self.plugin._refresh(self.plugin.settings)
        self.assertEqual(self.plugin.phase, "waiting_for_network")
        card = {"id": "card", "name": "SDCard", "path": "/run/media/deck/test"}
        self.scan.return_value = (usb(True, "10.42.0.2"), [card], "")
        self.plugin._refresh(self.plugin.settings)
        self.assertEqual(self.smb.apply.call_args.args[2][-1], card)
        self.scan.return_value = (usb(True, "10.42.0.2"), [], "")
        self.plugin._refresh(self.plugin.settings)
        self.assertEqual(self.smb.apply.call_args.args[2], [{"name": "Deck", "path": "/home/deck"}])

    async def test_migration_and_invalid_update(self):
        path = self.plugin.settings_path
        path.write_text(json.dumps({"pin": "4821", "allow_wifi": True, "port": "invalid"}))
        self.plugin._load_settings()
        self.assertNotEqual(self.plugin.settings["pin"], "4821")
        self.assertTrue(self.plugin.settings["allow_wifi"])
        self.assertEqual(self.plugin.settings["port"], 445)
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.plugin._load_settings()
        old_settings = path.read_bytes()
        status = await self.plugin.save_settings({"port": 65536})
        self.assertTrue(status["last_error"])
        self.assertEqual(path.read_bytes(), old_settings)


@unittest.skipUnless(shutil.which("go") and shutil.which("smbclient"), "Go and smbclient required")
class TestSmbIntegration(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        cls.plugin = Path(tmp.name)
        binary = cls.plugin / "bin/deckdrd-smb"
        binary.parent.mkdir()
        subprocess.run(["go", "build", "-o", binary, "."], cwd=ROOT / "smb_server", check=True, timeout=60)

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.share = self.tmp / "share"
        self.share.mkdir()
        self.shares = [{"name": "Deck", "path": str(self.share)}]
        self.manager = SmbManager(self.plugin, self.tmp)
        self.manager.firewall = Mock()
        self.addCleanup(self.manager.stop)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.settings = {"port": self.port, "guest_mode": False, "username": "test", "pin": "48210000",
                         "device_id": "b7be0935-ee49-4af7-aa9c-cc007104b854"}

    def client(self, host, name, command, *, check=True):
        return subprocess.run(
            ["smbclient", f"//{host}/{name}", "-p", str(self.port), "-U", "test%48210000", "-c", command],
            capture_output=True, text=True, timeout=10, check=check,
        )

    def test_pin_change_preserves_session_and_rejects_old_pin_on_new_login(self):
        self.manager.apply(self.settings, [endpoint()], self.shares)
        source = self.tmp / "source"
        source.write_text("active SMB session")
        dest = self.tmp / "download"
        pid = self.manager.proc.pid
        args = ["smbclient", "//127.0.0.1/Deck", "-p", str(self.port)]
        with subprocess.Popen(args + ["-U", "test%48210000"], stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as client:
            try:
                client.stdin.write(f'put "{source}" old-session\n')
                client.stdin.flush()
                for _ in range(100):
                    uploaded = self.share / "old-session"
                    if uploaded.exists() and uploaded.stat().st_size == source.stat().st_size:
                        break
                    time.sleep(0.02)
                else:
                    self.fail("interactive SMB client did not upload before PIN change")
                self.manager.apply({**self.settings, "pin": "75319900"}, [endpoint()], self.shares)
                self.assertEqual(self.manager.proc.pid, pid)
                client.communicate(f'get old-session "{dest}"\nquit\n', timeout=5)
                self.assertEqual(dest.read_bytes(), source.read_bytes())
            finally:
                if client.poll() is None:
                    client.kill()
        self.assertIn("NT_STATUS_LOGON_FAILURE", self.client("127.0.0.1", "Deck", "ls", check=False).stdout)
        subprocess.run(args + ["-U", "test%75319900", "-c", "ls"], capture_output=True, check=True, timeout=5)

    def test_authenticated_share_listing(self):
        self.manager.apply(self.settings, [endpoint()], self.shares)
        result = subprocess.run(
            ["smbclient", "-g", "-L", "//127.0.0.1", "-p", str(self.port), "-U", "test%48210000"],
            capture_output=True, text=True, timeout=10, check=True,
        )
        self.assertIn("Disk|Deck|", result.stdout)

    def test_upload_download_and_move(self):
        self.manager.apply(self.settings, [endpoint()], self.shares)
        source = self.tmp / "source"
        source.write_bytes(os.urandom(2**21))
        destination = self.tmp / "download"
        self.client("127.0.0.1", "DECK", f'put "{source}" data; mkdir sub; rename data sub\\moved; get sub\\moved "{destination}"')
        self.assertTrue((self.share / "sub/moved").is_file())
        self.assertEqual(hashlib.sha256(source.read_bytes()).digest(), hashlib.sha256(destination.read_bytes()).digest())

    def test_update_listeners_and_shares_without_restarting(self):
        keep, remove = endpoint(), endpoint("127.0.0.2")
        self.manager.apply(self.settings, [keep, remove], self.shares)
        pid = self.manager.proc.pid
        with socket.create_connection(("127.0.0.1", self.port), timeout=1) as active:
            extra = self.tmp / "sd"
            extra.mkdir()
            (extra / "mounted.txt").write_text("card-A")
            shares = self.shares + [{"name": "SDCard", "path": str(extra), "id": "card-A"}]
            self.manager.apply(self.settings, [keep], shares)
            self.assertEqual(self.manager.proc.pid, pid)
            active.settimeout(0.1)
            with self.assertRaises(TimeoutError):
                active.recv(1)
        self.assertIn("mounted.txt", self.client("127.0.0.1", "SDCard", "ls").stdout)
        with self.assertRaises(OSError):
            socket.create_connection(("127.0.0.2", self.port), timeout=1)
        self.manager.apply(self.settings, [keep], self.shares)
        reply = self.client("127.0.0.1", "SDCard", "ls", check=False)
        self.assertIn("NT_STATUS_BAD_NETWORK_NAME", reply.stdout + reply.stderr)

    def test_start_on_occupied_port_rolls_back(self):
        with socket.socket() as held:
            held.bind(("127.0.0.1", self.port))
            held.listen()
            with self.assertRaisesRegex(RuntimeError, "address already in use"):
                self.manager.apply(self.settings, [endpoint()], self.shares)
        self.assertFalse(self.manager.is_running())
        self.assertEqual(self.manager.endpoints, [])
        self.assertTrue(all(not call.args[0] for call in self.manager.firewall.set_endpoints.call_args_list))
        self.manager.apply(self.settings, [endpoint()], self.shares)
        self.assertTrue(self.manager.is_running())


if __name__ == "__main__":
    unittest.main()

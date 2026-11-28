import asyncio
import json
import os
import re
import secrets
import sys
import time
import uuid
from pathlib import Path

import decky

if decky.DECKY_PLUGIN_DIR not in sys.path:
    sys.path.insert(0, decky.DECKY_PLUGIN_DIR)

from py_modules.dhcp import UsbDhcp
from py_modules.network import get_disk_usage, get_sd_cards, get_usb_drd_status
from py_modules.smb_manager import SmbManager, write_json
from py_modules.usb_gadget import (
    clear_existing_usb, clear_gadget, gadget_exists, owns_existing_usb, setup_existing_usb, setup_gadget,
)


DEFAULT_SETTINGS = {
    "enabled": False,
    "auto_start_usb": True,
    "guest_mode": False,
    "username": "deck",
    "pin": "",
    "port": 445,
    "allow_wifi": False,
    "share_home": True,
    "share_sd": True,
    "manage_usb": True,
    "usb_profile": "ecm",
}


def new_pin():
    return str(secrets.randbelow(90_000_000) + 10_000_000)


def valid_setting(key, value):
    if key not in DEFAULT_SETTINGS or type(value) is not type(DEFAULT_SETTINGS[key]):
        return False
    if key == "port":
        return 1 <= value <= 65535
    if key == "usb_profile":
        return value in ("ecm", "rndis")
    if key in ("username", "pin"):
        return bool(re.fullmatch(r"[^\x00-\x1f\x7f]{1,128}", value))
    return True


class Plugin:
    def _load_settings(self):
        path = self.settings_path
        loaded = {}
        try:
            candidate = json.loads(path.read_text(encoding="utf-8"))
            if isinstance(candidate, dict):
                loaded = candidate
        except FileNotFoundError:
            pass
        except (OSError, ValueError) as error:
            decky.logger.warning(f"DeckDRD settings: {error}")
        self.settings = DEFAULT_SETTINGS | {
            key: value for key, value in loaded.items() if valid_setting(key, value)
        }
        if self.settings["pin"] in ("", "4821", "0451"):
            self.settings["pin"] = new_pin()
        try:
            self.settings["device_id"] = str(uuid.UUID(loaded.get("device_id", "")))
        except (AttributeError, ValueError, TypeError):
            self.settings["device_id"] = str(uuid.uuid4())
        write_json(path, self.settings)

    async def _main(self):
        settings_dir = Path(decky.DECKY_PLUGIN_SETTINGS_DIR)
        self.settings_path = settings_dir / "settings.json"
        self._load_settings()
        (settings_dir / "smb_config.json").unlink(missing_ok=True)
        legacy_service = Path("/etc/avahi/services/deckdrd.service")
        if os.geteuid() == 0 and legacy_service.is_file() and not legacy_service.is_symlink():
            if "SteamDeck-DRD" in legacy_service.read_text() and "<type>_smb._tcp</type>" in legacy_service.read_text():
                legacy_service.unlink()
        self.smb = SmbManager(decky.DECKY_PLUGIN_DIR, settings_dir, decky.logger)
        self.dhcp = UsbDhcp(decky.logger)
        self.lock = asyncio.Lock()
        self.closing = asyncio.Event()
        self.network = {
            "drd_enabled": False, "udc_controllers": [], "usb_present": False,
            "usb_connected": False, "usb_ip": "", "wifi_ip": "", "hostname": "",
            "usb_endpoints": [], "wifi_endpoints": [], "usb_dhcp_active": False,
        }
        self.cards = []
        self.card_names = {}
        self.gadget_interface = ""
        self.manual_off = False
        self.auto_active = False
        self.retry_at = 0
        self.phase = "stopped"
        self.last_error = ""
        self.health = None
        self.monitor_task = asyncio.create_task(self._monitor())

    async def _monitor(self):
        while not self.closing.is_set():
            async with self.lock:
                await asyncio.to_thread(self._refresh, self.settings)
                report = (self.phase, self.last_error)
                if report != self.health:
                    try:
                        await asyncio.to_thread(write_json, self.settings_path.with_name("health.json"), {
                            "phase": self.phase, "last_error": self.last_error,
                            "pid": os.getpid(), "time": time.time(),
                        })
                        self.health = report
                    except OSError as error:
                        decky.logger.warning(f"DeckDRD diagnostics: {error}")
            try:
                await asyncio.wait_for(self.closing.wait(), timeout=3)
            except TimeoutError:
                pass

    async def _unload(self):
        self.closing.set()
        await self.monitor_task
        async with self.lock:
            try:
                await asyncio.to_thread(self.dhcp.stop)
                await asyncio.to_thread(self.smb.stop)
            finally:
                await asyncio.to_thread(clear_gadget)
                await asyncio.to_thread(clear_existing_usb, lower_link=False)

    def _scan(self, settings):
        if not settings["manage_usb"]:
            self.dhcp.stop()
            clear_gadget()
            clear_existing_usb()
            self.gadget_interface = ""
        net = get_usb_drd_status(self.gadget_interface)
        gadget_error = ""
        if settings["manage_usb"] and net["drd_enabled"]:
            try:
                if gadget_exists() or not net["usb_present"]:
                    self.gadget_interface = setup_gadget(settings["usb_profile"], settings["device_id"])
                elif not net["usb_endpoints"]:
                    setup_existing_usb(net["usb_interface"])
            except Exception as error:
                gadget_error = (getattr(error, "stderr", "") or str(error)).strip()
            net = get_usb_drd_status(self.gadget_interface)

        interface = net["usb_interface"]
        managed = settings["manage_usb"] and interface and (
            interface == self.gadget_interface or owns_existing_usb(interface)
        )
        dhcp_interface = interface if managed and net["usb_ip"] == "10.42.0.2" else ""
        try:
            self.dhcp.set_interface(dhcp_interface)
        except Exception as error:
            if not gadget_error:
                gadget_error = f"Автонастройка IP на ПК недоступна: {error}. Укажите 10.42.0.1/24 на ПК."
        net["usb_dhcp_active"] = bool(self.dhcp.thread and self.dhcp.thread.is_alive())
        cards = get_sd_cards()
        present = {(card["id"], card["path"]) for card in cards}
        self.card_names = {key: name for key, name in self.card_names.items() if key in present}
        names = set(self.card_names.values())
        for card in cards:
            key = (card["id"], card["path"])
            if key not in self.card_names:
                number = 1
                while ("SDCard" if number == 1 else f"SDCard_{number}") in names:
                    number += 1
                name = "SDCard" if number == 1 else f"SDCard_{number}"
                self.card_names[key] = name
                names.add(name)
            card["name"] = self.card_names[key]
        return net, cards, gadget_error

    def _refresh(self, settings, force=False):
        try:
            net, cards, gadget_error = self._scan(settings)
            was_connected = self.network["usb_connected"]
            connected = net["usb_connected"]
            if connected and not was_connected:
                self.manual_off = False
            if settings["auto_start_usb"] and not self.manual_off and connected and net["usb_endpoints"]:
                self.auto_active = True
            if not settings["auto_start_usb"] or self.manual_off or (
                not connected and not (settings["allow_wifi"] and net["wifi_endpoints"])
            ):
                self.auto_active = False
            changed = net != self.network or cards != self.cards
            self.network, self.cards = net, cards
            wants_smb = settings["enabled"] or self.auto_active
            endpoints = net["usb_endpoints"] + (net["wifi_endpoints"] if settings["allow_wifi"] else [])
            shares = [{"name": "Deck", "path": "/home/deck"}] if settings["share_home"] else []
            if settings["share_sd"]:
                shares.extend({"name": card["name"], "path": card["path"], "id": card["id"]} for card in cards)
            if not wants_smb or not endpoints:
                self.smb.stop()
                self.phase = "waiting_for_network" if wants_smb or (
                    settings["auto_start_usb"] and not self.manual_off
                ) else "stopped"
            elif not shares:
                self.smb.stop()
                raise ValueError("Нет доступных общих папок")
            elif force or changed or time.monotonic() >= self.retry_at:
                self.phase = "starting"
                self.smb.apply(settings, endpoints, shares)
                self.phase = "running"
            else:
                return False
            self.retry_at = 0
            self.last_error = gadget_error
            if gadget_error and self.phase != "running":
                self.phase = "error"
            return not gadget_error or not force
        except Exception as error:
            reason = getattr(error, "stderr", "") or str(error)
            if reason != self.last_error:
                decky.logger.error(f"DeckDRD: {reason}")
            self.phase = "error"
            self.last_error = reason.strip()
            self.retry_at = time.monotonic() + 9
            return False

    async def get_status(self):
        settings = {key: self.settings[key] for key in DEFAULT_SETTINGS}
        running = self.smb.is_running()
        endpoints = [
            {**endpoint, "port": self.smb.port} for endpoint in self.smb.endpoints
        ] if running else []
        return {
            "running": running,
            "phase": self.phase,
            "active_listen": ", ".join(f'{entry["ip"]}:{entry["port"]}' for entry in endpoints),
            "endpoints": endpoints,
            "shares": [share["name"] for share in self.smb.shares] if running else [],
            "last_error": self.last_error,
            "network": dict(self.network),
            "sd_cards": list(self.cards),
            "internal_disk": get_disk_usage("/home/deck"),
            "settings": settings,
        }

    async def get_settings(self):
        return {key: self.settings[key] for key in DEFAULT_SETTINGS}

    async def _apply_settings(self, patch, *, rollback=True):
        candidate = self.settings | patch
        ok = await asyncio.to_thread(self._refresh, candidate, True)
        error = self.last_error
        if ok or not rollback:
            try:
                await asyncio.to_thread(write_json, self.settings_path, candidate)
            except OSError as exc:
                error = str(exc)
            else:
                self.settings = candidate
                return
        await asyncio.to_thread(self._refresh, self.settings, True)
        self.last_error = error

    async def save_settings(self, new_settings):
        async with self.lock:
            if not isinstance(new_settings, dict) or any(
                key == "enabled" or not valid_setting(key, value) for key, value in new_settings.items()
            ):
                self.last_error = "Недопустимое значение настройки"
            else:
                await self._apply_settings(new_settings)
        return await self.get_status()

    async def toggle_server(self, enabled):
        async with self.lock:
            if type(enabled) is not bool:
                self.last_error = "Недопустимое состояние SMB"
            else:
                self.manual_off = not enabled
                await self._apply_settings({"enabled": enabled}, rollback=False)
        return await self.get_status()

    async def regenerate_pin(self):
        return await self.save_settings({"pin": new_pin()})

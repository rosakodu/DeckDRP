import json
import os
import shutil
import subprocess
from pathlib import Path

from py_modules.network import get_ipv4_endpoints
from py_modules.smb_manager import write_json


GADGETS = Path("/sys/kernel/config/usb_gadget")
UDC = Path("/sys/class/udc")
GADGET = GADGETS / "deckdrd-network"
ADDRESS = "10.42.0.2"
LEGACY_STATE = Path("/run/deckdrd/usb-network.json")


def _link_state(interface):
    directory = Path("/sys/class/net") / interface
    return int((directory / "ifindex").read_text()), int((directory / "flags").read_text(), 16) & 1 != 0


def _ip(*args):
    subprocess.run(["ip", *args], check=True, capture_output=True, text=True, timeout=3)


def setup_existing_usb(interface):
    if os.geteuid() != 0:
        return
    if not interface.startswith("usb") or not interface[3:].isdigit():
        return
    if shutil.which("nmcli"):
        response = subprocess.run(["nmcli", "-g", "GENERAL.STATE", "device", "show", interface],
                                  capture_output=True, text=True, timeout=2, check=True)
        if not response.stdout.startswith("10"):
            return
    addresses = get_ipv4_endpoints()
    if any(address["interface"] == interface for address in addresses):
        return
    if any(address["ip"] == ADDRESS for address in addresses):
        raise RuntimeError(f"{ADDRESS} уже назначен другому интерфейсу")
    ifindex, up = _link_state(interface)
    state = {"interface": interface, "ifindex": ifindex, "raised": not up}
    if LEGACY_STATE.exists():
        old = json.loads(LEGACY_STATE.read_text())
        if old["ifindex"] == ifindex and old["interface"] == interface:
            state = old
    write_json(LEGACY_STATE, state)
    if not up:
        _ip("link", "set", "dev", interface, "up")
    _ip("-4", "addr", "add", f"{ADDRESS}/24", "dev", interface)


def owns_existing_usb(interface):
    try:
        state = json.loads(LEGACY_STATE.read_text())
        return state["interface"] == interface and state["ifindex"] == _link_state(interface)[0]
    except FileNotFoundError:
        return False


def clear_existing_usb(*, lower_link=True):
    if not LEGACY_STATE.exists():
        return
    state = json.loads(LEGACY_STATE.read_text())
    interface = state["interface"]
    try:
        ifindex, up = _link_state(interface)
    except FileNotFoundError:
        ifindex, up = None, False
    if ifindex == state["ifindex"]:
        if {"interface": interface, "ip": ADDRESS} in get_ipv4_endpoints():
            _ip("-4", "addr", "del", f"{ADDRESS}/24", "dev", interface)
        if lower_link and up and state["raised"] and not any(
            address["interface"] == interface for address in get_ipv4_endpoints()
        ):
            _ip("link", "set", "dev", interface, "down")
    LEGACY_STATE.unlink(missing_ok=True)



def _write(path, value):
    path.write_text(f"{value}\n", encoding="ascii")


def gadget_exists():
    return GADGET.is_dir()


def clear_gadget():
    if not GADGET.is_dir():
        return
    udc = GADGET / "UDC"
    if udc.read_text().strip():
        _write(udc, "")
    config = GADGET / "configs/c.1"
    (GADGET / "os_desc/c.1").unlink(missing_ok=True)
    for profile in ("ecm", "rndis"):
        (config / f"{profile}.deckdrd").unlink(missing_ok=True)
    for directory in (
        config / "strings/0x409",
        config,
        GADGET / "functions/ecm.deckdrd",
        GADGET / "functions/rndis.deckdrd",
        GADGET / "strings/0x409",
        GADGET,
    ):
        if directory.exists():
            directory.rmdir()


def setup_gadget(profile, device_id):
    function = GADGET / f"functions/{profile}.deckdrd"
    if function.is_dir() and (GADGET / "UDC").read_text().strip():
        interface = (function / "ifname").read_text().strip()
    else:
        clear_gadget()
        controllers = sorted(UDC.iterdir()) if UDC.is_dir() else []
        if not controllers:
            return ""
        if any(address["ip"] == ADDRESS for address in get_ipv4_endpoints()):
            raise RuntimeError(f"{ADDRESS} уже назначен другому интерфейсу")
        if not GADGETS.is_dir():
            subprocess.run(["modprobe", "libcomposite"], check=True, capture_output=True, timeout=4)
        if not GADGETS.is_dir():
            raise RuntimeError("USB gadget configfs недоступен")
        occupied = {(entry / "UDC").read_text().strip() for entry in GADGETS.iterdir() if (entry / "UDC").is_file()}
        controller = next((entry.name for entry in controllers if entry.name not in occupied), None)
        if controller is None:
            raise RuntimeError("USB-контроллер уже занят другим gadget")
        GADGET.mkdir()
        try:
            _write(GADGET / "idVendor", "0x1d6b")
            _write(GADGET / "idProduct", "0x0104" if profile == "ecm" else "0x0105")
            strings = GADGET / "strings/0x409"
            strings.mkdir()
            _write(strings / "manufacturer", "DeckDRD")
            _write(strings / "product", f"DeckDRD USB Ethernet ({profile.upper()})")
            _write(strings / "serialnumber", device_id)
            config = GADGET / "configs/c.1"
            config.mkdir()
            function.mkdir()
            if profile == "rndis":
                _write(GADGET / "bDeviceClass", "0xef")
                _write(GADGET / "bDeviceSubClass", "0x02")
                _write(GADGET / "bDeviceProtocol", "0x01")
                _write(GADGET / "os_desc/use", 1)
                _write(GADGET / "os_desc/b_vendor_code", "0xcd")
                _write(GADGET / "os_desc/qw_sign", "MSFT100")
                _write(function / "os_desc/interface.rndis/compatible_id", "RNDIS")
                _write(function / "os_desc/interface.rndis/sub_compatible_id", "5162001")
                (GADGET / "os_desc/c.1").symlink_to(config)
            suffix = device_id.replace("-", "")[:8]
            mac = ":".join(suffix[index:index + 2] for index in range(0, 8, 2))
            _write(function / "dev_addr", f"02:{mac}:01")
            _write(function / "host_addr", f"02:{mac}:02")
            (config / function.name).symlink_to(function)
            _write(GADGET / "UDC", controller)
            interface = (function / "ifname").read_text().strip()
        except Exception:
            clear_gadget()
            raise
    if not interface:
        raise RuntimeError("USB gadget не создал Ethernet-интерфейс")
    addresses = get_ipv4_endpoints()
    if any(address["ip"] == ADDRESS and address["interface"] != interface for address in addresses):
        raise RuntimeError(f"{ADDRESS} уже назначен другому интерфейсу")
    if {"interface": interface, "ip": ADDRESS} not in addresses:
        _ip("-4", "addr", "add", f"{ADDRESS}/24", "dev", interface)
    if not _link_state(interface)[1]:
        _ip("link", "set", "dev", interface, "up")
    return interface

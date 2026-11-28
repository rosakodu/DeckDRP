import ipaddress
import json
import os
import re
import shutil
import socket
import subprocess
from pathlib import Path


def _read_text(path):
    try:
        return Path(path).read_text().strip()
    except OSError:
        return ""


def _ip_links():
    raw = subprocess.check_output(["ip", "-j", "addr", "show"], text=True, timeout=2)
    return json.loads(raw)


def ipv4_endpoints(links):
    return [
        {"interface": link["ifname"], "ip": address["local"]}
        for link in links
        for address in link.get("addr_info", [])
        if address["family"] == "inet" and address["scope"] == "global"
    ]


def get_ipv4_endpoints():
    return ipv4_endpoints(_ip_links())


def get_usb_drd_status(gadget_interface=""):
    udc = Path("/sys/class/udc")
    controllers = sorted(entry.name for entry in udc.iterdir()) if udc.is_dir() else []
    links = _ip_links()
    usb_name = gadget_interface or next(
        (link["ifname"] for link in links if re.fullmatch(r"usb\d+", link["ifname"])), ""
    )
    usb_link = next((link for link in links if link["ifname"] == usb_name), {})
    online = "LOWER_UP" in usb_link.get("flags", [])
    if usb_name:
        carrier = _read_text(Path("/sys/class/net") / usb_name / "carrier")
        if carrier:
            online = carrier == "1"
    usb = []
    wifi = []
    for link in links:
        name = link["ifname"]
        if name == usb_name and online:
            target = usb
        elif "LOWER_UP" in link.get("flags", []) and (
            Path("/sys/class/net", name, "wireless").exists()
            or Path("/sys/class/net", name, "phy80211").exists()
        ):
            target = wifi
        else:
            continue
        for address in link.get("addr_info", []):
            if address["family"] == "inet" and address["scope"] == "global":
                target.append({"interface": name, "ip": address["local"]})
    return {
        "drd_enabled": bool(controllers),
        "udc_controllers": controllers,
        "usb_present": bool(usb_link),
        "usb_interface": usb_name,
        "usb_connected": bool(usb_link and online),
        "usb_ip": usb[0]["ip"] if usb else "",
        "wifi_ip": wifi[0]["ip"] if wifi else "",
        "usb_endpoints": usb,
        "wifi_endpoints": wifi,
        "hostname": socket.gethostname() or "steamdeck",
    }


def get_disk_usage(path):
    try:
        stat = os.statvfs(path)
        gib = 1024 ** 3
        return {
            "total_gb": round(stat.f_blocks * stat.f_frsize / gib, 1),
            "free_gb": round(stat.f_bavail * stat.f_frsize / gib, 1),
        }
    except OSError:
        return {"total_gb": 0.0, "free_gb": 0.0}


def get_sd_cards():
    raw = subprocess.check_output(
        ["lsblk", "--json", "--list", "--output", "KNAME,LABEL,MOUNTPOINTS,UUID"],
        text=True, timeout=3,
    )
    cards = []
    for device in json.loads(raw)["blockdevices"]:
        if not re.fullmatch(r"mmcblk\d+(?:p\d+)?", device["kname"]):
            continue
        for mount in device["mountpoints"] or []:
            if not mount or not mount.startswith("/run/media/") or not os.path.ismount(mount):
                continue
            cards.append({
                "id": device["uuid"] or device["kname"],
                "label": device["label"] or Path(mount).name,
                "path": mount,
                **get_disk_usage(mount),
            })
    return sorted(cards, key=lambda card: (card["id"], card["path"]))


class Firewall:
    def __init__(self):
        self.owned = set()

    def _run(self, *args, check=True):
        return subprocess.run(
            ["firewall-cmd", *args], capture_output=True, text=True, timeout=3, check=check,
        )

    def set_endpoints(self, endpoints, port, *, protocol="tcp", allow_broadcast=False):
        wanted = set()
        if endpoints and shutil.which("firewall-cmd"):
            state = self._run("--state", check=False)
            if state.returncode != 0 and state.stdout.strip() != "not running":
                state.check_returncode()
            if state.returncode == 0:
                for endpoint in endpoints:
                    lookup = self._run(f'--get-zone-of-interface={endpoint["interface"]}', check=False)
                    zone = lookup.stdout.strip() if lookup.returncode == 0 else ""
                    if not zone or zone == "no zone":
                        zone = self._run("--get-default-zone").stdout.strip()
                    address = ipaddress.IPv4Address(endpoint["ip"])
                    destinations = [address]
                    if allow_broadcast:
                        destinations.append(ipaddress.IPv4Address("255.255.255.255"))
                    for destination in destinations:
                        rule = f'rule family="ipv4" destination address="{destination}/32" port port="{port}" protocol="{protocol}" accept'
                        wanted.add((zone, rule))
        added = set()
        try:
            for zone, rule in wanted - self.owned:
                query = self._run(f"--zone={zone}", f"--query-rich-rule={rule}", check=False)
                if query.returncode == 0:
                    continue
                if query.returncode != 1:
                    query.check_returncode()
                self._run(f"--zone={zone}", f"--add-rich-rule={rule}")
                added.add((zone, rule))
        except Exception:
            self.owned.update(added)
            raise
        self.owned.update(added)
        for zone, rule in self.owned - wanted:
            self._run(f"--zone={zone}", f"--remove-rich-rule={rule}")
            self.owned.remove((zone, rule))

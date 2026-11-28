import socket
import threading

from py_modules.network import Firewall


SERVER = socket.inet_aton("10.42.0.2")
CLIENT = socket.inet_aton("10.42.0.1")
MASK = socket.inet_aton("255.255.255.0")
COOKIE = bytes.fromhex("63825363")
UNASSIGNED = bytes(4)
LEASE_SECONDS = 3600


def decode_options(data):
    options = {}
    index = 0
    while index < len(data):
        code = data[index]
        index += 1
        if code == 255:
            return options
        if code == 0:
            continue
        if index >= len(data) or index + 1 + data[index] > len(data):
            return {}
        length = data[index]
        index += 1
        options[code] = data[index:index + length]
        index += length
    return {}


def make_reply(packet):
    if len(packet) < 240 or packet[:4] != b"\x01\x01\x06\x00":
        return None
    if packet[24:28] != UNASSIGNED or packet[236:240] != COOKIE:
        return None
    options = decode_options(packet[240:])
    requested_server = options.get(54)
    if requested_server is not None and requested_server != SERVER:
        return None
    kind = options.get(53)
    if kind == b"\x01":
        reply_kind = 2
    elif kind == b"\x03":
        requested = options.get(50, packet[12:16])
        if requested == CLIENT:
            reply_kind = 5
        elif requested_server == SERVER:
            reply_kind = 6
        else:
            return None
    else:
        return None
    header = bytearray(236)
    header[:4] = b"\x02\x01\x06\x00"
    header[4:12] = packet[4:12]
    header[28:44] = packet[28:44]
    options = bytes((53, 1, reply_kind, 54, 4)) + SERVER
    if reply_kind != 6:
        header[16:20] = CLIENT
        options += bytes((51, 4)) + LEASE_SECONDS.to_bytes(4, "big")
        options += bytes((1, 4)) + MASK
    address = "10.42.0.1" if reply_kind == 5 and packet[12:16] == CLIENT else "255.255.255.255"
    return (bytes(header) + COOKIE + options + b"\xff").ljust(300, b"\x00"), address


class UsbDhcp:
    def __init__(self, logger):
        self.logger = logger
        self.firewall = Firewall()
        self.interface = ""
        self.thread = None
        self.stop_event = None

    def set_interface(self, interface):
        if interface == self.interface and self.thread and self.thread.is_alive():
            return
        self.stop()
        if not interface:
            return
        sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        try:
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, interface.encode() + b"\x00")
            sock.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
            sock.bind(("", 67))
            sock.settimeout(0.25)
            self.firewall.set_endpoints(
                [{"interface": interface, "ip": "10.42.0.2"}], 67, protocol="udp", allow_broadcast=True,
            )
        except Exception:
            sock.close()
            self.firewall.set_endpoints([], 67)
            raise
        self.interface = interface
        self.stop_event = threading.Event()
        self.thread = threading.Thread(target=self._serve, args=(sock, self.stop_event), daemon=True)
        self.thread.start()

    def _serve(self, sock, stop_event):
        with sock:
            while not stop_event.is_set():
                try:
                    data, sender = sock.recvfrom(2048)
                except TimeoutError:
                    continue
                except OSError as error:
                    self.logger.warning(f"DeckDRD USB DHCP: {error}")
                    return
                if sender[1] != 68:
                    continue
                reply = make_reply(data)
                if reply:
                    packet, destination = reply
                    try:
                        sock.sendto(packet, (destination, 68))
                    except OSError:
                        continue

    def stop(self):
        if self.thread:
            self.stop_event.set()
            self.thread.join()
        self.thread = None
        self.stop_event = None
        self.interface = ""
        self.firewall.set_endpoints([], 67)

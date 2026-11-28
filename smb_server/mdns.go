package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	mdnsAddrStr   = "224.0.0.251:5353"
	dnsTypeA      = 1
	dnsTypePTR    = 12
	dnsTypeTXT    = 16
	dnsTypeSRV    = 33
	dnsTypeANY    = 255
	dnsClassIN    = 1
	dnsClassFlush = 0x8001
)

func startMDNS(ctx context.Context, serverName, hostLabel, onlyIP string, smbPort int) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var cerr error
			_ = c.Control(func(fd uintptr) {
				_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
				cerr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, unix.SO_REUSEPORT, 1)
				if cerr != nil {
					return
				}
				cerr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
				if cerr != nil {
					return
				}
				_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
				if ip := net.ParseIP(onlyIP).To4(); ip != nil {
					cerr = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, [4]byte(ip))
				}
			})
			return cerr
		},
	}

	pc, err := lc.ListenPacket(ctx, "udp4", ":5353")
	if err != nil {
		slog.Warn("mDNS unavailable", "err", err)
		return
	}
	defer pc.Close()

	udpConn, ok := pc.(*net.UDPConn)
	if !ok {
		return
	}
	mcastAddr, _ := net.ResolveUDPAddr("udp4", mdnsAddrStr)

	joined := make(map[string]net.IP)

	syncJoin := func() {
		rawConn, err := udpConn.SyscallConn()
		if err != nil {
			return
		}
		ifaces := activeIPv4Interfaces(onlyIP)
		for _, iface := range ifaces {
			ip := ifaceIPv4(iface, onlyIP)
			if ip == nil {
				continue
			}
			key := iface.Name + ":" + ip.String()
			if _, exists := joined[key]; exists {
				continue
			}
			var joinErr error
			controlErr := rawConn.Control(func(fd uintptr) {
				var mreq syscall.IPMreq
				copy(mreq.Multiaddr[:], net.ParseIP("224.0.0.251").To4())
				copy(mreq.Interface[:], ip.To4())
				joinErr = syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, &mreq)
			})
			if controlErr != nil || joinErr != nil {
				continue
			}
			joined[key] = ip
			sendMDNSAnnounce(udpConn, ip, mcastAddr, serverName, hostLabel, smbPort, 120)
		}
	}

	defer func() {
		for _, ip := range joined {
			sendMDNSAnnounce(udpConn, ip, mcastAddr, serverName, hostLabel, smbPort, 0)
		}
	}()
	nextJoin := time.Now()

	buf := make([]byte, 4096)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if time.Now().After(nextJoin) {
			syncJoin()
			nextJoin = time.Now().Add(5 * time.Second)
		}
		_ = udpConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, remote, err := udpConn.ReadFromUDP(buf)
		if err != nil || n < 12 {
			continue
		}
		flags := binary.BigEndian.Uint16(buf[2:4])
		if flags&0x8000 != 0 {
			continue
		}
		qName, qType, qClass, questionEnd := parseMDNSQuestion(buf[:n])
		if qName == "" || qClass&0x7fff != dnsClassIN {
			continue
		}
		replyIP := pickReplyIP(remote.IP, onlyIP)
		if replyIP == nil {
			continue
		}
		resp := buildMDNSResponse(qName, qType, serverName, hostLabel, smbPort, replyIP, 120)
		if len(resp) > 0 {
			dst := mcastAddr
			if remote.Port != 5353 {
				dst = remote
				copy(resp[:2], buf[:2])
				binary.BigEndian.PutUint16(resp[4:6], 1)
				question := buf[12:questionEnd]
				answer := append([]byte(nil), resp[12:]...)
				resp = append(append(resp[:12], question...), answer...)
			} else if qClass&0x8000 != 0 {
				dst = remote
			}
			_, _ = udpConn.WriteToUDP(resp, dst)
		}
	}
}

func pickReplyIP(remoteIP net.IP, onlyIP string) net.IP {
	if onlyIP != "" {
		return net.ParseIP(onlyIP).To4()
	}
	ifaces := activeIPv4Interfaces("")
	var fallback net.IP
	for _, iface := range ifaces {
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil || ip.IsLoopback() {
				continue
			}
			if fallback == nil {
				fallback = ip
			}
			if remoteIP != nil && ipNet.Contains(remoteIP) {
				return ip
			}
		}
	}
	return fallback
}

func sendMDNSAnnounce(conn *net.UDPConn, localIP net.IP, mcastAddr *net.UDPAddr, serverName string, hostLabel string, smbPort int, ttl uint32) {
	resp := buildMDNSResponse("_smb._tcp.local", dnsTypePTR, serverName, hostLabel, smbPort, localIP, ttl)
	if len(resp) > 0 {
		_, _ = conn.WriteToUDP(resp, mcastAddr)
	}
}

func parseMDNSQuestion(pkt []byte) (string, uint16, uint16, int) {
	if len(pkt) < 12 {
		return "", 0, 0, 0
	}
	qdCount := binary.BigEndian.Uint16(pkt[4:6])
	if qdCount == 0 {
		return "", 0, 0, 0
	}
	pos := 12
	var labels []string
	for pos < len(pkt) {
		l := int(pkt[pos])
		pos++
		if l == 0 {
			break
		}
		if l&0xC0 != 0 || pos+l > len(pkt) {
			return "", 0, 0, 0
		}
		labels = append(labels, string(pkt[pos:pos+l]))
		pos += l
	}
	if pos+4 > len(pkt) {
		return "", 0, 0, 0
	}
	qType := binary.BigEndian.Uint16(pkt[pos : pos+2])
	return strings.ToLower(strings.Join(labels, ".")), qType, binary.BigEndian.Uint16(pkt[pos+2 : pos+4]), pos + 4
}

func buildMDNSResponse(qName string, qType uint16, serverName string, hostLabel string, smbPort int, ip net.IP, ttl uint32) []byte {
	smbType := "_smb._tcp.local"
	smbInst := serverName + "._smb._tcp.local"
	devType := "_device-info._tcp.local"
	devInst := serverName + "._device-info._tcp.local"
	hostFQDN := hostLabel + ".local"

	var ans, add bytes.Buffer
	var anCount, arCount uint16

	switch {
	case qName == "_services._dns-sd._udp.local" && (qType == dnsTypePTR || qType == dnsTypeANY):
		appendPTR(&ans, "_services._dns-sd._udp.local", smbType, ttl)
		anCount++
	case qName == smbType && (qType == dnsTypePTR || qType == dnsTypeANY):
		appendPTR(&ans, smbType, smbInst, ttl)
		anCount++
		appendSRV(&add, smbInst, smbPort, hostFQDN, ttl)
		appendTXT(&add, smbInst, nil, ttl)
		appendA(&add, hostFQDN, ip, ttl)
		arCount += 3
	case strings.EqualFold(qName, smbInst):
		if qType == dnsTypeSRV || qType == dnsTypeANY {
			appendSRV(&ans, smbInst, smbPort, hostFQDN, ttl)
			anCount++
		}
		if qType == dnsTypeTXT || qType == dnsTypeANY {
			appendTXT(&ans, smbInst, nil, ttl)
			anCount++
		}
		appendA(&add, hostFQDN, ip, ttl)
		arCount++
	case qName == devType && (qType == dnsTypePTR || qType == dnsTypeANY):
		appendPTR(&ans, devType, devInst, ttl)
		anCount++
		appendTXT(&add, devInst, []string{"model=MacPro7,1"}, ttl)
		arCount++
	case strings.EqualFold(qName, devInst):
		appendTXT(&ans, devInst, []string{"model=MacPro7,1"}, ttl)
		anCount++
	case strings.EqualFold(qName, hostFQDN) && (qType == dnsTypeA || qType == dnsTypeANY):
		appendA(&ans, hostFQDN, ip, ttl)
		anCount++
	default:
		return nil
	}

	var pkt bytes.Buffer
	var hdr [12]byte
	binary.BigEndian.PutUint16(hdr[2:4], 0x8400)
	binary.BigEndian.PutUint16(hdr[6:8], anCount)
	binary.BigEndian.PutUint16(hdr[10:12], arCount)
	pkt.Write(hdr[:])
	pkt.Write(ans.Bytes())
	pkt.Write(add.Bytes())
	return pkt.Bytes()
}

func encodeDNSName(name string) []byte {
	var b bytes.Buffer
	for _, part := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if part == "" || len(part) > 63 {
			continue
		}
		b.WriteByte(byte(len(part)))
		b.WriteString(part)
	}
	b.WriteByte(0)
	return b.Bytes()
}

func appendRRHeader(b *bytes.Buffer, name string, rtype uint16, rclass uint16, ttl uint32, rdlen uint16) {
	b.Write(encodeDNSName(name))
	var tail [10]byte
	binary.BigEndian.PutUint16(tail[0:2], rtype)
	binary.BigEndian.PutUint16(tail[2:4], rclass)
	binary.BigEndian.PutUint32(tail[4:8], ttl)
	binary.BigEndian.PutUint16(tail[8:10], rdlen)
	b.Write(tail[:])
}

func appendPTR(b *bytes.Buffer, name string, target string, ttl uint32) {
	rdata := encodeDNSName(target)
	appendRRHeader(b, name, dnsTypePTR, dnsClassIN, ttl, uint16(len(rdata)))
	b.Write(rdata)
}

func appendSRV(b *bytes.Buffer, name string, port int, target string, ttl uint32) {
	t := encodeDNSName(target)
	var rdata bytes.Buffer
	var meta [6]byte
	binary.BigEndian.PutUint16(meta[4:6], uint16(port))
	rdata.Write(meta[:])
	rdata.Write(t)
	appendRRHeader(b, name, dnsTypeSRV, dnsClassFlush, ttl, uint16(rdata.Len()))
	b.Write(rdata.Bytes())
}

func appendTXT(b *bytes.Buffer, name string, entries []string, ttl uint32) {
	var rdata bytes.Buffer
	if len(entries) == 0 {
		rdata.WriteByte(0)
	} else {
		for _, e := range entries {
			if len(e) <= 255 {
				rdata.WriteByte(byte(len(e)))
				rdata.WriteString(e)
			}
		}
	}
	appendRRHeader(b, name, dnsTypeTXT, dnsClassFlush, ttl, uint16(rdata.Len()))
	b.Write(rdata.Bytes())
}

func appendA(b *bytes.Buffer, name string, ip net.IP, ttl uint32) {
	ip4 := ip.To4()
	if ip4 == nil {
		return
	}
	appendRRHeader(b, name, dnsTypeA, dnsClassFlush, ttl, 4)
	b.Write(ip4)
}

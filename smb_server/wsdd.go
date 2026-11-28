package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	wsddMulticastAddr = "239.255.255.250:3702"
)

const discoveryNS = "http://schemas.xmlsoap.org/ws/2005/04/discovery"

type discoveryMessage struct {
	Header struct {
		Action string `xml:"Action"`
		ID     string `xml:"MessageID"`
	} `xml:"Header"`
	Body struct {
		Probe   *struct{} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Probe"`
		Resolve *struct {
			Address string `xml:"EndpointReference>Address"`
		} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Resolve"`
	} `xml:"Body"`
}

func messageUUID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}

func escapeXML(value string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(value))
	return out.String()
}

func activeIPv4Interfaces(onlyIP string) []net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		if ifaceIPv4(iface, onlyIP) != nil {
			out = append(out, iface)
		}
	}
	return out
}

func ifaceIPv4(iface net.Interface, onlyIP string) net.IP {
	addrs, err := iface.Addrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipNet.IP.To4()
		if ip == nil || ip.IsLoopback() {
			continue
		}
		if onlyIP != "" && ip.String() != onlyIP {
			continue
		}
		return ip
	}
	return nil
}

func startWSDD(ctx context.Context, hostName string, workgroup string, onlyIP string, deviceID string) {
	if deviceID == "" {
		deviceID = messageUUID()
	}
	if workgroup == "" {
		workgroup = "WORKGROUP"
	}
	go startWSDDHTTP(ctx, hostName, workgroup, onlyIP, deviceID)

	mcastAddr, err := net.ResolveUDPAddr("udp4", wsddMulticastAddr)
	if err != nil {
		return
	}

	var mu sync.Mutex
	active := make(map[string]context.CancelFunc)

	syncIfaces := func() {
		ifaces := activeIPv4Interfaces(onlyIP)
		seen := make(map[string]bool)
		mu.Lock()
		defer mu.Unlock()
		for _, iface := range ifaces {
			ip := ifaceIPv4(iface, onlyIP)
			if ip == nil {
				continue
			}
			key := iface.Name + ":" + ip.String()
			seen[key] = true
			if _, exists := active[key]; !exists {
				ictx, cancel := context.WithCancel(ctx)
				active[key] = cancel
				go runWSDDInterface(ictx, iface, ip, mcastAddr, deviceID)
			}
		}
		for key, cancel := range active {
			if !seen[key] {
				cancel()
				delete(active, key)
			}
		}
	}

	syncIfaces()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			syncIfaces()
		}
	}
}

func runWSDDInterface(ctx context.Context, iface net.Interface, ip net.IP, mcastAddr *net.UDPAddr, deviceID string) {
	conn, err := net.ListenMulticastUDP("udp4", &iface, mcastAddr)
	if err != nil {
		slog.Warn("WS-Discovery multicast unavailable", "interface", iface.Name, "err", err)
		return
	}
	defer conn.Close()
	if raw, err := conn.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0) })
	}

	sendWSDDMulticast(ip, mcastAddr, buildHello(ip.String(), deviceID))
	defer sendWSDDMulticast(ip, mcastAddr, buildBye(deviceID))

	buf := make([]byte, 8192)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		var message discoveryMessage
		if xml.Unmarshal(buf[:n], &message) != nil || message.Header.ID == "" {
			continue
		}
		var reply string
		switch message.Header.Action {
		case discoveryNS + "/Probe":
			if message.Body.Probe != nil {
				reply = buildDiscoveryMatch("Probe", escapeXML(message.Header.ID), ip.String(), deviceID)
			}
		case discoveryNS + "/Resolve":
			if message.Body.Resolve != nil && message.Body.Resolve.Address == "urn:uuid:"+deviceID {
				reply = buildDiscoveryMatch("Resolve", escapeXML(message.Header.ID), ip.String(), deviceID)
			}
		}
		if reply != "" {
			_, _ = conn.WriteToUDP([]byte(reply), remote)
		}
	}
}

func sendWSDDMulticast(localIP net.IP, mcastAddr *net.UDPAddr, msg string) {
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: localIP}, mcastAddr)
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(msg))
}

func startWSDDHTTP(ctx context.Context, hostName string, workgroup string, onlyIP string, deviceID string) {
	addr := ":5357"
	if onlyIP != "" {
		addr = onlyIP + ":5357"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/"+deviceID {
			http.NotFound(w, r)
			return
		}
		var message discoveryMessage
		err := xml.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&message)
		if err != nil || message.Header.ID == "" {
			http.Error(w, "Invalid discovery request", http.StatusBadRequest)
			return
		}
		relatesTo := escapeXML(message.Header.ID)
		w.Header().Set("Content-Type", "application/soap+xml; charset=utf-8")
		_, _ = w.Write([]byte(buildMetadataResponse(relatesTo, escapeXML(hostName), escapeXML(workgroup), deviceID)))
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Warn("WS-Discovery HTTP unavailable", "err", err)
	}
}

func buildHello(bindIP string, deviceID string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope" xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:wsdp="http://schemas.xmlsoap.org/ws/2006/02/devprof" xmlns:pub="http://schemas.microsoft.com/windows/pub/2005/07"><soap:Header><wsa:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsa:To><wsa:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Hello</wsa:Action><wsa:MessageID>urn:uuid:%s</wsa:MessageID></soap:Header><soap:Body><wsd:Hello><wsa:EndpointReference><wsa:Address>%s</wsa:Address></wsa:EndpointReference><wsd:Types>wsdp:Device pub:Computer</wsd:Types><wsd:XAddrs>http://%s:5357/%s</wsd:XAddrs><wsd:MetadataVersion>1</wsd:MetadataVersion></wsd:Hello></soap:Body></soap:Envelope>`, messageUUID(), "urn:uuid:"+deviceID, bindIP, deviceID)
}

func buildBye(deviceID string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope" xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery"><soap:Header><wsa:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsa:To><wsa:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Bye</wsa:Action><wsa:MessageID>urn:uuid:%s</wsa:MessageID></soap:Header><soap:Body><wsd:Bye><wsa:EndpointReference><wsa:Address>%s</wsa:Address></wsa:EndpointReference></wsd:Bye></soap:Body></soap:Envelope>`, messageUUID(), "urn:uuid:"+deviceID)
}

func buildDiscoveryMatch(kind, relatesTo, bindIP, deviceID string) string {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope" xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:wsd="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:wsdp="http://schemas.xmlsoap.org/ws/2006/02/devprof" xmlns:pub="http://schemas.microsoft.com/windows/pub/2005/07">`)
	b.WriteString(`<soap:Header><wsa:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</wsa:To>`)
	fmt.Fprintf(&b, `<wsa:Action>%s/%sMatches</wsa:Action>`, discoveryNS, kind)
	b.WriteString(fmt.Sprintf(`<wsa:MessageID>urn:uuid:%s</wsa:MessageID><wsa:RelatesTo>%s</wsa:RelatesTo></soap:Header>`, messageUUID(), relatesTo))
	b.WriteString(`<soap:Body>`)
	if kind == "Probe" {
		b.WriteString(`<wsd:ProbeMatches>`)
	}
	fmt.Fprintf(&b, `<wsd:%sMatch>`, kind)
	b.WriteString(fmt.Sprintf(`<wsa:EndpointReference><wsa:Address>%s</wsa:Address></wsa:EndpointReference>`, "urn:uuid:"+deviceID))
	b.WriteString(`<wsd:Types>wsdp:Device pub:Computer</wsd:Types>`)
	b.WriteString(fmt.Sprintf(`<wsd:XAddrs>http://%s:5357/%s</wsd:XAddrs><wsd:MetadataVersion>1</wsd:MetadataVersion>`, bindIP, deviceID))
	fmt.Fprintf(&b, `</wsd:%sMatch>`, kind)
	if kind == "Probe" {
		b.WriteString(`</wsd:ProbeMatches>`)
	}
	b.WriteString(`</soap:Body></soap:Envelope>`)
	return b.String()
}

func buildMetadataResponse(relatesTo string, hostName string, workgroup string, deviceID string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope" xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:wsx="http://schemas.xmlsoap.org/ws/2004/09/mex" xmlns:wsdp="http://schemas.xmlsoap.org/ws/2006/02/devprof" xmlns:pub="http://schemas.microsoft.com/windows/pub/2005/07"><soap:Header><wsa:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</wsa:To><wsa:Action>http://schemas.xmlsoap.org/ws/2004/09/transfer/GetResponse</wsa:Action><wsa:MessageID>urn:uuid:%s</wsa:MessageID><wsa:RelatesTo>%s</wsa:RelatesTo></soap:Header><soap:Body><wsx:Metadata><wsx:MetadataSection Dialect="http://schemas.xmlsoap.org/ws/2006/02/devprof/ThisModel"><wsdp:ThisModel><wsdp:Manufacturer>Valve</wsdp:Manufacturer><wsdp:ModelName>Steam Deck</wsdp:ModelName></wsdp:ThisModel></wsx:MetadataSection><wsx:MetadataSection Dialect="http://schemas.xmlsoap.org/ws/2006/02/devprof/ThisDevice"><wsdp:ThisDevice><wsdp:FriendlyName>%s</wsdp:FriendlyName><wsdp:FirmwareVersion>1.0</wsdp:FirmwareVersion><wsdp:SerialNumber>1</wsdp:SerialNumber></wsdp:ThisDevice></wsx:MetadataSection><wsx:MetadataSection Dialect="http://schemas.xmlsoap.org/ws/2006/02/devprof/Relationship"><wsdp:Relationship Type="http://schemas.xmlsoap.org/ws/2006/02/devprof/host"><wsdp:Host><wsa:EndpointReference><wsa:Address>%s</wsa:Address></wsa:EndpointReference><wsdp:Types>pub:Computer</wsdp:Types><pub:Computer>%s/Workgroup:%s</pub:Computer></wsdp:Host></wsdp:Relationship></wsx:MetadataSection></wsx:Metadata></soap:Body></soap:Envelope>`, messageUUID(), relatesTo, hostName, "urn:uuid:"+deviceID, hostName, workgroup)
}

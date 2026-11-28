package main

import (
	"encoding/binary"
	"encoding/xml"
	"net"
	"testing"
)

func TestWSDiscoveryProbeAndReplies(t *testing.T) {
	const request = `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"
	xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing"
	xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">
	<s:Header><a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</a:Action>
	<a:MessageID>urn:uuid:test</a:MessageID></s:Header>
	<s:Body><d:Probe/></s:Body></s:Envelope>`
	var message discoveryMessage
	if err := xml.Unmarshal([]byte(request), &message); err != nil {
		t.Fatal(err)
	}
	if message.Header.Action != discoveryNS+"/Probe" || message.Body.Probe == nil {
		t.Fatalf("incorrectly parsed Probe: %+v", message)
	}
	device := messageUUID()
	for _, kind := range []string{"Probe", "Resolve"} {
		reply := buildDiscoveryMatch(kind, "urn:uuid:test", "10.42.0.2", device)
		if err := xml.Unmarshal([]byte(reply), &message); err != nil || message.Header.Action != discoveryNS+"/"+kind+"Matches" {
			t.Fatalf("invalid %s reply: %+v, %v", kind, message, err)
		}
	}
}

func TestMDNSQuestionAndResponse(t *testing.T) {
	packet := make([]byte, 12)
	binary.BigEndian.PutUint16(packet[4:6], 1)
	packet = append(packet, encodeDNSName("_smb._tcp.local")...)
	packet = append(packet, 0, dnsTypePTR, 0, dnsClassIN)
	name, kind, class, end := parseMDNSQuestion(packet)
	if name != "_smb._tcp.local" || kind != dnsTypePTR || class != dnsClassIN || end != len(packet) {
		t.Fatalf("invalid question: %s %d %d %d", name, kind, class, end)
	}
	reply := buildMDNSResponse(name, kind, "Deck", "deck", 445, net.ParseIP("10.42.0.2"), 120)
	if len(reply) < 12 || binary.BigEndian.Uint16(reply[6:8]) != 1 || binary.BigEndian.Uint16(reply[10:12]) != 3 {
		t.Fatalf("invalid DNS-SD response: %v", reply)
	}
}

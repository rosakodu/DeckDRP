package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

func advertiseSMB(ctx context.Context, name, ip string, port int) {
	if len(activeIPv4Interfaces(ip)) == 0 {
		return
	}
	host := "deckdrd-" + strings.ReplaceAll(ip, ".", "-")
	instance := fmt.Sprintf("%s (%s)", name, ip)
	if !publishAvahi(ctx, instance, host, ip, port) && ctx.Err() == nil {
		startMDNS(ctx, instance, host, ip, port)
	}
}

func publishAvahi(ctx context.Context, name, host, ip string, port int) bool {
	interfaces := activeIPv4Interfaces(ip)
	if len(interfaces) == 0 {
		return false
	}
	iface := int32(interfaces[0].Index)
	bus, err := dbus.ConnectSystemBus()
	if err != nil {
		return false
	}
	defer bus.Close()
	const destination = "org.freedesktop.Avahi"
	const entry = destination + ".EntryGroup."
	create, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var path dbus.ObjectPath
	if err := bus.Object(destination, "/").CallWithContext(create, destination+".Server.EntryGroupNew", 0).Store(&path); err != nil {
		return false
	}
	group := bus.Object(destination, path)
	protocol := int32(0)
	flags := uint32(0)
	fqdn := host + ".local"
	for _, call := range []struct {
		name string
		args []any
	}{
		{"AddAddress", []any{iface, protocol, flags, fqdn, net.ParseIP(ip).String()}},
		{"AddService", []any{iface, protocol, flags, name, "_smb._tcp", "", fqdn, uint16(port), [][]byte{}}},
		{"Commit", nil},
	} {
		if err := group.CallWithContext(create, entry+call.name, 0, call.args...).Err; err != nil {
			slog.Warn("Avahi publication failed", "address", ip, "err", err)
			return false
		}
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return true
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			var state int32
			err := group.CallWithContext(check, entry+"GetState", 0).Store(&state)
			cancel()
			if err != nil || state >= 3 {
				return false
			}
		}
	}
}

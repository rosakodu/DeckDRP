package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
	"syscall"

	"github.com/sonroyaalmerol/go-smb-server/smb/auth"
	"github.com/sonroyaalmerol/go-smb-server/smb/ntlmssp"
	"github.com/sonroyaalmerol/go-smb-server/smb/server"
	"github.com/sonroyaalmerol/go-smb-server/smb/vfs"
)

type ShareConfig struct {
	Name string `json:"name"`
	Path string `json:"path"`
	ID   string `json:"id"`
}

type serverState struct {
	Listen     []string          `json:"listen"`
	Interfaces map[string]string `json:"interfaces"`
	Shares     []ShareConfig     `json:"shares"`
	PIN        *string           `json:"pin_update,omitempty"`
}

type ServerConfig struct {
	serverState
	ListenAddr string `json:"listen_addr"`
	ServerName string `json:"server_name"`
	Workgroup  string `json:"workgroup"`
	Guest      bool   `json:"guest"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	DeviceID   string `json:"device_id"`
}

type serverReply struct {
	Error string `json:"error"`
}

func interfaceListener(iface string) net.ListenConfig {
	if iface == "" {
		return net.ListenConfig{}
	}
	return net.ListenConfig{Control: func(_, _ string, socket syscall.RawConn) error {
		var bindErr error
		if err := socket.Control(func(fd uintptr) { bindErr = unix.BindToDevice(int(fd), iface) }); err != nil {
			return err
		}
		return bindErr
	}}
}

func main() {
	cfgPath := flag.String("config", "", "path to JSON config")
	control := flag.Bool("control", false, "accept updates on stdin and acknowledge on stdout")
	flag.Parse()

	if err := run(*cfgPath, *control); err != nil {
		slog.Error("SMB server failed", "err", err)
		os.Exit(1)
	}
}

func run(path string, control bool) error {
	decoder := json.NewDecoder(os.Stdin)
	var cfg ServerConfig
	if path == "-" && control {
		if err := decoder.Decode(&cfg); err != nil {
			return err
		}
	} else {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return err
		}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = "STEAMDECK"
	}
	if cfg.Workgroup == "" {
		cfg.Workgroup = "WORKGROUP"
	}
	if cfg.DeviceID == "" {
		cfg.DeviceID = messageUUID()
	}
	if cfg.Listen == nil && cfg.ListenAddr != "" {
		cfg.Listen = []string{cfg.ListenAddr}
	}
	if len(cfg.Listen) == 0 || len(cfg.Shares) == 0 {
		return errors.New("a listen address and a share are required")
	}
	factory := func(password string) auth.Factory {
		if cfg.Guest {
			return auth.AlwaysAllowFactory()
		}
		creds := ntlmssp.NewMemoryCredentials()
		creds.Add(cfg.Workgroup, cfg.Username, password)
		return ntlmssp.NewServer(creds, cfg.ServerName)
	}
	srv, err := server.New(server.WithMaxCredits(8192), server.WithAuth(factory(cfg.Password)))
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	type binding struct {
		stop     context.CancelFunc
		listener net.Listener
		iface    string
	}
	active := make(map[string]binding)
	roots := make(map[ShareConfig]*vfs.LocalBackend)
	var workers sync.WaitGroup
	listenError := make(chan error, 1)
	defer func() {
		cancel()
		workers.Wait()
		for _, root := range roots {
			_ = root.Close()
		}
	}()
	apply := func(state serverState) error {
		pending := make(map[string]net.Listener)
		opened := make(map[ShareConfig]*vfs.LocalBackend)
		defer func() {
			for _, ln := range pending {
				_ = ln.Close()
			}
			for _, root := range opened {
				_ = root.Close()
			}
		}()
		wanted := make(map[string]bool)
		for _, address := range state.Listen {
			host, port, err := net.SplitHostPort(address)
			if err != nil || net.ParseIP(host).To4() == nil || host == "0.0.0.0" || port == "0" {
				return fmt.Errorf("invalid IPv4 listen address %q", address)
			}
			wanted[address] = true
			iface := state.Interfaces[address]
			if previous := active[address]; previous.listener != nil && previous.iface == iface {
				continue
			}
			if pending[address] != nil {
				continue
			}
			config := interfaceListener(iface)
			ln, err := config.Listen(ctx, "tcp4", address)
			if err != nil {
				return err
			}
			pending[address] = ln
		}
		shares := make([]vfs.Share, 0, len(state.Shares))
		nextRoots := make(map[ShareConfig]*vfs.LocalBackend)
		for _, config := range state.Shares {
			root := roots[config]
			if root == nil {
				root, err = vfs.NewLocalBackend(config.Path)
				if err != nil {
					return fmt.Errorf("open share %q: %w", config.Name, err)
				}
				opened[config] = root
			}
			nextRoots[config] = root
			shares = append(shares, vfs.NewDiskShare(config.Name, root))
		}
		if err := srv.SetShares(shares); err != nil {
			return err
		}
		for config, root := range roots {
			if nextRoots[config] == nil {
				_ = root.Close()
			}
		}
		roots = nextRoots
		clear(opened)
		for address, member := range active {
			if !wanted[address] || pending[address] != nil {
				member.stop()
				_ = member.listener.Close()
				delete(active, address)
			}
		}
		for address, ln := range pending {
			bindCtx, stop := context.WithCancel(ctx)
			active[address] = binding{stop: stop, listener: ln, iface: state.Interfaces[address]}
			host, port, _ := net.SplitHostPort(address)
			smbPort, _ := strconv.Atoi(port)
			workers.Go(func() {
				if err := srv.Serve(bindCtx, ln); err != nil {
					select {
					case listenError <- fmt.Errorf("SMB listener %s: %w", address, err):
					default:
					}
				}
			})
			if smbPort == 445 {
				workers.Go(func() { startWSDD(bindCtx, cfg.ServerName, cfg.Workgroup, host, cfg.DeviceID) })
			}
			workers.Go(func() { advertiseSMB(bindCtx, cfg.ServerName, host, smbPort) })
			delete(pending, address)
		}
		return nil
	}

	if err := apply(cfg.serverState); err != nil {
		return err
	}
	if !control {
		select {
		case <-ctx.Done():
			return nil
		case err := <-listenError:
			return err
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	if err := encoder.Encode(serverReply{}); err != nil {
		return err
	}
	updates := make(chan serverState)
	readError := make(chan error, 1)
	go func() {
		for {
			var state serverState
			if err := decoder.Decode(&state); err != nil {
				readError <- err
				return
			}
			select {
			case updates <- state:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-listenError:
			return err
		case err := <-readError:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case state := <-updates:
			reply := serverReply{}
			if err := apply(state); err != nil {
				reply.Error = err.Error()
			} else if state.PIN != nil {
				srv.SetAuth(factory(*state.PIN))
			}
			if err := encoder.Encode(reply); err != nil {
				return err
			}
		}
	}
}

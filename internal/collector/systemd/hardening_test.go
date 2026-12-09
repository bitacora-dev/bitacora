package systemd

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestDialSystemBusDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bus")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+path)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = dialSystemBus(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("dial did not honor deadline")
	}
	select {
	case conn := <-accepted:
		conn.Close()
	default:
	}
}

func TestCleanDescription(t *testing.T) {
	got := cleanDescription("hello\nworld\x00\u0085 café")
	if got != "helloworld café" {
		t.Fatalf("got %q", got)
	}
}

func TestParseBusAddress(t *testing.T) {
	tests := []struct {
		address, network, target string
		invalid                  bool
	}{
		{"unix:path=/run/dbus/socket", "unix", "/run/dbus/socket", false},
		{"unix:abstract=private", "unix", "@private", false},
		{"unix:path=/run/bus,abstract=private", "", "", true},
		{"tcp:host=127.0.0.1,port=123,family=ipv4", "tcp4", "127.0.0.1:123", false},
		{"tcp:host=::1,port=123,family=ipv6", "tcp6", "[::1]:123", false},
		{"tcp:host=localhost,port=123,family=bad", "", "", true},
		{"tcp:port=123", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			network, target, err := parseBusAddress(tt.address)
			if (err != nil) != tt.invalid || network != tt.network || target != tt.target {
				t.Fatalf("got %q %q %v", network, target, err)
			}
		})
	}
}

func TestSystemBusAddressDarwin(t *testing.T) {
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", "/custom/bus")
	if got := systemBusAddress("darwin"); got != "unix:path=/custom/bus" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", "")
	if got := systemBusAddress("darwin"); got != "unix:path=/opt/local/var/run/dbus/system_bus_socket" {
		t.Fatalf("got %q", got)
	}
}

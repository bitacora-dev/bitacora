package systemd

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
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
	// The listener's address is passed directly rather than through
	// DBUS_SYSTEM_BUS_ADDRESS, which darwin's discovery ignores: the deadline
	// logic is exercised the same way on every OS.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = dialBusAddress(ctx, "unix:path="+path)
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
	tests := []struct {
		name, in, want string
	}{
		{"legitimate description survives unchanged", "Daily apt download activities (café, 日本語, עברית)", "Daily apt download activities (café, 日本語, עברית)"},
		{"newline, NUL and NEL", "hello\nworld\x00\u0085 café", "helloworld café"},
		{"terminal escape sequence", "ok\x1b[31mred\x1b[0m", "ok[31mred[0m"},
		{"tab and carriage return", "a\tb\rc", "abc"},
		{"invalid UTF-8 becomes U+FFFD", "bad\xffbyte", "bad\ufffdbyte"},
		{"line and paragraph separators", "one\u2028two\u2029three", "onetwothree"},
		{"bidi override and isolate", "safe\u202egpj.exe\u2066x\u2069", "safegpj.exex"},
		{"bidi marks", "a\u200eb\u200fc\u061cd", "abcd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanDescription(tt.in); got != tt.want {
				t.Fatalf("cleanDescription(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCleanDescriptionTruncatesAfterStripping(t *testing.T) {
	in := strings.Repeat("\x1b", 10) + strings.Repeat("é", maxDescriptionLen+10)
	got := cleanDescription(in)
	if want := strings.Repeat("é", maxDescriptionLen); got != want {
		t.Fatalf("got %d runes, want %d", utf8.RuneCountInString(got), maxDescriptionLen)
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

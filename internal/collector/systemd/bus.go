package systemd

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"runtime"
	"strings"

	"github.com/godbus/dbus/v5"
)

// The D-Bus names this package uses. They are the closed allowlist ADR-0031
// and ADR-0012 require: one method that lists units and one that reads
// properties. allowlist_test.go fails if any other systemd method name, or
// any other org.freedesktop literal, appears in the package. Do not add a
// method here without an ADR: anything that starts, stops, reloads, kills,
// resets or edits a unit is out of bounds for this product.
const (
	busName     = "org.freedesktop.systemd1"
	managerPath = "/org/freedesktop/systemd1"

	methodListUnitsByPatterns = "org.freedesktop.systemd1.Manager.ListUnitsByPatterns"
	methodGetAll              = "org.freedesktop.DBus.Properties.GetAll"

	ifaceUnit    = "org.freedesktop.systemd1.Unit"
	ifaceTimer   = "org.freedesktop.systemd1.Timer"
	ifaceService = "org.freedesktop.systemd1.Service"
)

// unitPatterns is what ListUnitsByPatterns is asked for. Every timer and
// every service, whatever its state: filtering is the hub's job.
var unitPatterns = []string{"*.timer", "*.service"}

// Unit is one row of ListUnitsByPatterns: the cheap, always-fetched part of
// a unit's state. The collector compares rows between cycles to decide which
// units need their (more expensive) properties read again.
type Unit struct {
	Name        string
	Description string
	LoadState   string
	ActiveState string
	SubState    string
	Path        string
}

// Bus is the whole surface the collector has on systemd. It is read-only by
// construction: listing units and reading one interface's properties of one
// unit. There is deliberately no generic "call" escape hatch.
type Bus interface {
	ListUnits(ctx context.Context) ([]Unit, error)
	Properties(ctx context.Context, path, iface string) (map[string]any, error)
	Close() error
}

// dialSystemBus connects to the system bus with a private connection (so
// Close never affects another user of the shared one). It is pure Go: no
// CGO, no os/exec (ADR-0001, ADR-0012).
func dialSystemBus(ctx context.Context) (Bus, error) {
	return dialBusAddress(ctx, systemBusAddress(runtime.GOOS))
}

// dialBusAddress dials a D-Bus address (one or more ";"-separated entries,
// tried in order) and completes the auth and Hello handshake, all bounded by
// ctx: a bus that accepts the connection and never answers cannot hold the
// collection cycle past its deadline. Address discovery is kept out of it so
// tests can exercise the deadline on every OS.
func dialBusAddress(ctx context.Context, address string) (Bus, error) {
	var lastErr error
	for _, entry := range strings.Split(address, ";") {
		network, target, err := parseBusAddress(entry)
		if err != nil {
			lastErr = err
			continue
		}
		raw, err := (&net.Dialer{}).DialContext(ctx, network, target)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
		conn, err := dbus.NewConn(raw)
		if err == nil {
			err = conn.Auth(nil)
		}
		if err == nil {
			err = conn.Hello()
		}
		if !stop() || ctx.Err() != nil {
			_ = raw.Close()
			if ctx.Err() != nil {
				return nil, fmt.Errorf("connecting to the system bus: %w", ctx.Err())
			}
		}
		if err != nil {
			_ = raw.Close()
			lastErr = err
			continue
		}
		return &dbusBus{conn: conn}, nil
	}
	if ctx.Err() != nil {
		lastErr = ctx.Err()
	}
	return nil, fmt.Errorf("connecting to the system bus: %w", lastErr)
}

// systemBusAddress follows godbus's platform-specific system-bus discovery.
func systemBusAddress(goos string) string {
	if goos == "darwin" {
		if path := os.Getenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET"); path != "" {
			return "unix:path=" + path
		}
		return "unix:path=/opt/local/var/run/dbus/system_bus_socket"
	}
	if address := os.Getenv("DBUS_SYSTEM_BUS_ADDRESS"); address != "" {
		return address
	}
	return "unix:path=/var/run/dbus/system_bus_socket;unix:path=/run/dbus/system_bus_socket"
}

func parseBusAddress(entry string) (string, string, error) {
	network, fields, ok := strings.Cut(entry, ":")
	if !ok {
		return "", "", fmt.Errorf("invalid bus address %q", entry)
	}
	values := map[string]string{}
	for _, field := range strings.Split(fields, ",") {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		// godbus uses the first occurrence of each key.
		if _, exists := values[key]; exists {
			continue
		}
		value, err := url.PathUnescape(value)
		if err != nil {
			return "", "", fmt.Errorf("invalid bus address: %w", err)
		}
		values[key] = value
	}
	switch network {
	case "unix":
		path, abstract := values["path"], values["abstract"]
		if (path == "") == (abstract == "") {
			return "", "", fmt.Errorf("invalid unix bus address %q", entry)
		}
		if abstract != "" {
			path = "@" + abstract
		}
		return "unix", path, nil
	case "tcp":
		if values["host"] == "" || values["port"] == "" {
			return "", "", fmt.Errorf("invalid tcp bus address %q", entry)
		}
		switch values["family"] {
		case "":
			network = "tcp"
		case "ipv4":
			network = "tcp4"
		case "ipv6":
			network = "tcp6"
		default:
			return "", "", fmt.Errorf("invalid tcp family %q", values["family"])
		}
		return network, net.JoinHostPort(values["host"], values["port"]), nil
	default:
		return "", "", fmt.Errorf("unsupported bus transport %q", network)
	}
}

type dbusBus struct{ conn *dbus.Conn }

// listUnitsRow mirrors the a(ssssssouso) signature of ListUnitsByPatterns.
type listUnitsRow struct {
	Name        string
	Description string
	LoadState   string
	ActiveState string
	SubState    string
	Following   string
	Path        dbus.ObjectPath
	JobID       uint32
	JobType     string
	JobPath     dbus.ObjectPath
}

func (b *dbusBus) ListUnits(ctx context.Context) ([]Unit, error) {
	var rows []listUnitsRow
	call := b.conn.Object(busName, managerPath).CallWithContext(ctx, methodListUnitsByPatterns, 0, []string{}, unitPatterns)
	if err := call.Store(&rows); err != nil {
		return nil, fmt.Errorf("listing systemd units: %w", err)
	}
	units := make([]Unit, 0, len(rows))
	for _, r := range rows {
		units = append(units, Unit{
			Name:        r.Name,
			Description: r.Description,
			LoadState:   r.LoadState,
			ActiveState: r.ActiveState,
			SubState:    r.SubState,
			Path:        string(r.Path),
		})
	}
	return units, nil
}

func (b *dbusBus) Properties(ctx context.Context, path, iface string) (map[string]any, error) {
	objectPath := dbus.ObjectPath(path)
	if !objectPath.IsValid() {
		return nil, fmt.Errorf("invalid unit object path %q", path)
	}
	var props map[string]dbus.Variant
	call := b.conn.Object(busName, objectPath).CallWithContext(ctx, methodGetAll, 0, iface)
	if err := call.Store(&props); err != nil {
		return nil, fmt.Errorf("reading %s of %s: %w", iface, path, err)
	}
	out := make(map[string]any, len(props))
	for k, v := range props {
		out[k] = v.Value()
	}
	return out, nil
}

func (b *dbusBus) Close() error {
	if b == nil || b.conn == nil {
		return nil
	}
	err := b.conn.Close()
	b.conn = nil
	return err
}

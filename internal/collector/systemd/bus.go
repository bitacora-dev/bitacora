package systemd

import (
	"context"
	"fmt"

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
func dialSystemBus(context.Context) (Bus, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, fmt.Errorf("connecting to the system bus: %w", err)
	}
	return &dbusBus{conn: conn}, nil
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

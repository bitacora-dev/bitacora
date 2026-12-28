package agentactions

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
)

const executorPath = "/usr/libexec/bitacora/bitacora-package-executor"

type ExecutorCapability struct{ Binary, PathUnit, ServiceUnit string }

// DetectExecutor only inspects the installed file and asks systemd for the
// path and service units' states. Failure to inspect any remains unknown and cannot
// authorize a control in the hub.
func DetectExecutor() ExecutorCapability {
	return detectExecutor(func(path string) error {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return fs.ErrNotExist
		}
		return nil
	}, pathUnitState, serviceUnitState)
}

func detectExecutor(stat func(string) error, unit, service func() (string, error)) ExecutorCapability {
	binary := "unknown"
	if err := stat(executorPath); err == nil {
		binary = "available"
	} else if errors.Is(err, fs.ErrNotExist) {
		binary = "unavailable"
	}
	active := "unknown"
	if state, err := unit(); err == nil {
		if state == "active" {
			active = "available"
		} else {
			active = "unavailable"
		}
	}
	serviceStatus := "unknown"
	if state, err := service(); err == nil {
		switch state {
		case "enabled", "enabled-runtime", "linked", "linked-runtime", "alias", "static", "disabled", "indirect", "generated", "transient":
			serviceStatus = "available"
		case "missing", "masked", "masked-runtime", "bad":
			serviceStatus = "unavailable"
		}
	}
	return ExecutorCapability{Binary: binary, PathUnit: active, ServiceUnit: serviceStatus}
}

func pathUnitState() (string, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return "", err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	manager := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	var path dbus.ObjectPath
	err = manager.CallWithContext(ctx, "org.freedesktop.systemd1.Manager.GetUnit", 0, "bitacora-package-executor.path").Store(&path)
	if err != nil {
		var busErr dbus.Error
		if errors.As(err, &busErr) && busErr.Name == "org.freedesktop.systemd1.NoSuchUnit" {
			return "inactive", nil
		}
		return "", err
	}
	var value dbus.Variant
	err = conn.Object("org.freedesktop.systemd1", path).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.systemd1.Unit", "ActiveState").Store(&value)
	if err != nil {
		return "", err
	}
	state, ok := value.Value().(string)
	if !ok {
		return "", errors.New("invalid systemd ActiveState")
	}
	return state, nil
}

// serviceUnitState asks systemd about the installed service definition without
// loading or starting the unit. An inaccessible bus or an unexpected state is
// deliberately not treated as proof that the service exists.
func serviceUnitState() (string, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return "", err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var state string
	err = conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1").CallWithContext(ctx, "org.freedesktop.systemd1.Manager.GetUnitFileState", 0, "bitacora-package-executor.service").Store(&state)
	if err != nil {
		var busErr dbus.Error
		if errors.As(err, &busErr) && (busErr.Name == "org.freedesktop.systemd1.NoSuchUnitFile" || busErr.Name == "org.freedesktop.systemd1.NoSuchUnit") {
			return "missing", nil
		}
		return "", err
	}
	return state, nil
}

// HelperAllowlist inspects the helper's independent local configuration.
// A missing file disables it; an unreadable or malformed file is unknown.
func HelperAllowlist(path string) (string, Allowlist) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "unavailable", Allowlist{}
		}
		return "unknown", Allowlist{}
	}
	list, err := LoadAllowlist(path)
	if err != nil {
		return "unknown", Allowlist{}
	}
	return "available", list
}

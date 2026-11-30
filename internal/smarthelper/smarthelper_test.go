package smarthelper

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestRun_CollectsResultsFromEveryDevice(t *testing.T) {
	list := func() ([]string, error) { return []string{"sda", "nvme0n1"}, nil }
	run := func(ctx context.Context, device string) ([]byte, error) {
		return []byte(`{"device":"` + device + `"}`), nil
	}

	result, errs := Run(context.Background(), list, run)

	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	if len(result.Devices) != 2 {
		t.Fatalf("expected 2 devices, got %d", len(result.Devices))
	}
	if _, ok := result.Devices["sda"]; !ok {
		t.Fatal("expected sda in the result")
	}
	if state, ok := result.SpinStates["sda"]; ok {
		t.Fatalf("a reply without power_mode must carry no spin state, got %q", state)
	}
}

const argvFmt = `"smartctl":{"version":[7,4],"argv":["smartctl","--json","-n","standby","-a","/dev/sda"],"exit_status":%d}`

func runOne(t *testing.T, reply string) Result {
	t.Helper()
	result, errs := Run(context.Background(), func() ([]string, error) { return []string{"sda"}, nil }, func(context.Context, string) ([]byte, error) {
		return []byte(reply), nil
	})
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	return result
}

func TestRun_ActiveDriveEchoingStandbyArgvIsNotStandby(t *testing.T) {
	reply := `{"json_format_version":[1,0],` + fmt.Sprintf(argvFmt, 0) +
		`,"model_name":"ST4000","power_mode":{"ata_value":255,"name":"ACTIVE or IDLE"}}`
	result := runOne(t, reply)
	if got := result.SpinStates["sda"]; got != "active" {
		t.Fatalf("expected active, got %q", got)
	}
	if _, ok := result.Devices["sda"]; !ok {
		t.Fatal("expected device data to be kept")
	}
}

func TestRun_ParkedDriveIsStandbyWithoutInventingSMARTFields(t *testing.T) {
	reply := `{` + fmt.Sprintf(argvFmt, 2) +
		`,"power_mode":{"ata_value":0,"name":"STANDBY"},"messages":[{"string":"Device is in STANDBY mode, exit(2)","severity":"information"}]}`
	result := runOne(t, reply)
	if got := result.SpinStates["sda"]; got != "standby" {
		t.Fatalf("expected standby, got %q", got)
	}
}

func TestRun_NoPowerModeOrMalformedReplyHasNoSpinState(t *testing.T) {
	for name, reply := range map[string]string{
		"nvme without power_mode": `{` + fmt.Sprintf(argvFmt, 0) + `,"model_name":"nvme"}`,
		"unknown name":            `{"power_mode":{"name":"WEIRD"}}`,
		"wrong type":              `{"power_mode":42}`,
		"not an object":           `[1,2]`,
	} {
		t.Run(name, func(t *testing.T) {
			result := runOne(t, reply)
			if state, ok := result.SpinStates["sda"]; ok {
				t.Fatalf("expected no spin state, got %q", state)
			}
		})
	}
}

func TestRun_OneFailingDeviceDoesNotBlockTheRest(t *testing.T) {
	list := func() ([]string, error) { return []string{"sda", "nvme0n1"}, nil }
	run := func(ctx context.Context, device string) ([]byte, error) {
		if device == "sda" {
			return nil, errors.New("device timed out")
		}
		return []byte(`{"device":"nvme0n1"}`), nil
	}

	result, errs := Run(context.Background(), list, run)

	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error, got %v", errs)
	}
	if len(result.Devices) != 1 {
		t.Fatalf("expected the healthy device to still be reported, got %d devices", len(result.Devices))
	}
	if _, ok := result.Devices["nvme0n1"]; !ok {
		t.Fatal("expected nvme0n1 in the result despite sda failing")
	}
}

func TestRun_RejectsInvalidJSONOutput(t *testing.T) {
	list := func() ([]string, error) { return []string{"sda"}, nil }
	run := func(ctx context.Context, device string) ([]byte, error) {
		return []byte("not json"), nil
	}

	result, errs := Run(context.Background(), list, run)

	if len(errs) != 1 {
		t.Fatalf("expected 1 error for invalid JSON, got %v", errs)
	}
	if len(result.Devices) != 0 {
		t.Fatalf("expected no devices recorded for invalid JSON, got %d", len(result.Devices))
	}
}

func TestRun_ListerFailureIsReportedNotPanicked(t *testing.T) {
	list := func() ([]string, error) { return nil, errors.New("cannot read /sys/block") }
	run := func(ctx context.Context, device string) ([]byte, error) { return nil, nil }

	result, errs := Run(context.Background(), list, run)

	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error, got %v", errs)
	}
	if len(result.Devices) != 0 {
		t.Fatalf("expected no devices, got %d", len(result.Devices))
	}
}

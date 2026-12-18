package vpnhelper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/spool"
)

func TestRun_CapturesBothCommands(t *testing.T) {
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "wg":
			return []byte("wg0\tprivkey\tpubkey\t51820\toff\n"), nil
		case "tailscale":
			return []byte(`{"BackendState":"Running"}`), nil
		}
		return nil, errors.New("unexpected command")
	}

	result, errs := Run(context.Background(), run)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if result.WireguardDump == "" {
		t.Fatal("expected wireguard dump to be captured")
	}
	if result.TailscaleStatusJSON == "" {
		t.Fatal("expected tailscale status to be captured")
	}
}

func TestRun_OneCommandMissingIsNonFatal(t *testing.T) {
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "wg" {
			return nil, errors.New("exec: \"wg\": executable file not found in $PATH")
		}
		return []byte(`{"BackendState":"Running"}`), nil
	}

	result, errs := Run(context.Background(), run)
	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error (wg missing), got %v", errs)
	}
	if result.WireguardDump != "" {
		t.Fatalf("expected no wireguard dump, got %q", result.WireguardDump)
	}
	if result.TailscaleStatusJSON == "" {
		t.Fatal("expected tailscale status to still be captured despite wg failing")
	}
}

func TestRun_BothCommandsMissing(t *testing.T) {
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return nil, errors.New("not found")
	}

	result, errs := Run(context.Background(), run)
	if len(errs) != 2 {
		t.Fatalf("expected 2 errors, got %v", errs)
	}
	if result.WireguardDump != "" || result.TailscaleStatusJSON != "" {
		t.Fatalf("expected an empty result, got %+v", result)
	}
}

func TestRun_CallsExactlyTheClosedCommandList(t *testing.T) {
	var calls [][]string
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return []byte("ok"), nil
	}

	Run(context.Background(), run)

	want := [][]string{
		{"wg", "show", "all", "dump"},
		{"tailscale", "status", "--json"},
	}
	if len(calls) != len(want) {
		t.Fatalf("expected exactly %d calls, got %d: %v", len(want), len(calls), calls)
	}
	for i, w := range want {
		if len(calls[i]) != len(w) {
			t.Fatalf("call %d: got %v, want %v", i, calls[i], w)
		}
		for j := range w {
			if calls[i][j] != w[j] {
				t.Fatalf("call %d: got %v, want %v", i, calls[i], w)
			}
		}
	}
}

// Obviously fake key material, shaped like wg's 44-character base64.
const (
	fakeIfacePriv  = "FAKEPRIVATEKEYFAKEPRIVATEKEYFAKEPRIVATE0="
	fakeIfacePub   = "FAKEIFACEPUBLICKEYFAKEIFACEPUBLICKEYFAKE1="
	fakePeerPub    = "FAKEPEERPUBLICKEYFAKEPEERPUBLICKEYFAKEP2="
	fakePeerPubTwo = "FAKEPEERTWOPUBLICKEYFAKEPEERTWOPUBLICKE3="
	fakePSK        = "FAKEPRESHAREDKEYFAKEPRESHAREDKEYFAKEPRE4="
)

func fakeDump() string {
	return strings.Join([]string{
		"wg0\t" + fakeIfacePriv + "\t" + fakeIfacePub + "\t51820\toff",
		"wg0\t" + fakePeerPub + "\t" + fakePSK + "\t203.0.113.7:51820\t10.0.0.2/32\t1700000000\t1234\t5678\t25",
		"wg0\t" + fakePeerPubTwo + "\t(none)\t(none)\t10.0.0.3/32\t0\t0\t0\toff",
		"",
	}, "\n")
}

func runnerWith(dump string) CommandRunner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "wg" {
			return []byte(dump), nil
		}
		return nil, errors.New("not installed")
	}
}

func TestRun_NeverCapturesWireguardSecrets(t *testing.T) {
	result, _ := Run(context.Background(), runnerWith(fakeDump()))

	dir := t.TempDir()
	if err := spool.WriteAtomic(dir, "vpn", 1, result, nil); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(filepath.Join(dir, "vpn.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{fakeIfacePriv, fakePSK} {
		if strings.Contains(string(written), secret) {
			t.Fatalf("spool file contains key material %q", secret)
		}
	}
	// Public keys are not secret and the agent needs them to tell peers apart.
	for _, public := range []string{fakeIfacePub, fakePeerPub, fakePeerPubTwo} {
		if !strings.Contains(string(written), public) {
			t.Fatalf("spool file lost public key %q", public)
		}
	}
}

func TestSanitizeWireguardDump_Layout(t *testing.T) {
	got := sanitizeWireguardDump(fakeDump())
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), got)
	}
	iface := strings.Split(lines[0], "\t")
	if len(iface) != 5 || iface[0] != "wg0" || iface[1] != hiddenKey || iface[2] != fakeIfacePub || iface[3] != "51820" || iface[4] != "off" {
		t.Fatalf("unexpected interface line: %q", lines[0])
	}
	peer := strings.Split(lines[1], "\t")
	if len(peer) != 9 || peer[1] != fakePeerPub || peer[2] != hiddenKey || peer[3] != "203.0.113.7:51820" || peer[5] != "1700000000" {
		t.Fatalf("unexpected peer line: %q", lines[1])
	}
}

func TestSanitizeWireguardDump_FailsClosed(t *testing.T) {
	// A line this code cannot place field by field is dropped, never copied.
	dump := strings.Join([]string{
		"wg0\t" + fakeIfacePriv + "\t" + fakeIfacePub + "\t51820",        // 4 fields
		"wg0\t" + fakePeerPub + "\t" + fakePSK + "\tx\ty\t1\t2\t3\t4\t5", // 10 fields
		"no tabs but " + fakeIfacePriv,
		"wg0\t" + fakePeerPub + "\t" + fakePSK + "\t203.0.113.7:51820\t10.0.0.2/32\t1700000000\t1\t2\t25",
	}, "\n")
	got := sanitizeWireguardDump(dump)
	for _, secret := range []string{fakeIfacePriv, fakePSK} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitized dump contains %q: %q", secret, got)
		}
	}
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("expected only the well-formed peer line to survive, got %q", got)
	}
}

func TestRun_ResultJSONHasNoSecrets(t *testing.T) {
	result, _ := Run(context.Background(), runnerWith(fakeDump()))
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), fakeIfacePriv) || strings.Contains(string(raw), fakePSK) {
		t.Fatalf("result leaks key material: %s", raw)
	}
}

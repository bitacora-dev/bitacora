package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveAddTokenSpec(t *testing.T) {
	file := filepath.Join(t.TempDir(), "spec")
	if err := os.WriteFile(file, []byte("host-f:file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, value, file, stdin string
		want                     string
		deprecated               bool
		wantErr                  bool
	}{
		{name: "literal still works but is deprecated", value: "host-a:tok", want: "host-a:tok", deprecated: true},
		{name: "stdin", value: "-", stdin: "host-s:stdin-token\n", want: "host-s:stdin-token"},
		{name: "stdin with CRLF", value: "-", stdin: "host-s:stdin-token\r\n", want: "host-s:stdin-token"},
		{name: "file", file: file, want: "host-f:file-token"},
		{name: "both sources", value: "host-a:tok", file: file, wantErr: true},
		{name: "empty stdin", value: "-", stdin: "", wantErr: true},
		{name: "missing file", file: filepath.Join(t.TempDir(), "nope"), wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, deprecated, err := resolveAddTokenSpec(tc.value, tc.file, strings.NewReader(tc.stdin))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil {
				if strings.Contains(err.Error(), "host-a:tok") || strings.Contains(err.Error(), "file-token") {
					t.Fatalf("error leaks the token: %v", err)
				}
				return
			}
			if got != tc.want || deprecated != tc.deprecated {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, deprecated, tc.want, tc.deprecated)
			}
		})
	}
}

func TestResolveAddTokenSpec_RejectsOverlongInputInsteadOfTruncating(t *testing.T) {
	long := "host-a:" + strings.Repeat("x", maxSecretInputBytes) + "\n"
	if _, _, err := resolveAddTokenSpec("-", "", strings.NewReader(long)); err == nil {
		t.Fatal("input longer than the limit must be an error, not silently truncated")
	}
	file := filepath.Join(t.TempDir(), "spec")
	if err := os.WriteFile(file, []byte(long), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveAddTokenSpec("", file, strings.NewReader("")); err == nil {
		t.Fatal("an overlong file must be an error too")
	}
	atLimit := "h:" + strings.Repeat("x", maxSecretInputBytes-3)
	if _, _, err := resolveAddTokenSpec("-", "", strings.NewReader(atLimit)); err != nil {
		t.Fatalf("input within the limit must work: %v", err)
	}
}

func TestResolveAddTokenSpec_TrimsTrailingWhitespace(t *testing.T) {
	for _, in := range []string{"host-a:tok \t\r\n", "host-a:tok\t \n", "host-a:tok  "} {
		got, _, err := resolveAddTokenSpec("-", "", strings.NewReader(in))
		if err != nil || got != "host-a:tok" {
			t.Fatalf("%q -> (%q, %v), want host-a:tok", in, got, err)
		}
	}
}

func TestSecretFileIsReadableByOthers(t *testing.T) {
	dir := t.TempDir()
	for mode, want := range map[os.FileMode]bool{0o600: false, 0o400: false, 0o640: true, 0o644: true, 0o604: true} {
		p := filepath.Join(dir, mode.String())
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if got := secretFileReadableByOthers(p); got != want {
			t.Errorf("mode %v: got %v, want %v", mode, got, want)
		}
	}
}

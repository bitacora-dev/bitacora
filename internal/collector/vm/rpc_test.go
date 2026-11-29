package vm

import (
	"errors"
	"strings"
	"testing"
)

// XDR pads every field to a 4-byte boundary. A string whose length is not a
// multiple of four is where a hand-written codec goes wrong, and it goes
// wrong silently: the next field is then read from the padding bytes, so
// every number after it is wrong rather than missing.
func TestStringRoundTripPadsToWordBoundary(t *testing.T) {
	for _, value := range []string{"", "a", "ab", "abc", "abcd", "abcde", "winter-vm", "ñandú"} {
		t.Run(value, func(t *testing.T) {
			var enc encoder
			enc.str(value)
			enc.u32(0xDEADBEEF) // a sentinel the decoder must land on exactly

			if len(enc.buf)%4 != 0 {
				t.Fatalf("encoded length %d is not word-aligned", len(enc.buf))
			}

			dec := &decoder{buf: enc.buf}
			got, err := dec.str()
			if err != nil {
				t.Fatalf("decode string: %v", err)
			}
			if got != value {
				t.Errorf("string = %q, want %q", got, value)
			}
			sentinel, err := dec.u32()
			if err != nil {
				t.Fatalf("decode sentinel: %v", err)
			}
			if sentinel != 0xDEADBEEF {
				t.Errorf("sentinel = %#x, want 0xDEADBEEF — the padding was mis-sized", sentinel)
			}
			if dec.off != len(enc.buf) {
				t.Errorf("decoder consumed %d of %d bytes", dec.off, len(enc.buf))
			}
		})
	}
}

// An XDR optional is a discriminant plus the value. An absent URI is how
// this client asks the daemon to probe its own default connection, so the
// absent case has to encode as a bare zero word.
func TestOptionalStringAbsentAndPresent(t *testing.T) {
	var absent encoder
	absent.optStr(nil)
	if len(absent.buf) != 4 {
		t.Fatalf("absent optional encoded to %d bytes, want 4", len(absent.buf))
	}
	dec := &decoder{buf: absent.buf}
	got, err := dec.optStr()
	if err != nil {
		t.Fatalf("decode absent optional: %v", err)
	}
	if got != "" {
		t.Errorf("absent optional = %q, want empty", got)
	}

	value := "qemu:///system"
	var present encoder
	present.optStr(&value)
	dec = &decoder{buf: present.buf}
	got, err = dec.optStr()
	if err != nil {
		t.Fatalf("decode present optional: %v", err)
	}
	if got != value {
		t.Errorf("present optional = %q, want %q", got, value)
	}
}

func TestFixedOpaqueRoundTrip(t *testing.T) {
	raw := uuidOf(0x7F)
	var enc encoder
	enc.fixedOpaque(raw[:])
	enc.u32(1)

	dec := &decoder{buf: enc.buf}
	got, err := dec.fixedOpaque(uuidLen)
	if err != nil {
		t.Fatalf("decode opaque: %v", err)
	}
	if string(got) != string(raw[:]) {
		t.Errorf("opaque = %x, want %x", got, raw)
	}
	if trailing, err := dec.u32(); err != nil || trailing != 1 {
		t.Errorf("trailing word = %v (err %v), want 1", trailing, err)
	}
}

// Every decode path is bounds-checked. These bytes come off a socket, and a
// short read has to become an error rather than a panic inside a collector
// the agent runs forever.
func TestDecoderRejectsTruncatedInput(t *testing.T) {
	cases := []struct {
		name string
		run  func(d *decoder) error
	}{
		{"u32", func(d *decoder) error { _, err := d.u32(); return err }},
		{"i32", func(d *decoder) error { _, err := d.i32(); return err }},
		{"u64", func(d *decoder) error { _, err := d.u64(); return err }},
		{"string length", func(d *decoder) error { _, err := d.str(); return err }},
		{"opaque", func(d *decoder) error { _, err := d.fixedOpaque(uuidLen); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(&decoder{buf: []byte{0x00, 0x01}}); err == nil {
				t.Error("want an error on truncated input, got nil")
			}
		})
	}

	// A length header that promises more bytes than follow.
	var enc encoder
	enc.u32(64)
	enc.buf = append(enc.buf, "short"...)
	if _, err := (&decoder{buf: enc.buf}).str(); !errors.Is(err, errTruncated) {
		t.Errorf("want errTruncated for an over-promising length, got %v", err)
	}
}

// REMOTE_STRING_MAX exists so a decoder cannot be told to allocate an
// unbounded amount of memory. The agent is held to 60 MB RSS (ADR-0024), so
// honouring the bound is not academic.
func TestDecoderRejectsOversizedString(t *testing.T) {
	var enc encoder
	enc.u32(maxStringLen + 1)
	_, err := (&decoder{buf: enc.buf}).str()
	if err == nil || !strings.Contains(err.Error(), "exceeds protocol maximum") {
		t.Errorf("want a protocol-maximum error, got %v", err)
	}
}

// The protocol's unsigned-char and unsigned-short fields each occupy a full
// word. Reading them as anything narrower walks off the field boundary, so
// the info reply is pinned to its exact 32-byte shape.
func TestDomainInfoReplyIsWordAligned(t *testing.T) {
	var enc encoder
	enc.u32(stateRunning)
	enc.u64(8 * 1024 * 1024)
	enc.u64(4 * 1024 * 1024)
	enc.u32(4)
	enc.u64(12_500_000_000)

	if len(enc.buf) != 4+8+8+4+8 {
		t.Fatalf("info reply encoded to %d bytes, want 32", len(enc.buf))
	}

	dec := &decoder{buf: enc.buf}
	state, _ := dec.u32()
	maxMem, _ := dec.u64()
	memory, _ := dec.u64()
	vcpu, _ := dec.u32()
	cpuTime, _ := dec.u64()
	if state != stateRunning || maxMem != 8*1024*1024 || memory != 4*1024*1024 || vcpu != 4 || cpuTime != 12_500_000_000 {
		t.Errorf("round trip lost a field: state=%d maxMem=%d memory=%d vcpu=%d cpuTime=%d", state, maxMem, memory, vcpu, cpuTime)
	}
	if dec.off != len(enc.buf) {
		t.Errorf("consumed %d of %d bytes", dec.off, len(enc.buf))
	}
}

func TestFormatUUIDMatchesVirshLayout(t *testing.T) {
	raw := [uuidLen]byte{0x4d, 0xea, 0x22, 0xb3, 0x1f, 0xa6, 0x4d, 0x52, 0xa3, 0x6f, 0x33, 0x1e, 0xd7, 0xbb, 0xea, 0x3c}
	want := "4dea22b3-1fa6-4d52-a36f-331ed7bbea3c"
	if got := formatUUID(raw); got != want {
		t.Errorf("formatUUID = %q, want %q", got, want)
	}
}

// libvirt reports memory in KiB; every Bitácora memory field is bytes.
// Saturating rather than wrapping matters because a wrapped value is a
// small, plausible-looking lie.
func TestKibToBytesConvertsAndSaturates(t *testing.T) {
	if got := kibToBytes(4 * 1024 * 1024); got != 4*1024*1024*1024 {
		t.Errorf("kibToBytes(4 GiB in KiB) = %d, want %d", got, uint64(4*1024*1024*1024))
	}
	if got := kibToBytes(0); got != 0 {
		t.Errorf("kibToBytes(0) = %d, want 0", got)
	}
	const huge = ^uint64(0)
	if got := kibToBytes(huge); got != huge {
		t.Errorf("kibToBytes must saturate, got %d", got)
	}
}

func TestErrRemoteMessage(t *testing.T) {
	withMessage := &errRemote{code: 45, domain: 7, message: "authentication required"}
	if !strings.Contains(withMessage.Error(), "authentication required") {
		t.Errorf("error text lost the daemon's own words: %q", withMessage.Error())
	}
	bare := &errRemote{code: 1, domain: 2}
	if got := bare.Error(); !strings.Contains(got, "libvirt error 1") {
		t.Errorf("bare error = %q, want the code", got)
	}
}

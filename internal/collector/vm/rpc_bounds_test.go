package vm

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// These tests pin the bounds a misbehaving peer cannot push the client past
// (ADR-0024: the agent is held to 60 MB).

// replyHeader encodes a reply header for proc/serial with the given status.
func replyHeader(proc int32, serial uint32, status int32) []byte {
	var h encoder
	h.u32(remoteProgram)
	h.u32(remoteProtocolVersion)
	h.i32(proc)
	h.i32(msgTypeReply)
	h.u32(serial)
	h.i32(status)
	return h.buf
}

// clientAgainst returns a client whose peer is the returned conn, so a test
// can write whatever bytes it likes as the "daemon".
func clientAgainst(t *testing.T) (*client, net.Conn) {
	t.Helper()
	clientConn, peer := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close(); _ = peer.Close() })
	return newClient(clientConn), peer
}

// A declared length above the cap is rejected from the 4-byte prefix alone:
// the client must not allocate for, or wait on, the body.
func TestReadReplyRejectsDeclaredLengthOverCap(t *testing.T) {
	cl, peer := clientAgainst(t)
	go func() {
		var l encoder
		l.u32(maxReplyLen + 1)
		_, _ = peer.Write(l.buf) // the body never follows
	}()
	if _, err := cl.readReply(procConnectListAllDomains, 1); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("err = %v, want an out-of-range length error", err)
	}
}

// A body declared at the cap that never fully arrives fails when the
// connection ends, having cost only what was actually sent.
func TestReadReplyShortBodyFails(t *testing.T) {
	cl, peer := clientAgainst(t)
	go func() {
		var l encoder
		l.u32(maxReplyLen)
		_, _ = peer.Write(l.buf)
		_, _ = peer.Write(make([]byte, 100))
		_ = peer.Close()
	}()
	if _, err := cl.readReply(procConnectListAllDomains, 1); err == nil {
		t.Fatal("want an error for a truncated body")
	}
}

func listReplyPayload(count uint32, entries int) []byte {
	var e encoder
	e.u32(count)
	for i := 0; i < entries; i++ {
		e.str("vm")
		e.fixedOpaque(make([]byte, uuidLen))
		e.i32(int32(i))
	}
	return e.buf
}

// serveList makes a client whose first call is answered with payload.
func serveList(t *testing.T, payload []byte) *client {
	t.Helper()
	cl, peer := clientAgainst(t)
	go func() {
		// Drain the request, then answer.
		buf := make([]byte, 4096)
		_, _ = peer.Read(buf)
		var out encoder
		out.u32(uint32(lengthLen + headerLen + len(payload)))
		out.buf = append(out.buf, replyHeader(procConnectListAllDomains, 1, statusOK)...)
		out.buf = append(out.buf, payload...)
		_, _ = peer.Write(out.buf)
	}()
	return cl
}

// A domain count above the protocol maximum is refused.
func TestListAllDomainsRejectsCountOverMaximum(t *testing.T) {
	cl := serveList(t, listReplyPayload(maxDomainList+1, 0))
	if _, err := cl.listAllDomains(); err == nil || !strings.Contains(err.Error(), "exceeds protocol maximum") {
		t.Fatalf("err = %v, want a count-over-maximum error", err)
	}
}

// A count within the maximum but larger than the received bytes could hold
// is refused before the slice is sized from it.
func TestListAllDomainsRejectsCountThatCannotFit(t *testing.T) {
	cl := serveList(t, listReplyPayload(maxDomainList, 2))
	if _, err := cl.listAllDomains(); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Fatalf("err = %v, want a count-does-not-fit error", err)
	}
}

// A hostile daemon error string is truncated and stripped of control bytes
// before it can reach a log line or an event.
func TestRemoteErrorMessageIsBoundedAndSanitised(t *testing.T) {
	hostile := "line1\nFORGED agent log line\x1b[31m\x00" + strings.Repeat("A", 100_000)
	var body encoder
	body.i32(1)
	body.i32(0)
	body.optStr(&hostile)

	err := decodeRemoteError(&decoder{buf: body.buf})
	var remote *errRemote
	if !errors.As(err, &remote) {
		t.Fatalf("err = %v, want *errRemote", err)
	}
	if len(remote.message) > maxRemoteMessageLen+len("...") {
		t.Errorf("message is %d bytes, want at most %d", len(remote.message), maxRemoteMessageLen+3)
	}
	if strings.ContainsAny(remote.message, "\n\x1b\x00") {
		t.Errorf("message still carries control characters: %q", remote.message)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("error text must stay on one line: %q", err.Error())
	}
}

package systemd

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/godbus/dbus/v5"
)

// countingConn is a net.Conn that serves a fixed byte stream and counts the
// Read calls that reach it: each one is a read(2) on the real bus socket.
type countingConn struct {
	net.Conn
	data    *bytes.Reader
	reads   int
	written bytes.Buffer
	closed  bool
}

func (c *countingConn) Read(p []byte) (int, error) {
	c.reads++
	return c.data.Read(p)
}

func (c *countingConn) Write(p []byte) (int, error) { return c.written.Write(p) }
func (c *countingConn) Close() error                { c.closed = true; return nil }

// godbus decodes a message with many small reads (4 bytes for a length, a
// few more for a string...). Unbuffered, each of them was a read(2) on the
// socket: a systemd GetAll reply of about 12 KB took thousands, and the
// first full refresh of a host's units tens of thousands. Buffered, a reply
// costs a handful of reads, and the bytes delivered are exactly the same.
func TestBufferedBusConn_FewSocketReadsSameBytes(t *testing.T) {
	message := bytes.Repeat([]byte("systemd property bytes "), 2000) // ~46 KB
	raw := &countingConn{data: bytes.NewReader(message)}
	conn := newBufferedBusConn(raw)

	var got bytes.Buffer
	chunk := make([]byte, 7) // as small as the decoder's own reads
	for {
		n, err := conn.Read(chunk)
		got.Write(chunk[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(got.Bytes(), message) {
		t.Fatalf("read %d bytes that differ from the %d sent", got.Len(), len(message))
	}
	if max := len(message)/busReadBuffer + 2; raw.reads > max {
		t.Fatalf("%d reads reached the socket for a %d-byte message, want at most %d", raw.reads, len(message), max)
	}

	if _, err := conn.Write([]byte("hello")); err != nil || raw.written.String() != "hello" {
		t.Fatalf("write did not pass through: %q, %v", raw.written.String(), err)
	}
	if err := conn.Close(); err != nil || !raw.closed {
		t.Fatalf("close did not pass through: %v", err)
	}
}

// getAllReply replaces call.Store for the a{sv} GetAll reply: it must accept
// exactly what Store accepted and hand back the decoded map itself.
func TestGetAllReply(t *testing.T) {
	props := map[string]dbus.Variant{"ActiveState": dbus.MakeVariant("active")}
	got, err := getAllReply(nil, []any{props})
	if err != nil || len(got) != 1 || got["ActiveState"].Value() != "active" {
		t.Fatalf("getAllReply = %v, %v", got, err)
	}
	var stored map[string]dbus.Variant
	if err := dbus.Store([]any{props}, &stored); err != nil || stored["ActiveState"].Value() != "active" {
		t.Fatalf("dbus.Store on the same body = %v, %v", stored, err)
	}

	callErr := errors.New("access denied")
	for name, tc := range map[string]struct {
		err  error
		body []any
	}{
		"call error": {err: callErr, body: []any{props}},
		"no values":  {},
		"two values": {body: []any{props, props}},
		"wrong type": {body: []any{"active"}},
	} {
		if _, err := getAllReply(tc.err, tc.body); err == nil {
			t.Errorf("%s: no error", name)
		} else if tc.err != nil && !errors.Is(err, callErr) {
			t.Errorf("%s: error %v does not wrap the call error", name, err)
		}
		var stored map[string]dbus.Variant
		if err := dbus.Store(tc.body, &stored); err == nil && tc.err == nil {
			t.Errorf("%s: dbus.Store accepted what getAllReply rejects", name)
		}
	}
}

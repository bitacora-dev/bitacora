package vm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"time"
	"unicode"
	"unicode/utf8"
)

// Wire constants, all taken from libvirt's own protocol definitions rather
// than from a client library: src/remote/remote_protocol.x (program,
// version, procedure numbers), src/rpc/virnetprotocol.x (message framing,
// header, type and status enums) and include/libvirt/libvirt-domain.h
// (virDomainState, virDomainInfo field units).
const (
	// remoteProgram and remoteProtocolVersion identify the "remote"
	// program libvirtd serves on its UNIX sockets (REMOTE_PROGRAM,
	// REMOTE_PROTOCOL_VERSION).
	remoteProgram         uint32 = 0x20008086
	remoteProtocolVersion uint32 = 1

	// The four procedures this collector needs, out of the ~430 the
	// protocol defines. Numbers are stable: libvirt never reuses or
	// reorders them, which is what makes hand-writing this subset safe.
	procConnectOpen           int32 = 1
	procConnectClose          int32 = 2
	procDomainGetInfo         int32 = 16
	procConnectListAllDomains int32 = 273

	// virNetMessageType / virNetMessageStatus.
	msgTypeCall  int32 = 0
	msgTypeReply int32 = 1
	statusOK     int32 = 0
	statusError  int32 = 1

	// VIR_NET_MESSAGE_HEADER_MAX: prog, vers, proc, type, serial, status,
	// six 4-byte words. VIR_NET_MESSAGE_LEN_MAX is the 4-byte length
	// prefix, which counts itself.
	headerLen = 24
	lengthLen = 4

	// VIR_NET_MESSAGE_MAX, the protocol's ceiling for any message. Used to
	// bound what this client sends and what the in-process test daemon
	// accepts.
	maxMessageLen = 33554432

	// maxReplyLen is the ceiling this client accepts for a reply, far below
	// the protocol's. The four procedures spoken here answer in well under
	// 1 MiB on any real host: CONNECT_OPEN and CONNECT_CLOSE are empty,
	// DOMAIN_GET_INFO is 40 bytes, and a domain list entry is a name, a
	// 16-byte UUID and an id, so even 16384 domains with 64-byte names fit
	// in about 1.4 MiB. 4 MiB leaves headroom for long names while keeping
	// a peer's declared length from being a lever on an agent held to 60 MB
	// (ADR-0024). A larger declared length is rejected before any byte of
	// its body is read.
	maxReplyLen = 4 * 1024 * 1024

	// maxRemoteMessageLen bounds how much of a daemon-supplied error string
	// is kept. The text ends up in an agent log and a collector-error
	// event, so an unbounded one would be a way for a peer to flood both.
	maxRemoteMessageLen = 256

	// minDomainEntryLen is the smallest a domain can encode to in a list
	// reply: a name length word, a 16-byte UUID and a 4-byte id.
	minDomainEntryLen = 4 + uuidLen + 4

	// VIR_CONNECT_RO. The read-only socket forces this flag server-side
	// regardless of what a client asks for (remote_daemon_dispatch.c), so
	// sending it is a statement of intent rather than the thing that makes
	// the connection safe — but ADR-0012 is that intent, so it is stated.
	connectReadOnly uint32 = 1

	// REMOTE_DOMAIN_LIST_MAX and REMOTE_STRING_MAX: the protocol's own
	// bounds, enforced on decode so a malformed length cannot turn into a
	// multi-gigabyte allocation inside an agent held to 60 MB (ADR-0024).
	maxDomainList = 16384
	maxStringLen  = 4194304

	// virErrNoDomain is VIR_ERR_NO_DOMAIN in virErrorNumber.
	virErrNoDomain int32 = 42

	// uuidLen is VIR_UUID_BUFLEN.
	uuidLen = 16
)

// errRemote is a fault the libvirt daemon itself reported (status
// VIR_NET_ERROR), as opposed to a transport or decoding failure. It is a
// distinct type so Collect can report "libvirt said no" with the daemon's
// own words instead of a generic read error.
type errRemote struct {
	code    int32
	domain  int32
	message string
}

func (e *errRemote) Error() string {
	if e.message != "" {
		return fmt.Sprintf("libvirt error %d (domain %d): %s", e.code, e.domain, e.message)
	}
	return fmt.Sprintf("libvirt error %d (domain %d)", e.code, e.domain)
}

// domain is remote_nonnull_domain: the handle every per-domain call takes.
type domain struct {
	Name string
	UUID [uuidLen]byte
	ID   int32
}

// domainInfo is remote_domain_get_info_ret. Units are libvirt's, not
// normalised here: MaxMem and Memory are KiB and CPUTime is nanoseconds,
// exactly as virDomainInfo documents them. Converting at the edge instead
// would hide which number came off the wire.
type domainInfo struct {
	State     uint32
	MaxMem    uint64
	Memory    uint64
	NrVirtCPU uint32
	CPUTime   uint64
}

// encoder builds an XDR payload. XDR pads every primitive to a 4-byte
// boundary, which is why a protocol `unsigned char` and a protocol
// `unsigned short` both occupy a full word on the wire.
type encoder struct{ buf []byte }

func (e *encoder) u32(v uint32) {
	e.buf = binary.BigEndian.AppendUint32(e.buf, v)
}

func (e *encoder) i32(v int32) { e.u32(uint32(v)) }

func (e *encoder) u64(v uint64) {
	e.buf = binary.BigEndian.AppendUint64(e.buf, v)
}

// str encodes a counted string: length, bytes, then zero padding up to the
// next 4-byte boundary.
func (e *encoder) str(s string) {
	e.u32(uint32(len(s)))
	e.buf = append(e.buf, s...)
	for len(e.buf)%4 != 0 {
		e.buf = append(e.buf, 0)
	}
}

// optStr encodes an XDR optional (a pointer): a boolean discriminant, then
// the value only when present. An absent URI is how this client asks the
// daemon to probe its own default connection rather than guessing a
// hypervisor URI on the operator's behalf.
func (e *encoder) optStr(s *string) {
	if s == nil {
		e.u32(0)
		return
	}
	e.u32(1)
	e.str(*s)
}

func (e *encoder) fixedOpaque(b []byte) {
	e.buf = append(e.buf, b...)
	for len(e.buf)%4 != 0 {
		e.buf = append(e.buf, 0)
	}
}

// decoder reads an XDR payload. Every method is bounds-checked: this parses
// bytes from a socket, and a short or malformed reply must become an error,
// never a panic inside a collector the agent runs forever.
type decoder struct {
	buf []byte
	off int
}

var errTruncated = errors.New("truncated XDR payload")

func (d *decoder) take(n int) ([]byte, error) {
	if n < 0 || d.off+n > len(d.buf) {
		return nil, errTruncated
	}
	out := d.buf[d.off : d.off+n]
	d.off += n
	return out, nil
}

func (d *decoder) u32() (uint32, error) {
	b, err := d.take(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (d *decoder) i32() (int32, error) {
	v, err := d.u32()
	return int32(v), err
}

func (d *decoder) u64() (uint64, error) {
	b, err := d.take(8)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (d *decoder) str() (string, error) {
	n, err := d.u32()
	if err != nil {
		return "", err
	}
	if n > maxStringLen {
		return "", fmt.Errorf("string length %d exceeds protocol maximum", n)
	}
	b, err := d.take(int(n))
	if err != nil {
		return "", err
	}
	s := string(b)
	// Skip the padding that took the field to a 4-byte boundary.
	if pad := (4 - int(n)%4) % 4; pad > 0 {
		if _, err := d.take(pad); err != nil {
			return "", err
		}
	}
	return s, nil
}

func (d *decoder) optStr() (string, error) {
	present, err := d.u32()
	if err != nil {
		return "", err
	}
	if present == 0 {
		return "", nil
	}
	return d.str()
}

func (d *decoder) fixedOpaque(n int) ([]byte, error) {
	b, err := d.take(n)
	if err != nil {
		return nil, err
	}
	out := make([]byte, n)
	copy(out, b)
	if pad := (4 - n%4) % 4; pad > 0 {
		if _, err := d.take(pad); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// client speaks libvirt's RPC over an already-dialled connection. One
// connection carries a serial-numbered sequence of calls; this client is
// strictly synchronous (one call, one reply) because a collector has no use
// for pipelining and a serial counter is only correct if nothing else is in
// flight.
type client struct {
	conn   net.Conn
	serial uint32
}

func newClient(conn net.Conn) *client { return &client{conn: conn} }

func (c *client) Close() error { return c.conn.Close() }

// call sends one procedure call and returns the reply payload.
func (c *client) call(proc int32, payload []byte) ([]byte, error) {
	c.serial++

	total := lengthLen + headerLen + len(payload)
	if total > maxMessageLen {
		return nil, fmt.Errorf("libvirt call %d: request of %d bytes exceeds protocol maximum", proc, total)
	}

	var out encoder
	// The length prefix counts itself, which is why it is total and not
	// the payload size.
	out.u32(uint32(total))
	out.u32(remoteProgram)
	out.u32(remoteProtocolVersion)
	out.i32(proc)
	out.i32(msgTypeCall)
	out.u32(c.serial)
	out.i32(statusOK)
	out.buf = append(out.buf, payload...)

	if _, err := c.conn.Write(out.buf); err != nil {
		return nil, fmt.Errorf("libvirt call %d: write: %w", proc, err)
	}
	return c.readReply(proc, c.serial)
}

func (c *client) readReply(proc int32, serial uint32) ([]byte, error) {
	var lenBuf [lengthLen]byte
	if _, err := io.ReadFull(c.conn, lenBuf[:]); err != nil {
		return nil, fmt.Errorf("libvirt call %d: read length: %w", proc, err)
	}
	total := binary.BigEndian.Uint32(lenBuf[:])
	if total < lengthLen+headerLen || total > maxReplyLen {
		return nil, fmt.Errorf("libvirt call %d: reply length %d out of range", proc, total)
	}

	// Grow the buffer as bytes actually arrive instead of allocating the
	// declared size up front: a peer that declares a large body and then
	// stalls costs what it sent, not what it claimed.
	var body bytes.Buffer
	if _, err := io.CopyN(&body, c.conn, int64(total-lengthLen)); err != nil {
		return nil, fmt.Errorf("libvirt call %d: read body: %w", proc, err)
	}
	rest := body.Bytes()

	d := &decoder{buf: rest}
	gotProgram, err := d.u32()
	if err != nil {
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}
	if _, err := d.u32(); err != nil { // version
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}
	gotProc, err := d.i32()
	if err != nil {
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}
	gotType, err := d.i32()
	if err != nil {
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}
	gotSerial, err := d.u32()
	if err != nil {
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}
	gotStatus, err := d.i32()
	if err != nil {
		return nil, fmt.Errorf("libvirt call %d: header: %w", proc, err)
	}

	// A reply for a different program, procedure or serial is not this
	// call's answer. Returning it anyway would attribute one domain's
	// numbers to another, which is worse than reporting nothing: this
	// client is synchronous, so there is no legitimate interleaving.
	if gotProgram != remoteProgram || gotProc != proc || gotSerial != serial {
		return nil, fmt.Errorf("libvirt call %d: reply mismatch (program %#x proc %d serial %d)", proc, gotProgram, gotProc, gotSerial)
	}
	if gotType != msgTypeReply {
		return nil, fmt.Errorf("libvirt call %d: unexpected message type %d", proc, gotType)
	}
	if gotStatus == statusError {
		return nil, decodeRemoteError(d)
	}
	if gotStatus != statusOK {
		return nil, fmt.Errorf("libvirt call %d: unexpected status %d", proc, gotStatus)
	}
	return rest[d.off:], nil
}

// decodeRemoteError reads the leading fields of virNetMessageError — code,
// domain and message. The struct carries several more fields kept only for
// wire compatibility; they are deliberately not decoded, because nothing
// here reports them and stopping early cannot fail on a field whose shape
// this package would otherwise have to track.
func decodeRemoteError(d *decoder) error {
	remote := &errRemote{}
	code, err := d.i32()
	if err != nil {
		return fmt.Errorf("libvirt error reply: %w", err)
	}
	remote.code = code
	dom, err := d.i32()
	if err != nil {
		return fmt.Errorf("libvirt error reply: %w", err)
	}
	remote.domain = dom
	message, err := d.optStr()
	if err != nil {
		return fmt.Errorf("libvirt error reply: %w", err)
	}
	remote.message = sanitizeRemoteMessage(message)
	return remote
}

// sanitizeRemoteMessage makes a daemon-supplied string safe to carry in an
// error: truncated to maxRemoteMessageLen bytes, with control characters
// and invalid UTF-8 replaced so it cannot forge log lines or break a
// terminal.
func sanitizeRemoteMessage(s string) string {
	truncated := false
	if len(s) > maxRemoteMessageLen {
		s = s[:maxRemoteMessageLen]
		truncated = true
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) {
			r = '?'
		}
		out = append(out, r)
	}
	if truncated {
		return string(out) + "..."
	}
	return string(out)
}

// isNoDomain reports whether err is libvirt saying the domain no longer
// exists (VIR_ERR_NO_DOMAIN) — the routine race of a VM destroyed between
// the list call and the info call.
func isNoDomain(err error) bool {
	var remote *errRemote
	return errors.As(err, &remote) && remote.code == virErrNoDomain
}

// open performs REMOTE_PROC_CONNECT_OPEN. An empty uri is encoded as an
// absent optional, which makes the daemon probe its own default connection
// (remoteDispatchProbeURI / virConnectOpenReadOnly(NULL)) instead of this
// collector hardcoding "qemu:///system" on a host that might run something
// else.
//
// No authentication handshake precedes this call. libvirt's own client
// sends AUTH_LIST first, but the daemon only gates procedures behind
// authentication when the socket's auth method is not "none"
// (virNetServerClientAuthMethodImpliesAuthenticated), and "none" is the
// default for the read-only socket. A host that configured polkit or SASL
// on libvirt-sock-ro answers this call with VIR_NET_ERROR, which surfaces
// as a degraded capability rather than a crash — see the package README.
func (c *client) open(uri string) error {
	var args encoder
	if uri == "" {
		args.optStr(nil)
	} else {
		args.optStr(&uri)
	}
	args.u32(connectReadOnly)
	_, err := c.call(procConnectOpen, args.buf)
	return err
}

// closeConnection performs REMOTE_PROC_CONNECT_CLOSE. Best effort: the
// socket is about to be closed anyway, so a failure here is not worth
// reporting over the collector's result.
func (c *client) closeConnection() {
	_, _ = c.call(procConnectClose, nil)
}

// listAllDomains performs REMOTE_PROC_CONNECT_LIST_ALL_DOMAINS with no
// filter flags, which lists running and inactive domains alike. A stopped
// VM is part of the answer to "what virtual machines does this host have",
// so filtering to active ones would turn a shut-off VM into a missing one.
func (c *client) listAllDomains() ([]domain, error) {
	var args encoder
	args.i32(1) // need_results: send the domain handles, not just a count
	args.u32(0) // flags: no filtering
	payload, err := c.call(procConnectListAllDomains, args.buf)
	if err != nil {
		return nil, err
	}

	d := &decoder{buf: payload}
	count, err := d.u32()
	if err != nil {
		return nil, fmt.Errorf("list all domains: %w", err)
	}
	if count > maxDomainList {
		return nil, fmt.Errorf("list all domains: count %d exceeds protocol maximum", count)
	}

	// A count that cannot fit in the bytes actually received is a lie, and
	// believing it would size the slice below on the peer's word.
	if int(count) > (len(payload)-d.off)/minDomainEntryLen {
		return nil, fmt.Errorf("list all domains: count %d does not fit in a %d-byte reply", count, len(payload))
	}

	domains := make([]domain, 0, count)
	for i := range count {
		name, err := d.str()
		if err != nil {
			return nil, fmt.Errorf("list all domains: domain %d name: %w", i, err)
		}
		raw, err := d.fixedOpaque(uuidLen)
		if err != nil {
			return nil, fmt.Errorf("list all domains: domain %d uuid: %w", i, err)
		}
		id, err := d.i32()
		if err != nil {
			return nil, fmt.Errorf("list all domains: domain %d id: %w", i, err)
		}
		entry := domain{Name: name, ID: id}
		copy(entry.UUID[:], raw)
		domains = append(domains, entry)
	}
	return domains, nil
}

// domainGetInfo performs REMOTE_PROC_DOMAIN_GET_INFO for one domain.
func (c *client) domainGetInfo(dom domain) (domainInfo, error) {
	var args encoder
	args.str(dom.Name)
	args.fixedOpaque(dom.UUID[:])
	args.i32(dom.ID)

	payload, err := c.call(procDomainGetInfo, args.buf)
	if err != nil {
		return domainInfo{}, err
	}

	d := &decoder{buf: payload}
	var info domainInfo
	// `unsigned char state` and `unsigned short nrVirtCpu` are each a full
	// XDR word on the wire; reading them as anything narrower would walk
	// off the field boundary and misread every number after it.
	if info.State, err = d.u32(); err != nil {
		return domainInfo{}, fmt.Errorf("domain %q info: state: %w", dom.Name, err)
	}
	if info.MaxMem, err = d.u64(); err != nil {
		return domainInfo{}, fmt.Errorf("domain %q info: max memory: %w", dom.Name, err)
	}
	if info.Memory, err = d.u64(); err != nil {
		return domainInfo{}, fmt.Errorf("domain %q info: memory: %w", dom.Name, err)
	}
	if info.NrVirtCPU, err = d.u32(); err != nil {
		return domainInfo{}, fmt.Errorf("domain %q info: vcpu count: %w", dom.Name, err)
	}
	if info.CPUTime, err = d.u64(); err != nil {
		return domainInfo{}, fmt.Errorf("domain %q info: cpu time: %w", dom.Name, err)
	}
	return info, nil
}

// formatUUID renders a libvirt UUID in the canonical 8-4-4-4-12 form, the
// same text `virsh domuuid` prints, so an operator can match a row in the
// dashboard against their own host without a conversion step.
func formatUUID(raw [uuidLen]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

// setDeadline bounds every read and write on the connection to one
// instant. A collector must not block past its context deadline
// (ADR-0007), and a UNIX socket to a wedged daemon will otherwise hang a
// read forever.
func (c *client) setDeadline(t time.Time) {
	_ = c.conn.SetDeadline(t)
}

// kibToBytes converts libvirt's KiB memory figures to bytes, the unit every
// other Bitácora memory field uses (ADR-0006). It saturates instead of
// wrapping: a nonsense reading should not become a small plausible number.
func kibToBytes(kib uint64) uint64 {
	if kib > math.MaxUint64/1024 {
		return math.MaxUint64
	}
	return kib * 1024
}

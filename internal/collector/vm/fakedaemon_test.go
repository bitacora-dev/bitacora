package vm

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// fakeDomain is one domain the fake daemon will report.
type fakeDomain struct {
	name string
	uuid [uuidLen]byte
	id   int32
	info domainInfo
	// infoErr, when set, makes DOMAIN_GET_INFO fail for this domain only —
	// the real case of a domain destroyed between the list call and the
	// info call.
	infoErr *errRemote
}

// fakeDaemon is an in-process libvirtd speaking the real RPC wire format
// over a real UNIX socket. The collector is tested against this rather than
// against a mocked client on purpose: the whole risk in this package is the
// hand-written framing and XDR, and a mock would assert the code agrees with
// itself instead of with the protocol.
type fakeDaemon struct {
	t       *testing.T
	socket  string
	ln      net.Listener
	domains []fakeDomain

	// openErr, when set, is returned for CONNECT_OPEN — a host that put
	// polkit or SASL on the read-only socket, or a daemon refusing the
	// probed URI.
	openErr *errRemote

	// corruptListReply truncates the LIST_ALL_DOMAINS reply payload, so a
	// malformed answer can be shown to produce an error rather than a
	// panic.
	corruptListReply bool

	// mismatchSerial answers LIST_ALL_DOMAINS with the wrong serial, the
	// one thing that would let one call's numbers be attributed to another.
	mismatchSerial bool

	// beforeDomainInfo, when set, runs just before each DOMAIN_GET_INFO is
	// answered. It lets a test interrupt the collector part-way down the
	// domain list, which is the only way to reach the partial-read path.
	beforeDomainInfo func(answered int)

	mu    sync.Mutex
	procs []int32

	wg     sync.WaitGroup
	closed chan struct{}
}

func newFakeDaemon(t *testing.T, domains []fakeDomain) *fakeDaemon {
	t.Helper()
	// A UNIX socket path is bounded (108 bytes on Linux), and t.TempDir()
	// embeds the test name, so a long test name plus a long file name can
	// overflow it and fail for a reason that has nothing to do with the
	// code under test.
	dir, err := os.MkdirTemp("", "bitacora-vm")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socket := filepath.Join(dir, "sock-ro")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen on %q: %v", socket, err)
	}

	d := &fakeDaemon{t: t, socket: socket, ln: ln, domains: domains, closed: make(chan struct{})}
	d.wg.Add(1)
	go d.serve()
	t.Cleanup(d.stop)
	return d
}

func (d *fakeDaemon) stop() {
	select {
	case <-d.closed:
		return
	default:
	}
	close(d.closed)
	_ = d.ln.Close()
	d.wg.Wait()
}

// calls returns the procedures the collector actually invoked, in order.
func (d *fakeDaemon) calls() []int32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int32(nil), d.procs...)
}

func (d *fakeDaemon) serve() {
	defer d.wg.Done()
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			return // listener closed
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			defer conn.Close()
			d.handle(conn)
		}()
	}
}

func (d *fakeDaemon) handle(conn net.Conn) {
	for {
		proc, serial, payload, err := readCall(conn)
		if err != nil {
			return // client hung up
		}
		d.mu.Lock()
		d.procs = append(d.procs, proc)
		d.mu.Unlock()

		switch proc {
		case procConnectOpen:
			if d.openErr != nil {
				d.writeError(conn, proc, serial, d.openErr)
				continue
			}
			d.writeReply(conn, proc, serial, nil)

		case procConnectClose:
			d.writeReply(conn, proc, serial, nil)

		case procConnectListAllDomains:
			d.writeDomainList(conn, proc, serial)

		case procDomainGetInfo:
			if d.beforeDomainInfo != nil {
				d.mu.Lock()
				answered := 0
				for _, p := range d.procs {
					if p == procDomainGetInfo {
						answered++
					}
				}
				d.mu.Unlock()
				d.beforeDomainInfo(answered)
			}
			d.writeDomainInfo(conn, proc, serial, payload)

		default:
			d.writeError(conn, proc, serial, &errRemote{code: 3, message: "unknown procedure"})
		}
	}
}

func (d *fakeDaemon) writeDomainList(conn net.Conn, proc int32, serial uint32) {
	var out encoder
	out.u32(uint32(len(d.domains)))
	for _, dom := range d.domains {
		out.str(dom.name)
		out.fixedOpaque(dom.uuid[:])
		out.i32(dom.id)
	}
	out.u32(uint32(len(d.domains))) // the trailing `unsigned int ret`

	payload := out.buf
	if d.corruptListReply {
		payload = payload[:len(payload)/2]
	}
	if d.mismatchSerial {
		serial += 1000
	}
	d.writeReply(conn, proc, serial, payload)
}

// writeDomainInfo decodes the remote_nonnull_domain handle the client sent
// and answers for that domain, so the test exercises the client's argument
// encoding too and not only its reply decoding.
func (d *fakeDaemon) writeDomainInfo(conn net.Conn, proc int32, serial uint32, payload []byte) {
	dec := &decoder{buf: payload}
	name, err := dec.str()
	if err != nil {
		d.writeError(conn, proc, serial, &errRemote{code: 1, message: "bad args"})
		return
	}
	for _, dom := range d.domains {
		if dom.name != name {
			continue
		}
		if dom.infoErr != nil {
			d.writeError(conn, proc, serial, dom.infoErr)
			return
		}
		var out encoder
		out.u32(dom.info.State)
		out.u64(dom.info.MaxMem)
		out.u64(dom.info.Memory)
		out.u32(dom.info.NrVirtCPU)
		out.u64(dom.info.CPUTime)
		d.writeReply(conn, proc, serial, out.buf)
		return
	}
	d.writeError(conn, proc, serial, &errRemote{code: 42, message: "Domain not found"})
}

func (d *fakeDaemon) writeReply(conn net.Conn, proc int32, serial uint32, payload []byte) {
	var out encoder
	out.u32(uint32(lengthLen + headerLen + len(payload)))
	out.u32(remoteProgram)
	out.u32(remoteProtocolVersion)
	out.i32(proc)
	out.i32(msgTypeReply)
	out.u32(serial)
	out.i32(statusOK)
	out.buf = append(out.buf, payload...)
	_, _ = conn.Write(out.buf)
}

func (d *fakeDaemon) writeError(conn net.Conn, proc int32, serial uint32, remote *errRemote) {
	var body encoder
	body.i32(remote.code)
	body.i32(remote.domain)
	if remote.message == "" {
		body.optStr(nil)
	} else {
		message := remote.message
		body.optStr(&message)
	}
	body.i32(0) // level
	body.u32(0) // dom: absent optional

	var out encoder
	out.u32(uint32(lengthLen + headerLen + len(body.buf)))
	out.u32(remoteProgram)
	out.u32(remoteProtocolVersion)
	out.i32(proc)
	out.i32(msgTypeReply)
	out.u32(serial)
	out.i32(statusError)
	out.buf = append(out.buf, body.buf...)
	_, _ = conn.Write(out.buf)
}

func readCall(conn net.Conn) (proc int32, serial uint32, payload []byte, err error) {
	var lenBuf [lengthLen]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return 0, 0, nil, err
	}
	total := binary.BigEndian.Uint32(lenBuf[:])
	if total < lengthLen+headerLen || total > maxMessageLen {
		return 0, 0, nil, io.ErrUnexpectedEOF
	}
	rest := make([]byte, total-lengthLen)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return 0, 0, nil, err
	}
	dec := &decoder{buf: rest}
	if _, err := dec.u32(); err != nil { // program
		return 0, 0, nil, err
	}
	if _, err := dec.u32(); err != nil { // version
		return 0, 0, nil, err
	}
	if proc, err = dec.i32(); err != nil {
		return 0, 0, nil, err
	}
	if _, err := dec.i32(); err != nil { // type
		return 0, 0, nil, err
	}
	if serial, err = dec.u32(); err != nil {
		return 0, 0, nil, err
	}
	if _, err := dec.i32(); err != nil { // status
		return 0, 0, nil, err
	}
	return proc, serial, rest[dec.off:], nil
}

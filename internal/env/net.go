package env

import (
	"errors"
	"io"
	"net"
	"sync"
)

// Conn adalah koneksi dua arah abstrak.
type Conn interface {
	io.Reader
	io.Writer
	io.Closer
	RemoteAddr() string
}

// Listener menerima koneksi masuk.
type Listener interface {
	Accept() (Conn, error)
	Close() error
	Addr() net.Addr
}

// Net adalah satu-satunya akses jaringan di jalur inti.
type Net interface {
	Dial(addr string) (Conn, error)
	Listen(addr string) (Listener, error)
}

// RealNet adalah jaringan TCP nyata untuk produksi.
type RealNet struct{}

func (RealNet) Dial(addr string) (Conn, error) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return realConn{c}, nil
}

func (RealNet) Listen(addr string) (Listener, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return realListener{l}, nil
}

type realListener struct{ l net.Listener }

func (r realListener) Accept() (Conn, error) {
	c, err := r.l.Accept()
	if err != nil {
		return nil, err
	}
	return realConn{c}, nil
}
func (r realListener) Close() error   { return r.l.Close() }
func (r realListener) Addr() net.Addr { return r.l.Addr() }

type realConn struct{ c net.Conn }

// NetConn mengekspos koneksi TCP untuk adapter protokol seperti crypto/tls.
// Koneksi simulasi tidak menyediakan metode ini.
func (r realConn) NetConn() net.Conn { return r.c }

func (r realConn) Read(p []byte) (int, error)  { return r.c.Read(p) }
func (r realConn) Write(p []byte) (int, error) { return r.c.Write(p) }
func (r realConn) Close() error                { return r.c.Close() }
func (r realConn) RemoteAddr() string          { return r.c.RemoteAddr().String() }

// SimNet adalah jaringan in-memory untuk simulasi: koneksi lewat antrean
// buffer penuh dupleks. Mendukung drop (paket "hilang" diam-diam) dan
// partisi (dial gagal + koneksi aktif rusak).
// ponytail: delay/reorder/duplikasi menyusul bersama scheduler DST
// (docs/SIMULATION_TESTING.md); drop + partisi cukup untuk fondasi.
type SimNet struct {
	mu          sync.Mutex
	listen      map[string]*simListener
	DropProb    float64 // peluang write "hilang" (tetap dilaporkan sukses)
	rnd         Rand
	partitioned bool
}

// NewSimNet membuat jaringan simulasi; rnd dipakai untuk drop (nil =
// tanpa drop).
func NewSimNet(rnd Rand) *SimNet {
	return &SimNet{listen: make(map[string]*simListener), rnd: rnd}
}

// SetPartitioned memutus semua komunikasi: dial gagal dan write/read pada
// koneksi aktif mengembalikan error.
func (s *SimNet) SetPartitioned(p bool) {
	s.mu.Lock()
	s.partitioned = p
	s.mu.Unlock()
}

func (s *SimNet) Listen(addr string) (Listener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.listen[addr]; ok {
		return nil, errors.New("simnet: addr sudah dipakai")
	}
	l := &simListener{net: s, addr: addr, ch: make(chan *simConn, 16), closeDone: make(chan struct{})}
	s.listen[addr] = l
	return l, nil
}

func (s *SimNet) Dial(addr string) (Conn, error) {
	s.mu.Lock()
	l, ok := s.listen[addr]
	part := s.partitioned
	s.mu.Unlock()
	if part {
		return nil, errors.New("simnet: partisi jaringan")
	}
	if !ok {
		return nil, errors.New("simnet: tidak ada listener di " + addr)
	}
	a, b := newConnPair(s)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = a.Close()
		_ = b.Close()
		return nil, errors.New("simnet: listener ditutup")
	}
	select {
	case l.ch <- a:
		l.mu.Unlock()
	default:
		l.mu.Unlock()
		_ = a.Close()
		_ = b.Close()
		return nil, errors.New("simnet: backlog listener penuh")
	}
	return b, nil
}

type simListener struct {
	net       *SimNet
	addr      string
	ch        chan *simConn
	mu        sync.Mutex
	closed    bool
	closeDone chan struct{}
}

func (l *simListener) Accept() (Conn, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, errors.New("simnet: listener ditutup")
		}
		l.mu.Unlock()
		select {
		case c := <-l.ch:
			l.mu.Lock()
			closed := l.closed
			l.mu.Unlock()
			if closed {
				_ = c.Close()
				return nil, errors.New("simnet: listener ditutup")
			}
			return c, nil
		case <-l.closeDone:
			return nil, errors.New("simnet: listener ditutup")
		}
	}
}

func (l *simListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	close(l.closeDone)
	l.mu.Unlock()
	l.net.mu.Lock()
	if cur, ok := l.net.listen[l.addr]; ok && cur == l {
		delete(l.net.listen, l.addr)
	}
	l.net.mu.Unlock()
	for {
		select {
		case c := <-l.ch:
			_ = c.Close()
		default:
			return nil
		}
	}
}

func (l *simListener) Addr() net.Addr { return simAddr(l.addr) }

type simAddr string

func (a simAddr) Network() string { return "sim" }
func (a simAddr) String() string  { return string(a) }

// simConn: satu arah koneksi. Read menghabiskan antrean incoming (milik
// peer, diisi Write peer), Write mengirim ke antrean incoming peer.
// net menyimpan SimNet untuk cek partisi/drop.
type simConn struct {
	in     chan []byte // antrean masuk ke arah ini
	peer   *simConn    // sisi lain (untuk kirim)
	net    *SimNet
	closed bool
	mu     sync.Mutex
}

// newConnPair membuat dua simConn saling terhubung (arah A->B dan B->A).
func newConnPair(net *SimNet) (a, b *simConn) {
	a = &simConn{in: make(chan []byte, 256), net: net}
	b = &simConn{in: make(chan []byte, 256), net: net}
	a.peer, b.peer = b, a
	return a, b
}

func (c *simConn) Read(p []byte) (int, error) {
	msg, ok := <-c.in
	if !ok {
		return 0, io.EOF
	}
	return copy(p, msg), nil
}

func (c *simConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, errors.New("simnet: koneksi tertutup")
	}
	if c.net != nil {
		c.net.mu.Lock()
		part, dropProb, rnd := c.net.partitioned, c.net.DropProb, c.net.rnd
		c.net.mu.Unlock()
		if part {
			return 0, errors.New("simnet: partisi jaringan")
		}
		if dropProb > 0 && rnd != nil && rnd.Float64() < dropProb {
			return len(p), nil // hilang diam-diam, seperti paket di tengah path
		}
	}
	msg := append([]byte(nil), p...)
	select {
	case c.peer.in <- msg:
	default:
		return 0, errors.New("simnet: buffer peer penuh")
	}
	return len(p), nil
}

// Close menutup koneksi: antrean masuk sendiri ditutup (peer melihat EOF
// pada baca berikutnya) dan write sendiri ditolak.
func (c *simConn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.in)
	}
	return nil
}

func (c *simConn) RemoteAddr() string { return "sim" }

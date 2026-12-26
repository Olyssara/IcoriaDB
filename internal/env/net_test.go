package env

import (
	"bytes"
	"testing"
)

func TestSimNet_dialListen_kirimTerima(t *testing.T) {
	s := NewSimNet(nil)
	l, err := s.Listen("node1:7000")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte("halo"))
		_ = c.Close()
	}()
	c, err := s.Dial("node1:7000")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := c.Read(buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, []byte("halo")) {
		t.Fatalf("terima %q", buf)
	}
}

func TestSimNet_dialAddrTidakAda_error(t *testing.T) {
	if _, err := NewSimNet(nil).Dial("tanpa:1"); err == nil {
		t.Fatal("dial harus gagal")
	}
}

func TestSimNet_partisi_dialGagal(t *testing.T) {
	s := NewSimNet(nil)
	l, _ := s.Listen("a:1")
	defer func() { _ = l.Close() }()
	s.SetPartitioned(true)
	if _, err := s.Dial("a:1"); err == nil {
		t.Fatal("dial harus gagal saat partisi")
	}
}

func TestSimNet_closeListenerMelepasAcceptDanBacklog(t *testing.T) {
	s := NewSimNet(nil)
	l, err := s.Listen("a:2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Dial("a:2"); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Accept(); err == nil {
		t.Fatal("Accept setelah Close harus berhenti")
	}
	if _, err := s.Dial("a:2"); err == nil {
		t.Fatal("Dial setelah Close harus gagal")
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close idempoten: %v", err)
	}
}

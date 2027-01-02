package mysql

import (
	"bytes"
	"testing"
)

func TestStatement_siklusHidup_danLongData(t *testing.T) {
	s := testSession(t)
	var ss statements
	run := func(cmd string, want ...string) {
		t.Helper()
		var out bytes.Buffer
		if err := ss.command(t.Context(), &out, s, []byte(cmd)); err != nil {
			t.Fatal(err)
		}
		for i, prefix := range want {
			p, err := readPacket(&out, byte(i+1))
			if err != nil || !bytes.HasPrefix(p, []byte(prefix)) {
				t.Fatalf("paket %d: %x %v", i, p, err)
			}
		}
		if out.Len() != 0 {
			t.Fatal("balasan tambahan")
		}
	}
	const id = "\x01\x00\x00\x00"
	const exec = "\x17" + id + "\x00\x01\x00\x00\x00"
	const chunk = "\x18" + id + "\x00\x00"
	run("\x16SELECT ? AS v", "\x00"+id+"\x01\x00\x01\x00", "\x03def", "\xfe", "\x03def", "\xfe")
	run(exec+"\x00\x00", "\xff")
	run(chunk + "ab")
	run(chunk + "cd")
	run(exec+"\x00\x01\xfe\x00", "\x01", "\x03def", "\xfe", "\x00\x00\x04abcd", "\xfe")
	if ss.bytes != 0 {
		t.Fatal("data tersisa")
	}
	run(chunk + "old")
	run("\x1a"+id, "\x00")
	run(exec+"\x00\x00\x01x", "\x01", "\x03def", "\xfe", "\x00\x00\x01x", "\xfe")
	run(exec+"\x01\x00", "\x01", "\x03def", "\xfe", "\x00\x04", "\xfe")
	run("\x18" + id + "\x01\x00")
	run(exec+"\x00\x00\x01y", "\xff")
	for range 17 {
		run(chunk + string(make([]byte, maxPacket-7)))
	}
	run(exec+"\x00\x00", "\xff")
	if ss.bytes != 0 {
		t.Fatal("anggaran tidak dipulihkan")
	}
	run("\x19" + id)
	run(exec, "\xff\xdb\x04")
	run("\x16BEGIN", "\xff")
	run("\x16SELECT 1; SELECT 2", "\xff")
}

func TestStatement_batasPerKoneksi(t *testing.T) {
	s := testSession(t)
	var ss statements
	for i := range 65 {
		var out bytes.Buffer
		if err := ss.prepare(&out, s, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
		p, err := readPacket(&out, 1)
		if err != nil || (p[0] == 255) != (i == 64) {
			t.Fatalf("statement %d: %x %v", i, p, err)
		}
	}
}

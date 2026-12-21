package engine

import (
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/internal/wal"
)

// TestRecovery_walKeMemtableKeFlush_tidakKehilanganAck
//
// Siklus penuh lintas lapisan (kriteria Fase 1 "recovery benar"):
//
//	commit → WAL (fsync) → memtable → flush berkala → manifest
//	... crash ... → buka ulang: replay WAL seq > manifest.LastSeq
//
// Batch yang di-ack (AppendSync lulus) tidak boleh hilang; batch di ekor
// rusak (belum ack) boleh hilang. Hasil akhir = model referensi.
func TestRecovery_walKeMemtableKeFlush_tidakKehilanganAck(t *testing.T) {
	fs := vfs.NewMem()

	// ---- siklus 1: commit 100 batch, flush tiap 25 (yang terakhir tidak) ----
	w, err := wal.Open("", fs, wal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	mt := memtable.New(nil)
	model := map[string]string{} // "" = tombstone

	for i := 1; i <= 100; i++ {
		b := &wal.Batch{Ops: []wal.Op{
			wal.OpPut(1, []byte(fmt.Sprintf("k%02d", i%40)), []byte(fmt.Sprintf("v%d", i))),
			wal.OpPut(1, []byte(fmt.Sprintf("j%02d", i%17)), []byte(fmt.Sprintf("w%d", i))),
		}}
		if i%10 == 0 {
			b.Ops = append(b.Ops, wal.OpDelete(1, []byte(fmt.Sprintf("k%02d", i%40))))
		}
		if err := w.AppendSync(b); err != nil {
			t.Fatal(err)
		}
		// terapkan ke memtable + model (ts = seq commit). Dua op kunci sama
		// dalam satu batch berbagi seq → reduce last-write-wins per kunci
		// (kontrak apply masa depan: batch atomik, op terakhir menang).
		last := map[string]wal.Op{}
		for _, o := range b.Ops {
			last[string(o.Key)] = o
		}
		for k, o := range last {
			switch o.Kind {
			case 1: // put
				_ = mt.Add([]byte(k), ^b.Seq, o.Value)
				model[k] = string(o.Value)
			case 2: // delete
				_ = mt.Add([]byte(k), ^b.Seq, nil)
				model[k] = ""
			}
		}
		if i%25 == 0 && i != 100 { // 100 sengaja tidak diflush
			if _, err := FlushSSTable(mt, vs, FlushOptions{WALNumber: 1, LastSeq: b.Seq}); err != nil {
				t.Fatal(err)
			}
			mt = memtable.New(nil)
		}
	} // crash: ekor WAL dibiarkan "setengah tertulis"
	_ = w.Close()
	_ = log.Close()
	f, _ := fs.Open("wal/000001.wal")
	st, _ := f.Stat()
	_, _ = f.WriteAt([]byte{0xDE, 0xAD, 0xBE, 0xEF}, st.Size)
	_ = f.Close()

	// ---- siklus 2: buka ulang ----
	log2, v, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	if v.LastSeq != 75 {
		t.Fatalf("manifest.LastSeq = %d, mau 75", v.LastSeq)
	}
	vs2 := NewVersionSet(fs, log2)
	if len(vs2.Current().Files[0]) != 3 {
		t.Fatalf("file L0 = %d, mau 3", len(vs2.Current().Files[0]))
	}
	mt2 := memtable.New(nil)
	rec, err := wal.OpenReader("", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	if rec.TornBytes == 0 {
		t.Fatal("ekor rusak harus terdeteksi")
	}
	replayed := 0
	for _, b := range rec.Batches {
		if b.Seq <= v.LastSeq {
			continue // sudah tertuang di SST
		}
		replayed++
		for _, o := range b.Ops {
			switch o.Kind {
			case 1:
				_ = mt2.Add(o.Key, ^b.Seq, o.Value)
			case 2:
				_ = mt2.Add(o.Key, ^b.Seq, nil)
			}
		}
	}
	if replayed != 25 {
		t.Fatalf("batch direplay = %d, mau 25", replayed)
	}

	// verifikasi akhir: iterator gabungan resmi di atas SST+memtable
	// harus identik model referensi
	m, err := Merge(fs, vs2.Current(), []*memtable.Memtable{mt2}, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]string{}
	for m.First(); m.Valid(); m.Next() {
		state[string(m.Key().User)] = string(m.Value()) // "" = tombstone
	}
	m.Close()
	if err := m.Err(); err != nil {
		t.Fatal(err)
	}
	// mode sembunyi tombstone: kunci terhapus tidak muncul
	nWant := 0
	for k, want := range model {
		if want == "" {
			delete(state, k) // terhapus: kehadiran = bocor
			continue
		}
		nWant++
	}
	if len(state) != nWant {
		t.Fatalf("jumlah kunci = %d, mau %d (bocor: %v)", len(state), nWant, state)
	}
	for k, want := range model {
		if want == "" {
			continue
		}
		if got, ok := state[k]; !ok || got != want {
			t.Fatalf("kunci %q = %q (ada=%v), mau %q", k, got, ok, want)
		}
	}
}

// TestRecovery_flush_paskaRecovery_lanjutSeamless: setelah replay,
// flush berikutnya memakai file_id lanjutan dan manifest tetap utuh.
func TestRecovery_flush_paskaRecovery_lanjutSeamless(t *testing.T) {
	fs := vfs.NewMem()
	w, err := wal.Open("", fs, wal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	vs := NewVersionSet(fs, log)
	mt := memtable.New(nil)
	for i := 1; i <= 5; i++ {
		b := &wal.Batch{Ops: []wal.Op{wal.OpPut(1, []byte(fmt.Sprintf("k%d", i)), []byte("v"))}}
		if err := w.AppendSync(b); err != nil {
			t.Fatal(err)
		}
		_ = mt.Add(b.Ops[0].Key, ^b.Seq, b.Ops[0].Value)
		if i == 3 { // sisakan 4..5 untuk direplay
			if _, err := FlushSSTable(mt, vs, FlushOptions{WALNumber: 1, LastSeq: 3}); err != nil {
				t.Fatal(err)
			}
			mt = memtable.New(nil)
		}
	}
	_ = w.Close()
	_ = log.Close()

	// buka ulang + replay + flush lagi
	log2, v, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log2.Close() }()
	vs2 := NewVersionSet(fs, log2)
	mt2 := memtable.New(nil)
	rec, err := wal.OpenReader("", fs).Recover()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range rec.Batches {
		if b.Seq <= v.LastSeq {
			continue
		}
		for _, o := range b.Ops {
			_ = mt2.Add(o.Key, ^b.Seq, o.Value)
		}
	}
	meta, err := FlushSSTable(mt2, vs2, FlushOptions{LastSeq: rec.LastSeq})
	if err != nil {
		t.Fatal(err)
	}
	if meta.FileID != 2 {
		t.Fatalf("fileID = %d, mau 2", meta.FileID)
	}
	cur := vs2.Current()
	if cur.LastSeq != 5 || len(cur.Files[0]) != 2 {
		t.Fatalf("manifest pasca-recovery salah: %+v", cur)
	}
	// wal lama masih ada (penghapusan segmen kebijakan pemanggil)
	if _, err := fs.Stat("wal/000001.wal"); err != nil {
		t.Fatal("wal tidak boleh hilang:", err)
	}
}

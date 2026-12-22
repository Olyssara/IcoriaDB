package engine

import (
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/manifest"
	"github.com/Olyssara/IcoriaDB/internal/memtable"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
)

// ---- LCG deterministik (rand inti dilarang; ini uji, tetap seeded) ----
type lcg struct{ s uint64 }

func (r *lcg) next(n int) int {
	r.s = r.s*6364136223846793005 + 1442695040888963407
	return int(r.s>>33) % n
}

type ver struct {
	ts  uint64
	val string
	del bool
}

// visible memodelkan state terlihat pada snapshot s: versi terbaru
// dengan ts <= s; tombstone = kunci tidak ada (hideTombstones).
func visible(hists map[string][]ver, snap uint64) map[string]string {
	out := map[string]string{}
	for k, hs := range hists {
		for i := len(hs) - 1; i >= 0; i-- {
			if hs[i].ts <= snap {
				if !hs[i].del {
					out[k] = hs[i].val
				}
				break
			}
		}
	}
	return out
}

func collect(m *MergeIter) (map[string]string, error) {
	state := map[string]string{}
	for m.First(); m.Valid(); m.Next() {
		ik := m.Key()
		if m.Value() == nil {
			state[string(ik.User)] = "" // tombstone eksplisit (mode tampil)
			continue
		}
		state[string(ik.User)] = string(m.Value())
	}
	return state, m.Err()
}

// TestMerge_model_snapshotLintasSumber: 60 batch random, flush tiap 7
// batch → ~8 SST L0 + memtable ekor. Pada beberapa titik snapshot,
// hasil merge harus sama dengan model referensi.
func TestMerge_model_snapshotLintasSumber(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)

	r := lcg{s: 42}
	hists := map[string][]ver{}
	mt := memtable.New(nil)
	const N = 60
	seq := uint64(0)

	for i := 1; i <= N; i++ {
		// batch: 1..3 op, kunci ruang 25, sesekali delete
		nop := 1 + r.next(3)
		seen := map[string]bool{}
		for j := 0; j < nop; j++ {
			k := fmt.Sprintf("k%02d", r.next(25))
			if seen[k] {
				continue // kontrak apply: satu kunci sekali per batch
			}
			seen[k] = true
			seq++
			if r.next(5) == 0 {
				_ = mt.Add([]byte(k), ^seq, nil)
				hists[k] = append(hists[k], ver{ts: seq, del: true})
			} else {
				val := fmt.Sprintf("v%d", seq)
				_ = mt.Add([]byte(k), ^seq, []byte(val))
				hists[k] = append(hists[k], ver{ts: seq, val: val})
			}
		}
		if i%7 == 0 {
			if _, err := FlushSSTable(mt, vs, FlushOptions{LastSeq: seq}); err != nil {
				t.Fatal(err)
			}
			mt = memtable.New(nil)
		}
	}

	cur := vs.Current()
	if len(cur.Files[0]) != 8 {
		t.Fatalf("sst L0 = %d, mau 8", len(cur.Files[0]))
	}

	// snapshot di berbagai titik (termasuk pasca-op terakhir)
	for _, snap := range []uint64{1, 5, 33, 34, 47, seq - 3, seq} {
		m, err := Merge(fs, cur, []*memtable.Memtable{mt}, snap, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := collect(m)
		m.Close()
		if err != nil {
			t.Fatalf("snap %d: %v", snap, err)
		}
		want := visible(hists, snap)
		if len(got) != len(want) {
			t.Fatalf("snap %d: jumlah kunci %d mau %d", snap, len(got), len(want))
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("snap %d kunci %s = %q mau %q", snap, k, got[k], v)
			}
		}
	}

	// mode tampil tombstone: kunci yang terhapus terlihat bernilai ""
	// dan jumlahnya >= mode sembunyi
	m, err := Merge(fs, cur, []*memtable.Memtable{mt}, seq, false)
	if err != nil {
		t.Fatal(err)
	}
	all, err := collect(m)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) <= len(visible(hists, seq)) {
		t.Fatal("mode tampil harus memuat kunci terhapus juga")
	}
}

// TestMerge_snapshotBatasEksak: ts == snap terlihat, ts == snap+1 tidak.
func TestMerge_snapshotBatasEksak(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)

	mt := memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(5), []byte("lama"))
	if _, err := FlushSSTable(mt, vs, FlushOptions{LastSeq: 5}); err != nil {
		t.Fatal(err)
	}
	mt = memtable.New(nil)
	_ = mt.Add([]byte("a"), ^uint64(9), []byte("baru"))

	// snap 5: versi SST terlihat
	m, err := Merge(fs, vs.Current(), []*memtable.Memtable{mt}, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := collect(m)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	if state["a"] != "lama" {
		t.Fatalf("snap5: %q mau lama", state["a"])
	}
	// snap 9: versi memtable menang
	m, err = Merge(fs, vs.Current(), []*memtable.Memtable{mt}, 9, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err = collect(m)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	if state["a"] != "baru" {
		t.Fatalf("snap9: %q mau baru", state["a"])
	}
	// SnapAll sama dengan snap tertinggi
	m, err = Merge(fs, vs.Current(), []*memtable.Memtable{mt}, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	state, _ = collect(m)
	m.Close()
	if state["a"] != "baru" {
		t.Fatalf("SnapAll: %q", state["a"])
	}
}

// TestMerge_tombstoneMenutupLevelBawah: versi lama di SST tidak bocor
// ketika memtable menyimpan tombstone yang lebih baru.
func TestMerge_tombstoneMenutupLevelBawah(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)

	mt := memtable.New(nil)
	_ = mt.Add([]byte("x"), ^uint64(1), []byte("hidup"))
	if _, err := FlushSSTable(mt, vs, FlushOptions{LastSeq: 1}); err != nil {
		t.Fatal(err)
	}
	mt = memtable.New(nil)
	_ = mt.Add([]byte("x"), ^uint64(2), nil) // hapus

	m, err := Merge(fs, vs.Current(), []*memtable.Memtable{mt}, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := collect(m)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, ada := state["x"]; ada {
		t.Fatalf("kunci terhapus harus tidak ada: %+v", state)
	}
	// mode tampil: terlihat sebagai kosong
	m, err = Merge(fs, vs.Current(), []*memtable.Memtable{mt}, SnapAll, false)
	if err != nil {
		t.Fatal(err)
	}
	state, err = collect(m)
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	if state["x"] != "" {
		t.Fatalf("mode tampil: %+v", state)
	}
}

// TestMerge_seekGE_lintasSumberDanBounds: SeekGE harus melewati versi
// tersembunyi, menemukan kunci di memtable maupun SST, dan menghormati
// batas bawah/atas iterator.
func TestMerge_seekGE_lintasSumberDanBounds(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)

	old := memtable.New(nil)
	for _, k := range []string{"a", "c", "e"} {
		_ = old.Add([]byte(k), ^uint64(1), []byte("lama-"+k))
	}
	if _, err := FlushSSTable(old, vs, FlushOptions{LastSeq: 1}); err != nil {
		t.Fatal(err)
	}
	old2 := memtable.New(nil)
	for _, k := range []string{"b", "c", "f"} {
		_ = old2.Add([]byte(k), ^uint64(2), []byte("v2-"+k))
	}
	if _, err := FlushSSTable(old2, vs, FlushOptions{LastSeq: 2}); err != nil {
		t.Fatal(err)
	}
	mem := memtable.New(nil)
	_ = mem.Add([]byte("c"), ^uint64(3), []byte("baru-c"))
	_ = mem.Add([]byte("d"), ^uint64(3), []byte("baru-d"))

	m, err := Merge(fs, vs.Current(), []*memtable.Memtable{mem}, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	got := map[string]string{}
	for m.SeekGE([]byte("b")); m.Valid(); m.Next() {
		got[string(m.Key().User)] = string(m.Value())
	}
	if err := m.Err(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"b": "v2-b", "c": "baru-c", "d": "baru-d", "e": "lama-e", "f": "v2-f",
	}
	if len(got) != len(want) {
		t.Fatalf("seek b: %v mau %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("kunci %s = %q mau %q", k, got[k], v)
		}
	}

	// Seek ulang setelah iterasi habis dan setelah First tetap bekerja.
	if !m.SeekGE([]byte("e")) || string(m.Key().User) != "e" {
		t.Fatalf("seek ulang e: valid=%v", m.Valid())
	}
	m.First()
	if !m.Valid() || string(m.Key().User) != "a" {
		t.Fatalf("First setelah seek: valid=%v key=%q", m.Valid(), m.Key().User)
	}
	if m.SeekGE([]byte("zzz")) || m.Valid() {
		t.Fatal("seek melewati akhir harus tidak valid")
	}

	// Batas setengah-terbuka: seek di bawah batas bawah mulai dari batas;
	// seek di atas batas atas langsung habis.
	m.bounds.lower = []byte("c")
	m.bounds.upper = []byte("e")
	if !m.SeekGE([]byte("a")) || string(m.Key().User) != "c" {
		t.Fatalf("seek di bawah lower: valid=%v key=%q", m.Valid(), m.Key().User)
	}
	if !m.SeekGE([]byte("d")) || string(m.Key().User) != "d" {
		t.Fatalf("seek dalam bounds: valid=%v key=%q", m.Valid(), m.Key().User)
	}
	if m.SeekGE([]byte("e")) || m.Valid() {
		t.Fatal("seek di atas upper harus tidak valid")
	}
}

// TestMerge_tanpaSumber_danSatuSumber: tepi.
func TestMerge_tanpaSumber_danSatuSumber(t *testing.T) {
	fs := vfs.NewMem()
	log, v, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	m, err := Merge(fs, v, nil, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := collect(m)
	m.Close()
	if err != nil || len(state) != 0 {
		t.Fatalf("merge kosong: %+v err=%v", state, err)
	}

	mt := memtable.New(nil)
	_ = mt.Add([]byte("satu"), ^uint64(1), []byte("saja"))
	m, err = Merge(fs, v, []*memtable.Memtable{mt}, SnapAll, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err = collect(m)
	m.Close()
	if err != nil || state["satu"] != "saja" {
		t.Fatalf("satu sumber: %+v err=%v", state, err)
	}
}

// TestMerge_SSTkorup_openGagal: CRC seluruh file diverifikasi saat buka
// (kontrak korektness), jadi blok rusak = Merge gagal dengan IC1001,
// bukan data diam-diam salah.
func TestMerge_SSTkorup_openGagal(t *testing.T) {
	fs := vfs.NewMem()
	log, _, err := manifest.Open(fs, manifest.Options{Comparator: "icoria"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	vs := NewVersionSet(fs, log)

	// SST dengan cukup blok, lalu rusak satu blok di tengah file
	mt := memtable.New(nil)
	for i := 0; i < 500; i++ {
		_ = mt.Add([]byte(fmt.Sprintf("k%04d", i)), ^uint64(i+1), []byte("payload-cukup-panjang-untuk-beberapa-blok"))
	}
	meta, err := FlushSSTable(mt, vs, FlushOptions{LastSeq: 500})
	if err != nil {
		t.Fatal(err)
	}
	// rusak byte di tengah data block pertama-ish (setelah header+footer
	// aman: pilih offset 200)
	f, _ := fs.Open(sstName(meta.FileID))
	if _, err := f.WriteAt([]byte{0xFF, 0xFF}, 200); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	m, err := Merge(fs, vs.Current(), nil, SnapAll, true)
	if err == nil {
		m.Close()
		t.Fatal("SST korup harus gagal dibuka")
	}
	if !errs.Is(err, "IC1001") {
		t.Fatalf("bukan IC1001: %v", err)
	}
}

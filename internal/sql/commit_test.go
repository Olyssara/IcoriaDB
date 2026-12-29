package sql

import (
	"context"
	"fmt"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
	"github.com/Olyssara/IcoriaDB/internal/vfs"
	"github.com/Olyssara/IcoriaDB/kv"
)

func newCommitTestStore(t *testing.T) *KVStore {
	t.Helper()
	db, err := kv.Open("data", &kv.Options{InsecureNoEncryption: true, FS: vfs.NewMem(), SyncAlways: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &KVStore{DB: db}
}

// beginWriter membuka TxnStore yang terdaftar sebagai penulis aktif.
func beginWriter(t *testing.T, c *committer, store Store) *TxnStore {
	t.Helper()
	var tx *TxnStore
	if err := c.begin(func() (uint64, error) {
		var err error
		if tx, err = openTxnStore(store); err != nil {
			return 0, err
		}
		return tx.readSeq(), nil
	}); err != nil {
		t.Fatal(err)
	}
	return tx
}

func finishWriter(c *committer, tx *TxnStore) {
	c.end(tx.readSeq())
	tx.release()
}

func commitWriter(c *committer, store Store, tx *TxnStore) error {
	puts, deletes := tx.writeSet()
	return c.commit(context.Background(), store, tx.readSeq(), puts, deletes)
}

func TestCommitter_penulisBersamaan_deteksiKonflik(t *testing.T) {
	ctx := context.Background()
	put := func(k string) []KeyValue { return []KeyValue{{Key: []byte(k), Value: []byte("baru")}} }
	del := func(k string) [][]byte { return [][]byte{[]byte(k)} }
	tests := []struct {
		name                string
		firstPut, secondPut []KeyValue
		firstDel, secondDel [][]byte
		blind, begunAfter   bool
		wantConflict        bool
	}{
		{name: "put lalu put", firstPut: put("a"), secondPut: put("a"), wantConflict: true},
		{name: "delete lalu put", firstDel: del("a"), secondPut: put("a"), wantConflict: true},
		{name: "put lalu delete", firstPut: put("a"), secondDel: del("a"), wantConflict: true},
		{name: "tulisan langsung lalu put", firstPut: put("a"), secondPut: put("a"), blind: true, wantConflict: true},
		{name: "kunci berbeda", firstPut: put("a"), secondPut: put("ab")},
		{name: "snapshot sesudah commit", firstPut: put("a"), secondPut: put("a"), begunAfter: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, c := newCommitTestStore(t), newCommitter()
			if err := store.Apply(ctx, put("a"), nil); err != nil {
				t.Fatal(err)
			}
			first := beginWriter(t, c, store)
			var second *TxnStore
			if !tt.begunAfter {
				second = beginWriter(t, c, store)
			}
			var err error
			if tt.blind {
				err = committedStore{Store: store, commits: c}.Apply(ctx, tt.firstPut, tt.firstDel)
			} else {
				_ = first.Apply(ctx, tt.firstPut, tt.firstDel)
				err = commitWriter(c, store, first)
			}
			if err != nil {
				t.Fatal(err)
			}
			finishWriter(c, first)
			if tt.begunAfter {
				second = beginWriter(t, c, store)
			}
			_ = second.Apply(ctx, tt.secondPut, tt.secondDel)
			before := storeSeq(t, store)
			err = commitWriter(c, store, second)
			if got := errs.Is(err, "IC2001"); got != tt.wantConflict || (err != nil && !got) {
				t.Fatalf("commit kedua = %v, mau konflik %v", err, tt.wantConflict)
			}
			if wrote := storeSeq(t, store) != before; wrote == tt.wantConflict {
				t.Fatalf("batch ditulis = %v saat konflik = %v", wrote, tt.wantConflict)
			}
			finishWriter(c, second)
			if len(c.active) != 0 || len(c.recent) != 0 {
				t.Fatalf("sisa: aktif %v, terbaru %v", c.active, c.recent)
			}
		})
	}
}

func storeSeq(t *testing.T, store *KVStore) uint64 {
	t.Helper()
	v, err := store.OpenView()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	return v.Seq()
}

func TestCommitter_tabelPenuh_snapshotLamaDitolak(t *testing.T) {
	ctx := context.Background()
	store, c := newCommitTestStore(t), newCommitter()
	c.maxRecent = 4
	old := beginWriter(t, c, store)
	_ = old.Apply(ctx, []KeyValue{{Key: []byte("lain"), Value: nil}}, nil)
	for i := range 5 {
		tx := beginWriter(t, c, store)
		_ = tx.Apply(ctx, []KeyValue{{Key: fmt.Appendf(nil, "k%d", i)}}, nil)
		if err := commitWriter(c, store, tx); err != nil {
			t.Fatalf("penulis baru %d: %v", i, err)
		}
		finishWriter(c, tx)
		if len(c.recent) > c.maxRecent {
			t.Fatalf("tabel berisi %d kunci, batas %d", len(c.recent), c.maxRecent)
		}
	}
	if err := commitWriter(c, store, old); !errs.Is(err, "IC2001") {
		t.Fatalf("snapshot lama = %v, mau IC2001", err)
	}
	finishWriter(c, old)
}

func TestCommitter_end_memangkasSampaiSnapshotTertua(t *testing.T) {
	ctx := context.Background()
	store, c := newCommitTestStore(t), newCommitter()
	write := func(k string) {
		if err := c.applyBlind(ctx, store, []KeyValue{{Key: []byte(k)}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	oldest := beginWriter(t, c, store)
	write("a")
	middle := beginWriter(t, c, store)
	write("b")
	newest := beginWriter(t, c, store)
	finishWriter(c, newest)
	if len(c.recent) != 2 {
		t.Fatalf("snapshot tertua masih aktif, tetapi tersisa %v", c.recent)
	}
	finishWriter(c, oldest)
	if _, ok := c.recent["b"]; !ok || len(c.recent) != 1 {
		t.Fatalf("setelah tertua selesai tersisa %v, mau b saja", c.recent)
	}
	finishWriter(c, middle)
	if len(c.recent) != 0 {
		t.Fatalf("tanpa penulis aktif tersisa %v", c.recent)
	}
}

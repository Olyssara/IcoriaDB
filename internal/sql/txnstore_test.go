package sql

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// TestTxnStore_modelAcak membandingkan gabungan snapshot dan tulisan lokal
// dengan map biasa, termasuk saat data dasar berubah setelah snapshot.
func TestTxnStore_modelAcak(t *testing.T) {
	ctx := context.Background()
	for seed := range int64(40) {
		rnd := rand.New(rand.NewSource(seed))
		store := newCommitTestStore(t)
		model := map[string]string{}
		// Kunci pendek dengan alfabet kecil agar sering bertabrakan dan
		// saling menjadi awalan.
		key := func() string {
			b := make([]byte, 1+rnd.Intn(3))
			for i := range b {
				b[i] = []byte{0x00, 'a', 'b', 0xFF}[rnd.Intn(4)]
			}
			return string(b)
		}
		write := func(dst Store, model map[string]string, n int) {
			for i := range n {
				k, v := key(), fmt.Sprint(seed, i)
				var err error
				if rnd.Intn(3) == 0 {
					err = dst.Apply(ctx, nil, [][]byte{[]byte(k)})
					delete(model, k)
				} else {
					err = dst.Apply(ctx, []KeyValue{{Key: []byte(k), Value: []byte(v)}}, nil)
					model[k] = v
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		write(store, model, 30)
		tx, err := openTxnStore(store)
		if err != nil {
			t.Fatal(err)
		}
		write(store, map[string]string{}, 10) // tidak boleh terlihat tx
		for range 6 {
			write(tx, model, rnd.Intn(8))
			for range 10 {
				k := key()
				got, found, err := tx.Get([]byte(k))
				want, ok := model[k]
				if err != nil || found != ok || string(got) != want {
					t.Fatalf("seed %d Get(%q) = %q %v %v, mau %q %v", seed, k, got, found, err, want, ok)
				}
			}
			lower, upper := []byte(key()), []byte(key())
			switch rnd.Intn(4) {
			case 0:
				upper = nil
			case 1:
				upper = PrefixEnd(lower)
			}
			limit := 1 + rnd.Intn(70)
			var want, got []string
			for k, v := range model {
				if k >= string(lower) && (upper == nil || k < string(upper)) {
					want = append(want, k+"="+v)
				}
			}
			slices.SortFunc(want, func(a, b string) int { return compareKeyPart(a, b) })
			want = want[:min(limit, len(want))]
			if err := tx.ScanRange(ctx, lower, upper, func(k, v []byte) (bool, error) {
				got = append(got, string(k)+"="+string(v))
				return len(got) < limit, nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("seed %d scan [%q, %q) limit %d\n got %q\nwant %q", seed, lower, upper, limit, got, want)
			}
		}
		tx.release()
	}
}

func compareKeyPart(a, b string) int {
	ka, kb := a[:slices.Index([]byte(a), '=')], b[:slices.Index([]byte(b), '=')]
	switch {
	case ka < kb:
		return -1
	case ka > kb:
		return 1
	}
	return 0
}

func TestTxnStore_scanCallbackGagal_berhenti(t *testing.T) {
	ctx := context.Background()
	store := newCommitTestStore(t)
	if err := store.Apply(ctx, []KeyValue{{Key: []byte("b"), Value: []byte("1")}}, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := openTxnStore(store)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.release()
	_ = tx.Apply(ctx, []KeyValue{{Key: []byte("a")}, {Key: []byte("c")}}, nil)
	stop := errors.New("stop")
	for _, at := range []string{"a", "b", "c"} {
		var last string
		err := tx.ScanPrefix(ctx, nil, func(k, _ []byte) (bool, error) {
			last = string(k)
			if last == at {
				return true, stop
			}
			return true, nil
		})
		if !errors.Is(err, stop) || last != at {
			t.Fatalf("berhenti di %q dengan %v, mau %q", last, err, at)
		}
	}
}

func TestTxnStore_storeTanpaScan_ditolak(t *testing.T) {
	tx, err := openTxnStore(struct{ Store }{newMemStore()})
	if err != nil {
		t.Fatal(err)
	}
	cb := func(_, _ []byte) (bool, error) { return true, nil }
	if err := tx.ScanPrefix(context.Background(), nil, cb); !errs.Is(err, "IC3012") {
		t.Fatalf("ScanPrefix = %v", err)
	}
	if err := tx.ScanRange(context.Background(), nil, nil, cb); !errs.Is(err, "IC3012") {
		t.Fatalf("ScanRange = %v", err)
	}
	if supportsRangeScan(tx) {
		t.Fatal("range scan dilaporkan didukung")
	}
}

func BenchmarkTxnStoreApply(b *testing.B) {
	ctx := context.Background()
	const batchKeys = 100
	puts := make([]KeyValue, batchKeys)
	for i := range batchKeys {
		puts[i] = KeyValue{
			Key:   []byte(fmt.Sprintf("kunci-%03d", i)),
			Value: []byte("nilai-yang-cukup-panjang-untuk-akuntansi-byte"),
		}
	}
	for _, limited := range []bool{false, true} {
		name := "tanpaBatas"
		if limited {
			name = "denganBatas"
		}
		b.Run(name, func(b *testing.B) {
			tx := &TxnStore{}
			if limited {
				tx.setLimits(1_000_000, 1<<30)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := tx.Apply(ctx, puts, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

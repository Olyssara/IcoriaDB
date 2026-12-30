package sql

import (
	"context"
	"encoding/binary"
	"math"
	"sync"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// rowIDBlockSize jumlah ID yang dipesan sekaligus ke penghitung durabel.
// Blok yang belum terpakai hilang saat restart, tetapi ID tidak pernah
// dipakai ulang; ini menukar celah dengan satu tulis durabel per blok.
const rowIDBlockSize uint64 = 256

// rowIDAllocator alokator hidden rowid tingkat database. Pemanggil yang
// berbagi database (Catalog) memakai satu instance sehingga alokasi aman
// antar-Session tanpa semaphore tulis.
type rowIDAllocator struct {
	store Store
	mu    sync.Mutex
	next  map[uint64]uint64 // ID berikutnya dalam blok; hanya valid bila <= end
	end   map[uint64]uint64 // batas atas blok inklusif
}

func newRowIDAllocator(store Store) *rowIDAllocator {
	return &rowIDAllocator{
		store: store,
		next:  make(map[uint64]uint64),
		end:   make(map[uint64]uint64),
	}
}

// AllocateRowID mengalokasikan rowid monoton untuk tabel tanpa primary key.
// ID diambil dari blok yang dipesan durabel; pemesanan blok baru menulis
// penghitung ke store di luar transaksi sehingga rollback tidak memakai
// ulang ID.
func (a *rowIDAllocator) AllocateRowID(ctx context.Context, tableID uint64) (uint64, error) {
	if tableID == 0 {
		return 0, errs.New("IC3001", "ID tabel nol", nil)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if next, ok := a.next[tableID]; ok && next <= a.end[tableID] {
		if next == a.end[tableID] {
			delete(a.next, tableID)
			delete(a.end, tableID)
		} else {
			a.next[tableID] = next + 1
		}
		return next, nil
	}
	key := RowIDKey(tableID)
	raw, found, err := a.store.Get(key)
	if err != nil {
		return 0, err
	}
	var last uint64
	if found {
		if len(raw) != 8 {
			return 0, errs.New("IC1003", "penghitung rowid korup", nil)
		}
		last = binary.BigEndian.Uint64(raw)
	}
	if last == math.MaxUint64 {
		return 0, errs.New("IC3011", "rowid tabel habis", nil)
	}
	first := last + 1
	end := uint64(math.MaxUint64)
	if math.MaxUint64-last >= rowIDBlockSize {
		end = last + rowIDBlockSize
	}
	val := make([]byte, 8)
	binary.BigEndian.PutUint64(val, end)
	if err := a.store.Apply(ctx, []KeyValue{{Key: key, Value: val}}, nil); err != nil {
		return 0, err
	}
	if first < end {
		a.next[tableID] = first + 1
		a.end[tableID] = end
	}
	return first, nil
}

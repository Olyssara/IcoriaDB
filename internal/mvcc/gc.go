package mvcc

import (
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrSnapshotTooOld menandai snapshot/pin yang lebih tua dari watermark GC
	// sehingga versi yang dibutuhkannya mungkin sudah dipadatkan.
	ErrSnapshotTooOld = errors.New("mvcc: snapshot lebih tua dari watermark GC")
	// ErrWatermarkRewind menandai permintaan GC ke watermark yang lebih kecil
	// dari watermark yang sudah diterapkan.
	ErrWatermarkRewind = errors.New("mvcc: watermark GC mundur")
	// ErrWatermarkFuture menandai watermark GC melewati commit terakhir.
	ErrWatermarkFuture = errors.New("mvcc: watermark GC melewati commit terakhir")
	// ErrWatermarkPinned menandai watermark GC yang melewati snapshot aktif
	// yang masih dipin.
	ErrWatermarkPinned = errors.New("mvcc: watermark GC melewati snapshot yang dipin")
)

// GCStats ringkasan satu langkah compaction versi MVCC.
type GCStats struct {
	Watermark       Timestamp
	VersionsRemoved int
	KeysCompacted   int
	KeysRemoved     int
}

// Pin menahan versi yang dibutuhkan snapshot pada timestamp ts agar tidak
// dipadatkan GC. Fungsi release yang dikembalikan idempoten dan wajib
// dipanggil setelah pembaca selesai. Pin ditolak bila ts berada di masa depan
// (ErrSnapshotFuture) atau sudah lebih tua dari watermark GC
// (ErrSnapshotTooOld).
func (s *Store) Pin(ts Timestamp) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts > s.lastCommit {
		return nil, fmt.Errorf("%w: pin=%s terakhir=%s", ErrSnapshotFuture, ts, s.lastCommit)
	}
	if ts < s.gcWatermark {
		return nil, fmt.Errorf("%w: pin=%s watermark=%s", ErrSnapshotTooOld, ts, s.gcWatermark)
	}
	return s.pinLocked(ts), nil
}

// pinLocked mendaftarkan pin; pemanggil wajib memegang s.mu dan sudah
// memvalidasi ts.
func (s *Store) pinLocked(ts Timestamp) func() {
	if s.pins == nil {
		s.pins = make(map[uint64]Timestamp)
	}
	s.nextPin++
	id := s.nextPin
	s.pins[id] = ts
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.pins, id)
			s.mu.Unlock()
		})
	}
}

// SnapshotPinned mengambil snapshot commit terakhir dan pin untuknya secara
// atomik. Pembaca wajib memanggil release setelah selesai agar GC dapat maju.
func (s *Store) SnapshotPinned() (*Snapshot, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := s.lastCommit
	if ts < s.gcWatermark {
		return nil, nil, fmt.Errorf("%w: snapshot=%s watermark=%s", ErrSnapshotTooOld, ts, s.gcWatermark)
	}
	return &Snapshot{store: s, ts: ts}, s.pinLocked(ts), nil
}

// SnapshotAtPinned mengambil snapshot historis pada ts dan pin untuknya
// secara atomik. Validasi timestamp sama dengan SnapshotAt.
func (s *Store) SnapshotAtPinned(ts Timestamp) (*Snapshot, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ts > s.lastCommit {
		return nil, nil, fmt.Errorf("%w: snapshot=%s terakhir=%s", ErrSnapshotFuture, ts, s.lastCommit)
	}
	if ts < s.gcWatermark {
		return nil, nil, fmt.Errorf("%w: snapshot=%s watermark=%s", ErrSnapshotTooOld, ts, s.gcWatermark)
	}
	return &Snapshot{store: s, ts: ts}, s.pinLocked(ts), nil
}

// GCWatermark mengembalikan watermark GC terakhir yang diterapkan (nol bila
// belum pernah GC).
func (s *Store) GCWatermark() Timestamp {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gcWatermark
}

// Watermark mengembalikan watermark aman yang dapat dipakai GC saat ini yaitu
// timestamp pin minimum, atau commit terakhir bila tidak ada pin aktif.
func (s *Store) Watermark() Timestamp {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.safeWatermarkLocked()
}

func (s *Store) safeWatermarkLocked() Timestamp {
	if len(s.pins) == 0 {
		return s.lastCommit
	}
	first := true
	var min Timestamp
	for _, ts := range s.pins {
		if first || ts < min {
			min = ts
			first = false
		}
	}
	return min
}

// GC menjalankan compaction versi sampai watermark aman saat ini. Versi yang
// dibutuhkan snapshot pada atau setelah watermark dipertahankan; versi lebih
// tua yang tidak lagi terlihat dan tombstone yang tidak menutupi nilai hidup
// dibuang. Pin aktif menahan watermark sehingga snapshot tetap konsisten.
func (s *Store) GC() (GCStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gcLocked(s.safeWatermarkLocked())
}

// GCTo menjalankan compaction versi sampai watermark eksplisit. Watermark
// harus monoton, tidak melewati commit terakhir, dan tidak melewati pin aktif.
func (s *Store) GCTo(watermark Timestamp) (GCStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if watermark < s.gcWatermark {
		return GCStats{}, fmt.Errorf("%w: watermark=%s diterapkan=%s",
			ErrWatermarkRewind, watermark, s.gcWatermark)
	}
	if watermark > s.lastCommit {
		return GCStats{}, fmt.Errorf("%w: watermark=%s terakhir=%s",
			ErrWatermarkFuture, watermark, s.lastCommit)
	}
	if len(s.pins) > 0 && watermark > s.safeWatermarkLocked() {
		return GCStats{}, fmt.Errorf("%w: watermark=%s pin minimum=%s",
			ErrWatermarkPinned, watermark, s.safeWatermarkLocked())
	}
	return s.gcLocked(watermark)
}

func (s *Store) gcLocked(watermark Timestamp) (GCStats, error) {
	if watermark <= s.gcWatermark {
		return GCStats{Watermark: s.gcWatermark}, nil
	}
	stats := GCStats{Watermark: watermark}
	for key, vs := range s.versions {
		kept, removed := compactVersions(vs, watermark)
		if removed == 0 {
			continue
		}
		stats.VersionsRemoved += removed
		if len(kept) == 0 {
			delete(s.versions, key)
			stats.KeysRemoved++
			continue
		}
		s.versions[key] = kept
		stats.KeysCompacted++
	}
	s.gcWatermark = watermark
	return stats, nil
}

// compactVersions adalah compaction filter untuk riwayat satu kunci. Semua
// pembaca berada pada snapshot >= watermark, sehingga cukup mempertahankan:
//   - versi basis terbaru <= watermark bila berupa nilai (tombstone basis
//     tidak perlu karena ketiadaannya sudah tampak sebagai tidak ada versi),
//   - seluruh transisi > watermark yang mengubah state terlihat, termasuk
//     tombstone yang menutupi nilai hidup; tombstone beruntun di depan state
//     kosong dibuang karena tidak mengubah hasil baca.
func compactVersions(vs []Version, watermark Timestamp) ([]Version, int) {
	if len(vs) == 0 {
		return vs, 0
	}
	idx := latestVisible(vs, watermark)
	kept := make([]Version, 0, len(vs))
	present := false
	start := 0
	if idx >= 0 {
		if !vs[idx].Deleted {
			kept = append(kept, vs[idx])
			present = true
		}
		start = idx + 1
	}
	for i := start; i < len(vs); i++ {
		v := vs[i]
		if v.Deleted {
			if !present {
				continue
			}
			present = false
			kept = append(kept, v)
			continue
		}
		present = true
		kept = append(kept, v)
	}
	removed := len(vs) - len(kept)
	if removed == 0 {
		return vs, 0
	}
	return kept, removed
}

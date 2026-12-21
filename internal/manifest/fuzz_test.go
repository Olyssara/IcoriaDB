package manifest

import (
	"testing"
)

// FuzzManifest_decodeEdit: decoder harus tidak pernah panic dan
// roundtrip encode→decode→encode harus identik untuk edit sah.
func FuzzManifest_decodeEdit(f *testing.F) {
	// seed: edit lengkap semua tag, edit minimal, masing-masing tag tunggal
	full := &Edit{
		Snapshot:         true,
		Comparator:       "icoria",
		LogNumber:        7,
		NextFileNum:      345,
		LastSeq:          9000,
		NewFiles:         []FileMeta{metaFile(0, 12, "a", "m"), metaFile(3, 13, "n", "z")},
		DeletedFiles:     []FileMeta{{Level: 1, FileID: 9}},
		NewBlobs:         []BlobMeta{{FileID: 20, Size: 4096, LiveBytes: 3000}},
		DeletedBlobs:     []uint64{4, 5},
		CompactPtrs:      []CompactPointer{{Level: 2, Key: []byte("kompak")}},
		GCWatermark:      777,
		HasGCWatermark:   true,
		FormatUpgrade:    2,
		HasFormatUpgrade: true,
	}
	f.Add(encodeEdit(full))
	f.Add(encodeEdit(&Edit{}))
	f.Add(encodeEdit(&Edit{NewFiles: []FileMeta{metaFile(0, 1, "", "")}}))
	f.Add([]byte{5})
	f.Add([]byte{12})
	f.Add([]byte{99, 1, 2, 3})

	f.Fuzz(func(t *testing.T, data []byte) {
		e, err := decodeEdit(data)
		if err != nil {
			return // payload tidak sah: sah untuk fuzz
		}
		again, err := decodeEdit(encodeEdit(e))
		if err != nil {
			t.Fatalf("edit sah gagal di-replay: %v", err)
		}
		if !editsEqual(e, again) {
			t.Fatalf("roundtrip berubah:\n %+v\n %+v", *e, *again)
		}
		// Apply juga harus tidak pernah panic
		v := NewVersion()
		_, _ = v.Apply(e)
	})
}

func editsEqual(a, b *Edit) bool {
	if a.Snapshot != b.Snapshot || a.Comparator != b.Comparator ||
		a.LogNumber != b.LogNumber || a.NextFileNum != b.NextFileNum ||
		a.LastSeq != b.LastSeq || a.GCWatermark != b.GCWatermark ||
		a.HasGCWatermark != b.HasGCWatermark ||
		a.FormatUpgrade != b.FormatUpgrade ||
		a.HasFormatUpgrade != b.HasFormatUpgrade {
		return false
	}
	if len(a.NewFiles) != len(b.NewFiles) || len(a.DeletedFiles) != len(b.DeletedFiles) ||
		len(a.NewBlobs) != len(b.NewBlobs) || len(a.DeletedBlobs) != len(b.DeletedBlobs) ||
		len(a.CompactPtrs) != len(b.CompactPtrs) {
		return false
	}
	for i := range a.NewFiles {
		x, y := a.NewFiles[i], b.NewFiles[i]
		if x.Level != y.Level || x.FileID != y.FileID || x.Size != y.Size ||
			x.MinTS != y.MinTS || x.MaxTS != y.MaxTS ||
			string(x.Smallest) != string(y.Smallest) ||
			string(x.Largest) != string(y.Largest) || x.SHA384 != y.SHA384 {
			return false
		}
	}
	for i := range a.DeletedFiles {
		if a.DeletedFiles[i].Level != b.DeletedFiles[i].Level ||
			a.DeletedFiles[i].FileID != b.DeletedFiles[i].FileID {
			return false
		}
	}
	for i := range a.NewBlobs {
		if a.NewBlobs[i] != b.NewBlobs[i] {
			return false
		}
	}
	for i := range a.DeletedBlobs {
		if a.DeletedBlobs[i] != b.DeletedBlobs[i] {
			return false
		}
	}
	for i := range a.CompactPtrs {
		if a.CompactPtrs[i].Level != b.CompactPtrs[i].Level ||
			string(a.CompactPtrs[i].Key) != string(b.CompactPtrs[i].Key) {
			return false
		}
	}
	return true
}

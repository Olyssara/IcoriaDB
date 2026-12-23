package sql

import (
	"encoding/binary"

	"github.com/Olyssara/IcoriaDB/internal/codec"
	"github.com/Olyssara/IcoriaDB/internal/crc32c"
	"github.com/Olyssara/IcoriaDB/internal/errs"
)

const (
	catalogMagic         = "ICSQLCAT"
	catalogFormatVersion = 1
	maxInt               = int(^uint(0) >> 1)
)

// encodeCatalog menyandikan state katalog ke record berversi + CRC32C.
// Format: magic(8) || uvarint(format_ver) || uvarint(version) ||
// uvarint(next_table_id) || uvarint(next_index_id) || uvarint(jumlah_tabel)
// || tabel... || CRC32C little-endian (4 byte).
func encodeCatalog(st catalogState) ([]byte, error) {
	out := make([]byte, 0, 256)
	out = append(out, catalogMagic...)
	out = codec.AppendUvarint(out, catalogFormatVersion)
	out = codec.AppendUvarint(out, st.version)
	out = codec.AppendUvarint(out, st.nextTableID)
	out = codec.AppendUvarint(out, st.nextIndexID)
	out = codec.AppendUvarint(out, uint64(len(st.tables)))
	for _, t := range st.tables {
		out = codec.AppendUvarint(out, t.ID)
		out = appendCatalogString(out, t.Schema())
		out = appendCatalogString(out, t.ObjectName())
		out = codec.AppendUvarint(out, uint64(len(t.Columns)))
		for _, c := range t.Columns {
			out = appendCatalogString(out, c.Name)
			out = appendCatalogString(out, c.Type.Name)
			out = codec.AppendUvarint(out, uint64(len(c.Type.Args)))
			for _, arg := range c.Type.Args {
				if arg < 0 {
					return nil, errs.New("IC2004", "argumen tipe katalog negatif", nil)
				}
				out = codec.AppendUvarint(out, uint64(arg))
			}
			if c.NotNull {
				out = append(out, 1)
			} else {
				out = append(out, 0)
			}
			out = appendCatalogString(out, c.Default)
		}
		if t.PrimaryKey != nil {
			out = append(out, 1)
			out = appendCatalogKey(out, *t.PrimaryKey)
		} else {
			out = append(out, 0)
		}
		out = codec.AppendUvarint(out, uint64(len(t.Uniques)))
		for _, u := range t.Uniques {
			out = appendCatalogKey(out, u)
		}
		out = codec.AppendUvarint(out, uint64(len(t.Checks)))
		for _, c := range t.Checks {
			out = appendCatalogString(out, c.Name)
			out = appendCatalogString(out, c.Expr)
		}
		out = codec.AppendUvarint(out, uint64(len(t.ForeignKeys)))
		for _, fk := range t.ForeignKeys {
			out = appendCatalogString(out, fk.Name)
			out = appendCatalogStrings(out, fk.Columns)
			ref := fk.Ref
			if len(ref) != 2 {
				return nil, errs.New("IC2004", "nama referensi FK tidak ternormalisasi", nil)
			}
			out = appendCatalogString(out, ref[0])
			out = appendCatalogString(out, ref[1])
			out = appendCatalogStrings(out, fk.RefColumns)
		}
		out = codec.AppendUvarint(out, uint64(len(t.Indexes)))
		for _, idx := range t.Indexes {
			out = codec.AppendUvarint(out, idx.ID)
			out = appendCatalogString(out, idx.Name)
			if idx.Unique {
				out = append(out, 1)
			} else {
				out = append(out, 0)
			}
			out = appendCatalogStrings(out, idx.Columns)
		}
	}
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32c.Checksum(out))
	out = append(out, crc[:]...)
	return out, nil
}

func appendCatalogString(dst []byte, s string) []byte {
	dst = codec.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func appendCatalogStrings(dst []byte, list []string) []byte {
	dst = codec.AppendUvarint(dst, uint64(len(list)))
	for _, s := range list {
		dst = appendCatalogString(dst, s)
	}
	return dst
}

func appendCatalogKey(dst []byte, k KeyConstraint) []byte {
	dst = appendCatalogString(dst, k.Name)
	return appendCatalogStrings(dst, k.Columns)
}

// decodeCatalog memvalidasi CRC, versi format, dan struktur record.
func decodeCatalog(raw []byte) (catalogState, error) {
	if len(raw) < len(catalogMagic)+4 {
		return catalogState{}, errs.New("IC1003", "katalog terpotong", nil)
	}
	payload := raw[:len(raw)-4]
	wantCRC := binary.LittleEndian.Uint32(raw[len(raw)-4:])
	if got := crc32c.Checksum(payload); got != wantCRC {
		return catalogState{}, errs.New("IC1002", "checksum katalog gagal", nil)
	}
	d := &catalogDecoder{b: payload}
	magic, err := d.take(len(catalogMagic))
	if err != nil || string(magic) != catalogMagic {
		return catalogState{}, errs.New("IC1003", "magic katalog tidak dikenal", nil)
	}
	formatVer, err := d.uvarint()
	if err != nil {
		return catalogState{}, err
	}
	if formatVer > catalogFormatVersion {
		return catalogState{}, errs.New("IC1006", "katalog dibuat versi format lebih baru", nil)
	}
	if formatVer != catalogFormatVersion {
		return catalogState{}, errs.New("IC1003", "versi format katalog tidak dikenal", nil)
	}
	var st catalogState
	if st.version, err = d.uvarint(); err != nil {
		return catalogState{}, err
	}
	if st.nextTableID, err = d.uvarint(); err != nil {
		return catalogState{}, err
	}
	if st.nextIndexID, err = d.uvarint(); err != nil {
		return catalogState{}, err
	}
	if st.nextTableID == 0 || st.nextIndexID == 0 {
		return catalogState{}, errs.New("IC1003", "penghitung ID katalog tidak valid", nil)
	}
	nTables, err := d.count("tabel")
	if err != nil {
		return catalogState{}, err
	}
	var tables []Table
	if nTables > 0 {
		tables = make([]Table, 0, nTables)
	}
	for i := 0; i < nTables; i++ {
		t, err := d.table()
		if err != nil {
			return catalogState{}, err
		}
		tables = append(tables, t)
	}
	if len(d.b) != 0 {
		return catalogState{}, errs.New("IC1003", "byte sisa pada record katalog", nil)
	}
	st.tables = tables
	if err := validateDecodedCatalog(&st); err != nil {
		return catalogState{}, err
	}
	sortTables(st.tables)
	return st, nil
}

// validateDecodedCatalog memastikan invarian semantik tetap berlaku pada
// record yang lolos CRC, sehingga katalog korup terdeteksi saat dibuka.
func validateDecodedCatalog(st *catalogState) error {
	if st.nextTableID == 0 || st.nextIndexID == 0 {
		return errs.New("IC1003", "penghitung ID katalog tidak valid", nil)
	}
	byName := make(map[string]*Table, len(st.tables))
	colSets := make(map[string]map[string]struct{}, len(st.tables))
	seenTableIDs := make(map[uint64]struct{}, len(st.tables))
	seenIndexIDs := make(map[uint64]struct{})
	seenIndexNames := make(map[string]struct{})
	for i := range st.tables {
		t := &st.tables[i]
		if t.ID == 0 || t.ID >= st.nextTableID {
			return errs.New("IC1003", "ID tabel katalog di luar rentang", nil)
		}
		if _, dup := seenTableIDs[t.ID]; dup {
			return errs.New("IC1003", "ID tabel katalog duplikat", nil)
		}
		seenTableIDs[t.ID] = struct{}{}
		key := tableKey(t.Name)
		if _, dup := byName[key]; dup {
			return errs.New("IC1003", "nama tabel katalog duplikat", nil)
		}
		byName[key] = t
		cols := make(map[string]struct{}, len(t.Columns))
		for _, c := range t.Columns {
			if c.Name == "" {
				return errs.New("IC1003", "nama kolom katalog kosong", nil)
			}
			if _, err := ParseTypeName(c.Type); err != nil {
				return errs.New("IC1003", "tipe kolom katalog tidak valid", err)
			}
			if _, dup := cols[c.Name]; dup {
				return errs.New("IC1003", "nama kolom katalog duplikat", nil)
			}
			cols[c.Name] = struct{}{}
		}
		colSets[key] = cols
		if t.PrimaryKey != nil {
			if err := validateStoredColumns(t.PrimaryKey.Columns, cols); err != nil {
				return err
			}
			for _, c := range t.PrimaryKey.Columns {
				col, _ := t.Column(c)
				if !col.NotNull {
					return errs.New("IC1003", "kolom PRIMARY KEY katalog tidak NOT NULL", nil)
				}
			}
		}
		for _, u := range t.Uniques {
			if err := validateStoredColumns(u.Columns, cols); err != nil {
				return err
			}
		}
		for _, idx := range t.Indexes {
			if idx.ID == 0 || idx.ID >= st.nextIndexID {
				return errs.New("IC1003", "ID indeks katalog di luar rentang", nil)
			}
			if _, dup := seenIndexIDs[idx.ID]; dup {
				return errs.New("IC1003", "ID indeks katalog duplikat", nil)
			}
			seenIndexIDs[idx.ID] = struct{}{}
			if idx.Name == "" {
				return errs.New("IC1003", "nama indeks katalog kosong", nil)
			}
			idxKey := tableKey(QualifiedName{t.Schema(), idx.Name})
			if _, dup := seenIndexNames[idxKey]; dup {
				return errs.New("IC1003", "nama indeks katalog duplikat", nil)
			}
			seenIndexNames[idxKey] = struct{}{}
			if err := validateStoredColumns(idx.Columns, cols); err != nil {
				return err
			}
		}
		for _, fk := range t.ForeignKeys {
			if err := validateStoredColumns(fk.Columns, cols); err != nil {
				return err
			}
			if len(fk.RefColumns) == 0 || len(fk.Columns) != len(fk.RefColumns) {
				return errs.New("IC1003", "jumlah kolom foreign key katalog tidak cocok", nil)
			}
		}
	}
	for i := range st.tables {
		t := &st.tables[i]
		for _, fk := range t.ForeignKeys {
			refKey := tableKey(fk.Ref)
			target := byName[refKey]
			if target == nil {
				return errs.New("IC1003", "tabel referensi foreign key katalog tidak ada", nil)
			}
			if err := validateStoredColumns(fk.RefColumns, colSets[refKey]); err != nil {
				return err
			}
			if !hasUniqueKey(*target, fk.RefColumns) {
				return errs.New("IC1003", "kolom referensi foreign key katalog tidak unik", nil)
			}
		}
	}
	return nil
}

func validateStoredColumns(cols []string, colSet map[string]struct{}) error {
	if len(cols) == 0 {
		return errs.New("IC1003", "daftar kolom constraint katalog kosong", nil)
	}
	seen := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		if _, ok := colSet[c]; !ok {
			return errs.New("IC1003", "kolom "+c+" tidak ada pada tabel katalog", nil)
		}
		if _, dup := seen[c]; dup {
			return errs.New("IC1003", "kolom duplikat dalam constraint katalog", nil)
		}
		seen[c] = struct{}{}
	}
	return nil
}

type catalogDecoder struct {
	b []byte
}

func (d *catalogDecoder) take(n int) ([]byte, error) {
	if n < 0 || n > len(d.b) {
		return nil, errs.New("IC1003", "katalog terpotong", nil)
	}
	out := d.b[:n]
	d.b = d.b[n:]
	return out, nil
}

func (d *catalogDecoder) uvarint() (uint64, error) {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		return 0, errs.New("IC1003", "varint katalog rusak", nil)
	}
	d.b = d.b[n:]
	return v, nil
}

func (d *catalogDecoder) byteVal() (byte, error) {
	b, err := d.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (d *catalogDecoder) str() (string, error) {
	n, err := d.uvarint()
	if err != nil {
		return "", err
	}
	if n > uint64(len(d.b)) {
		return "", errs.New("IC1003", "string katalog terpotong", nil)
	}
	b, err := d.take(int(n))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// count membaca panjang daftar dan menolaknya bila melebihi sisa byte
// (setiap elemen memerlukan setidaknya satu byte) untuk mencegah alokasi
// raksasa dari data korup.
func (d *catalogDecoder) count(what string) (int, error) {
	n, err := d.uvarint()
	if err != nil {
		return 0, err
	}
	if n > uint64(len(d.b)) || n > uint64(maxInt) {
		return 0, errs.New("IC1003", "jumlah "+what+" katalog tidak valid", nil)
	}
	return int(n), nil
}

func (d *catalogDecoder) strings() ([]string, error) {
	n, err := d.count("string")
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		s, err := d.str()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (d *catalogDecoder) keyConstraint() (KeyConstraint, error) {
	name, err := d.str()
	if err != nil {
		return KeyConstraint{}, err
	}
	cols, err := d.strings()
	if err != nil {
		return KeyConstraint{}, err
	}
	if len(cols) == 0 {
		return KeyConstraint{}, errs.New("IC1003", "constraint kunci tanpa kolom", nil)
	}
	return KeyConstraint{Name: name, Columns: cols}, nil
}

func (d *catalogDecoder) table() (Table, error) {
	var t Table
	id, err := d.uvarint()
	if err != nil {
		return Table{}, err
	}
	t.ID = id
	schema, err := d.str()
	if err != nil {
		return Table{}, err
	}
	name, err := d.str()
	if err != nil {
		return Table{}, err
	}
	if schema == "" || name == "" {
		return Table{}, errs.New("IC1003", "nama tabel katalog kosong", nil)
	}
	t.Name = QualifiedName{schema, name}
	nCols, err := d.count("kolom")
	if err != nil {
		return Table{}, err
	}
	if nCols == 0 {
		return Table{}, errs.New("IC1003", "tabel katalog tanpa kolom", nil)
	}
	t.Columns = make([]Column, 0, nCols)
	colSeen := make(map[string]struct{}, nCols)
	for i := 0; i < nCols; i++ {
		colName, err := d.str()
		if err != nil {
			return Table{}, err
		}
		if colName == "" {
			return Table{}, errs.New("IC1003", "nama kolom katalog kosong", nil)
		}
		if _, dup := colSeen[colName]; dup {
			return Table{}, errs.New("IC1003", "nama kolom katalog duplikat", nil)
		}
		colSeen[colName] = struct{}{}
		typeName, err := d.str()
		if err != nil {
			return Table{}, err
		}
		if typeName == "" {
			return Table{}, errs.New("IC1003", "tipe kolom katalog kosong", nil)
		}
		nArgs, err := d.count("argumen tipe")
		if err != nil {
			return Table{}, err
		}
		var args []int
		if nArgs > 0 {
			args = make([]int, 0, nArgs)
		}
		for j := 0; j < nArgs; j++ {
			arg, err := d.uvarint()
			if err != nil {
				return Table{}, err
			}
			if arg > uint64(maxInt) {
				return Table{}, errs.New("IC1003", "argumen tipe katalog terlalu besar", nil)
			}
			args = append(args, int(arg))
		}
		flags, err := d.byteVal()
		if err != nil {
			return Table{}, err
		}
		if flags > 1 {
			return Table{}, errs.New("IC1003", "flag kolom katalog tidak dikenal", nil)
		}
		def, err := d.str()
		if err != nil {
			return Table{}, err
		}
		t.Columns = append(t.Columns, Column{
			Name:    colName,
			Type:    TypeName{Name: typeName, Args: args},
			NotNull: flags == 1,
			Default: def,
		})
	}
	pkFlag, err := d.byteVal()
	if err != nil {
		return Table{}, err
	}
	switch pkFlag {
	case 0:
	case 1:
		pk, err := d.keyConstraint()
		if err != nil {
			return Table{}, err
		}
		t.PrimaryKey = &pk
	default:
		return Table{}, errs.New("IC1003", "flag primary key katalog tidak dikenal", nil)
	}
	nUniques, err := d.count("unique")
	if err != nil {
		return Table{}, err
	}
	if nUniques > 0 {
		t.Uniques = make([]KeyConstraint, 0, nUniques)
	}
	for i := 0; i < nUniques; i++ {
		u, err := d.keyConstraint()
		if err != nil {
			return Table{}, err
		}
		t.Uniques = append(t.Uniques, u)
	}
	nChecks, err := d.count("check")
	if err != nil {
		return Table{}, err
	}
	if nChecks > 0 {
		t.Checks = make([]CheckConstraint, 0, nChecks)
	}
	for i := 0; i < nChecks; i++ {
		cn, err := d.str()
		if err != nil {
			return Table{}, err
		}
		expr, err := d.str()
		if err != nil {
			return Table{}, err
		}
		if expr == "" {
			return Table{}, errs.New("IC1003", "ekspresi check katalog kosong", nil)
		}
		t.Checks = append(t.Checks, CheckConstraint{Name: cn, Expr: expr})
	}
	nFKs, err := d.count("foreign key")
	if err != nil {
		return Table{}, err
	}
	if nFKs > 0 {
		t.ForeignKeys = make([]ForeignKey, 0, nFKs)
	}
	for i := 0; i < nFKs; i++ {
		fkName, err := d.str()
		if err != nil {
			return Table{}, err
		}
		fkCols, err := d.strings()
		if err != nil {
			return Table{}, err
		}
		refSchema, err := d.str()
		if err != nil {
			return Table{}, err
		}
		refName, err := d.str()
		if err != nil {
			return Table{}, err
		}
		refCols, err := d.strings()
		if err != nil {
			return Table{}, err
		}
		if len(fkCols) == 0 || len(refCols) == 0 || refSchema == "" || refName == "" {
			return Table{}, errs.New("IC1003", "foreign key katalog tidak lengkap", nil)
		}
		t.ForeignKeys = append(t.ForeignKeys, ForeignKey{
			Name:       fkName,
			Columns:    fkCols,
			Ref:        QualifiedName{refSchema, refName},
			RefColumns: refCols,
		})
	}
	nIdx, err := d.count("indeks")
	if err != nil {
		return Table{}, err
	}
	if nIdx > 0 {
		t.Indexes = make([]Index, 0, nIdx)
	}
	for i := 0; i < nIdx; i++ {
		idxID, err := d.uvarint()
		if err != nil {
			return Table{}, err
		}
		idxName, err := d.str()
		if err != nil {
			return Table{}, err
		}
		uniqueFlag, err := d.byteVal()
		if err != nil {
			return Table{}, err
		}
		if uniqueFlag > 1 {
			return Table{}, errs.New("IC1003", "flag indeks katalog tidak dikenal", nil)
		}
		idxCols, err := d.strings()
		if err != nil {
			return Table{}, err
		}
		if idxName == "" || len(idxCols) == 0 {
			return Table{}, errs.New("IC1003", "indeks katalog tidak lengkap", nil)
		}
		t.Indexes = append(t.Indexes, Index{
			ID:      idxID,
			Name:    idxName,
			Columns: idxCols,
			Unique:  uniqueFlag == 1,
		})
	}
	return t, nil
}

package sql

// Statement pernyataan SQL hasil parsing.
type Statement interface {
	stmtNode()
}

// Expr ekspresi SQL hasil parsing.
type Expr interface {
	exprNode()
}

// QualifiedName nama objek berpotensi berskema (mis. schema.table).
type QualifiedName []string

// LiteralKind jenis literal.
type LiteralKind uint8

const (
	LiteralNull LiteralKind = iota
	LiteralBool
	LiteralNumber
	LiteralString
	LiteralParameter
	LiteralDefault
)

// Literal nilai konstanta/parameter; Value bentuk teks aslinya.
type Literal struct {
	Kind  LiteralKind
	Value string
}

func (*Literal) exprNode() {}

// ColumnRef referensi kolom, mis. id atau t.id.
type ColumnRef struct {
	Parts []string
}

func (*ColumnRef) exprNode() {}

// Star mewakili "*" pada daftar SELECT atau COUNT(*).
type Star struct{}

func (*Star) exprNode() {}

// UnaryExpr operasi unary (NOT, -, +).
type UnaryExpr struct {
	Op   string
	Expr Expr
}

func (*UnaryExpr) exprNode() {}

// BinaryExpr operasi biner.
type BinaryExpr struct {
	Left  Expr
	Op    string
	Right Expr
}

func (*BinaryExpr) exprNode() {}

// IsExpr ekspresi IS [NOT] NULL/TRUE/FALSE/UNKNOWN.
type IsExpr struct {
	Expr Expr
	Not  bool
	What string
}

func (*IsExpr) exprNode() {}

// BetweenExpr ekspresi [NOT] BETWEEN LOW AND HIGH.
type BetweenExpr struct {
	Expr Expr
	Low  Expr
	High Expr
	Not  bool
}

func (*BetweenExpr) exprNode() {}

// InExpr ekspresi [NOT] IN (daftar).
type InExpr struct {
	Expr Expr
	List []Expr
	Not  bool
}

func (*InExpr) exprNode() {}

// LikeExpr ekspresi [NOT] LIKE/ILIKE pattern.
type LikeExpr struct {
	Expr    Expr
	Pattern Expr
	Not     bool
	ILike   bool
}

func (*LikeExpr) exprNode() {}

// FuncCall pemanggilan fungsi; Star=true untuk COUNT(*).
type FuncCall struct {
	Name string
	Args []Expr
	Star bool
}

func (*FuncCall) exprNode() {}

// CastExpr ekspresi CAST(expr AS tipe) atau expr::tipe.
type CastExpr struct {
	Expr Expr
	Type TypeName
}

func (*CastExpr) exprNode() {}

// TypeName tipe data SQL; Name dinormalisasi huruf besar (mis. "DOUBLE PRECISION").
type TypeName struct {
	Name string
	Args []int
}

// SelectItem satu item proyeksi SELECT.
type SelectItem struct {
	Expr  Expr
	Alias string
}

// OrderBy item ORDER BY.
type OrderBy struct {
	Expr Expr
	Desc bool
}

// TableRef tabel dengan alias opsional.
type TableRef struct {
	Name  QualifiedName
	Alias string
}

// JoinClause join ke tabel lain.
type JoinClause struct {
	Type  string // INNER, LEFT, RIGHT, FULL, CROSS
	Table TableRef
	On    Expr
	Using []string
}

// FromClause tabel dasar beserta rantai join-nya.
type FromClause struct {
	Base  TableRef
	Joins []JoinClause
}

// LockClause klausa penguncian baris SELECT FOR UPDATE/SHARE beserta
// kebijakan tunggunya. Strength bernilai "UPDATE" atau "SHARE".
type LockClause struct {
	Strength   string
	Nowait     bool
	SkipLocked bool
}

// SelectStmt pernyataan SELECT.
type SelectStmt struct {
	Distinct bool
	Items    []SelectItem
	From     []FromClause
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	OrderBy  []OrderBy
	Limit    Expr
	Offset   Expr
	Lock     *LockClause
}

func (*SelectStmt) stmtNode() {}

// ConfigStmt SHOW atau SET untuk parameter sesi PostgreSQL yang didukung.
type ConfigStmt struct {
	Name     string
	Value    string
	ValueSet bool
	Show     bool
	Default  bool
}

func (*ConfigStmt) stmtNode() {}

// TransactionIsolation level isolasi SQL yang diparse dari pernyataan
// transaksi. READ UNCOMMITTED diperlakukan sebagai READ COMMITTED.
type TransactionIsolation uint8

const (
	// IsolationDefault berarti mode tidak disebutkan.
	IsolationDefault TransactionIsolation = iota
	// IsolationReadCommitted adalah READ COMMITTED/READ UNCOMMITTED.
	IsolationReadCommitted
	// IsolationRepeatableRead adalah REPEATABLE READ.
	IsolationRepeatableRead
	// IsolationSerializable adalah SERIALIZABLE (ditolak sampai tahap 6).
	IsolationSerializable
)

// String mengembalikan nama SQL level isolasi huruf kecil.
func (i TransactionIsolation) String() string {
	switch i {
	case IsolationReadCommitted:
		return "read committed"
	case IsolationRepeatableRead:
		return "repeatable read"
	case IsolationSerializable:
		return "serializable"
	default:
		return ""
	}
}

// TransactionMode opsi mode transaksi: level isolasi dan read-only/write.
type TransactionMode struct {
	Isolation    TransactionIsolation
	IsolationSet bool
	ReadOnly     bool
	ReadOnlySet  bool
}

// BeginStmt pernyataan BEGIN atau START TRANSACTION.
type BeginStmt struct {
	Mode  TransactionMode
	Start bool
}

func (*BeginStmt) stmtNode() {}

// CommitStmt pernyataan COMMIT atau END.
type CommitStmt struct{}

func (*CommitStmt) stmtNode() {}

// RollbackStmt pernyataan ROLLBACK atau ABORT.
type RollbackStmt struct{}

func (*RollbackStmt) stmtNode() {}

// SetTransactionStmt pernyataan SET TRANSACTION.
type SetTransactionStmt struct {
	Mode TransactionMode
}

func (*SetTransactionStmt) stmtNode() {}

// SavepointStmt pernyataan SAVEPOINT (ditunda ke tahap 4).
type SavepointStmt struct {
	Name string
}

func (*SavepointStmt) stmtNode() {}

// RollbackToStmt pernyataan ROLLBACK TO SAVEPOINT (ditunda ke tahap 4).
type RollbackToStmt struct {
	Name string
}

func (*RollbackToStmt) stmtNode() {}

// ReleaseStmt pernyataan RELEASE SAVEPOINT (ditunda ke tahap 4).
type ReleaseStmt struct {
	Name string
}

func (*ReleaseStmt) stmtNode() {}

// InsertStmt pernyataan INSERT ... VALUES.
type InsertStmt struct {
	Table     QualifiedName
	Columns   []string
	Rows      [][]Expr
	Returning []SelectItem
}

func (*InsertStmt) stmtNode() {}

// Assignment pasangan target = nilai pada UPDATE.
type Assignment struct {
	Target *ColumnRef
	Value  Expr
}

// UpdateStmt pernyataan UPDATE.
type UpdateStmt struct {
	Table       QualifiedName
	Alias       string
	Assignments []Assignment
	Where       Expr
	Returning   []SelectItem
}

func (*UpdateStmt) stmtNode() {}

// DeleteStmt pernyataan DELETE.
type DeleteStmt struct {
	Table     QualifiedName
	Alias     string
	Where     Expr
	Returning []SelectItem
}

func (*DeleteStmt) stmtNode() {}

// ColumnConstraint constraint tingkat kolom.
type ColumnConstraint struct {
	Kind string // PRIMARY KEY, UNIQUE, NOT NULL, NULL, DEFAULT, CHECK, REFERENCES
	Name string
	Expr Expr
	Ref  *ForeignKeyRef
}

// ForeignKeyRef referensi FOREIGN KEY/REFERENCES.
type ForeignKeyRef struct {
	Table   QualifiedName
	Columns []string
}

// ColumnDef definisi kolom CREATE TABLE.
type ColumnDef struct {
	Name        string
	Type        TypeName
	Constraints []ColumnConstraint
}

// TableConstraint constraint tingkat tabel.
type TableConstraint struct {
	Kind    string // PRIMARY KEY, UNIQUE, CHECK, FOREIGN KEY
	Name    string
	Columns []string
	Expr    Expr
	Ref     *ForeignKeyRef
}

// CreateTableStmt pernyataan CREATE TABLE.
type CreateTableStmt struct {
	IfNotExists bool
	Name        QualifiedName
	Columns     []ColumnDef
	Constraints []TableConstraint
}

func (*CreateTableStmt) stmtNode() {}

// DropTableStmt pernyataan DROP TABLE.
type DropTableStmt struct {
	IfExists bool
	Names    []QualifiedName
}

func (*DropTableStmt) stmtNode() {}

// CreateIndexStmt pernyataan CREATE [UNIQUE] INDEX.
type CreateIndexStmt struct {
	Unique      bool
	IfNotExists bool
	Name        QualifiedName
	Table       QualifiedName
	Columns     []string
}

func (*CreateIndexStmt) stmtNode() {}

// DropIndexStmt pernyataan DROP INDEX. Table opsional untuk sintaks MySQL
// DROP INDEX nama ON tabel.
type DropIndexStmt struct {
	IfExists bool
	Name     QualifiedName
	Table    QualifiedName
}

func (*DropIndexStmt) stmtNode() {}

// PrepareStmt pernyataan PREPARE name [(tipe, ...)] AS pernyataan.
// Hanya SELECT/INSERT/UPDATE/DELETE yang dapat dipersiapkan.
type PrepareStmt struct {
	Name       string
	ParamTypes []TypeName
	Stmt       Statement
}

func (*PrepareStmt) stmtNode() {}

// ExecuteStmt pernyataan EXECUTE name [(argumen, ...)].
type ExecuteStmt struct {
	Name string
	Args []Expr
}

func (*ExecuteStmt) stmtNode() {}

// DeallocateStmt pernyataan DEALLOCATE [PREPARE] name|ALL.
type DeallocateStmt struct {
	Name string
	All  bool
}

func (*DeallocateStmt) stmtNode() {}

// CopyDirection arah pernyataan COPY.
type CopyDirection uint8

const (
	// CopyIn membaca data dari klien (FROM STDIN).
	CopyIn CopyDirection = iota
	// CopyOut mengirim data ke klien (TO STDOUT).
	CopyOut
)

// CopyStmt pernyataan COPY table/query FROM STDIN atau TO STDOUT. Format
// default text; opsi disimpan setelah parser menerapkan nilai default.
type CopyStmt struct {
	Table     QualifiedName
	Columns   []string
	Query     *SelectStmt
	Direction CopyDirection
	Format    string // text, csv, binary
	Header    bool
	Delimiter string
	Null      string
	Quote     string
	Escape    string
	Encoding  string
	opts      copyOptionFlags
}

func (*CopyStmt) stmtNode() {}

// copyOptionFlags mencatat opsi yang disebut eksplisit agar default dan
// validasi dapat membedakan opsi kosong dari opsi yang tidak diberikan.
type copyOptionFlags struct {
	format    bool
	header    bool
	delimiter bool
	null      bool
	quote     bool
	escape    bool
	encoding  bool
}

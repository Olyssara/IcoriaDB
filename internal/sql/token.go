// Package sql berisi lexer, parser, dan lapisan SQL dasar IcoriaDB.
package sql

import (
	"strconv"
	"strings"
)

// Dialect memilih aturan leksikal/parsing SQL yang diikuti.
type Dialect uint8

const (
	// Postgres dialek PostgreSQL.
	Postgres Dialect = iota
	// MySQL dialek MySQL/MariaDB.
	MySQL
)

func (d Dialect) String() string {
	switch d {
	case Postgres:
		return "postgres"
	case MySQL:
		return "mysql"
	default:
		return "dialect(" + strconv.Itoa(int(d)) + ")"
	}
}

// TokenType kategori token hasil lexing.
type TokenType uint8

const (
	TokenEOF TokenType = iota
	TokenError
	TokenIdent
	TokenKeyword
	TokenNumber
	TokenString
	TokenParameter
	TokenPunct
	TokenOperator
)

func (t TokenType) String() string {
	switch t {
	case TokenEOF:
		return "EOF"
	case TokenError:
		return "ERROR"
	case TokenIdent:
		return "IDENT"
	case TokenKeyword:
		return "KEYWORD"
	case TokenNumber:
		return "NUMBER"
	case TokenString:
		return "STRING"
	case TokenParameter:
		return "PARAMETER"
	case TokenPunct:
		return "PUNCT"
	case TokenOperator:
		return "OPERATOR"
	default:
		return "TOKEN(" + strconv.Itoa(int(t)) + ")"
	}
}

// Pos posisi token di sumber; Offset berbasis byte, Line/Column 1-based.
type Pos struct {
	Offset int
	Line   int
	Column int
}

// Token satu unit leksikal.
type Token struct {
	Type TokenType
	Lit  string
	Pos  Pos
}

// IsKeyword membandingkan kata kunci tanpa memedulikan huruf besar/kecil.
func (t Token) IsKeyword(kw string) bool {
	return t.Type == TokenKeyword && strings.EqualFold(t.Lit, kw)
}

// IsOperator memeriksa operator berdasarkan literal.
func (t Token) IsOperator(op string) bool {
	return t.Type == TokenOperator && t.Lit == op
}

// IsPunct memeriksa tanda baca berdasarkan literal.
func (t Token) IsPunct(p string) bool {
	return t.Type == TokenPunct && t.Lit == p
}

// keywords daftar kata kunci SQL inti yang dikenali kedua dialek.
var keywords = map[string]struct{}{
	"ALL": {}, "ALTER": {}, "AND": {}, "AS": {}, "ASC": {}, "BETWEEN": {},
	"BIGINT": {}, "BINARY": {}, "BIT": {}, "BOOL": {}, "BOOLEAN": {},
	"ABORT": {}, "BEGIN": {}, "BY": {}, "BYTEA": {}, "CASE": {}, "CAST": {}, "CHAR": {}, "CHARACTER": {},
	"CHECK": {}, "COLLATE": {}, "COLUMN": {}, "CONSTRAINT": {}, "COPY": {}, "CREATE": {},
	"COMMIT": {}, "CROSS": {}, "CURRENT": {}, "DATE": {}, "DECIMAL": {}, "DEFAULT": {},
	"DELETE": {}, "DEALLOCATE": {}, "DESC": {}, "DISTINCT": {}, "DOUBLE": {}, "DROP": {},
	"ELSE": {}, "END": {}, "EXECUTE": {}, "EXISTS": {}, "FALSE": {}, "FLOAT": {},
	"FOR": {}, "FOREIGN": {}, "FROM": {}, "FULL": {}, "GROUP": {}, "HAVING": {},
	"IF": {}, "ILIKE": {}, "IN": {}, "INDEX": {}, "INNER": {},
	"INSERT": {}, "INT": {}, "INTEGER": {}, "INTERVAL": {}, "INTO": {},
	"IS": {}, "JOIN": {}, "KEY": {}, "LEFT": {}, "LIKE": {},
	"LIMIT": {}, "NOT": {}, "NULL": {}, "NUMERIC": {}, "OFFSET": {},
	"ON": {}, "OR": {}, "ORDER": {}, "OUTER": {}, "PRECISION": {},
	"PREPARE": {}, "PRIMARY": {}, "REAL": {}, "REFERENCES": {}, "RELEASE": {}, "RETURNING": {}, "ROLLBACK": {},
	"RIGHT": {}, "SAVEPOINT": {}, "SELECT": {}, "SET": {}, "SHOW": {}, "SESSION": {}, "START": {}, "TO": {}, "SHARE": {}, "SKIP": {}, "LOCKED": {}, "NOWAIT": {}, "SMALLINT": {}, "TABLE": {},
	"TEXT": {}, "THEN": {}, "TIME": {}, "TIMESTAMP": {}, "TIMESTAMPTZ": {},
	"TRUE": {}, "UNION": {}, "UNIQUE": {}, "UNKNOWN": {}, "UPDATE": {},
	"USING": {}, "UUID": {}, "VALUES": {}, "VARCHAR": {}, "WHEN": {},
	"WHERE": {}, "WITH": {},
}

// IsKeyword melaporkan apakah lit kata kunci SQL yang dikenali lexer.
func IsKeyword(lit string) bool {
	_, ok := keywords[strings.ToUpper(lit)]
	return ok
}

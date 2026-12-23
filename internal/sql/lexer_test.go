package sql

import (
	"reflect"
	"testing"
)

func lexAll(t *testing.T, src string, dialect Dialect) []Token {
	t.Helper()
	l := NewLexer(src, dialect)
	var out []Token
	for i := 0; i < len(src)+8; i++ {
		tok := l.Next()
		if tok.Type == TokenEOF {
			tok2 := l.Next()
			if tok2.Type != TokenEOF {
				t.Fatalf("Next setelah EOF = %+v, mau EOF", tok2)
			}
			return out
		}
		out = append(out, tok)
		if tok.Type == TokenError {
			if next := l.Next(); next.Type != TokenEOF {
				t.Fatalf("Next setelah Error = %+v, mau EOF", next)
			}
			return out
		}
	}
	t.Fatalf("lexer tidak mencapai EOF untuk %q", src)
	return nil
}

func TestLexer_kataKunciDanIdentifier(t *testing.T) {
	got := lexAll(t, `SELECT id, "Nama" FROM users WHERE id >= $1 AND s IS NOT NULL;`, Postgres)
	want := []Token{
		{Type: TokenKeyword, Lit: "SELECT"},
		{Type: TokenIdent, Lit: "id"},
		{Type: TokenPunct, Lit: ","},
		{Type: TokenIdent, Lit: "Nama"},
		{Type: TokenKeyword, Lit: "FROM"},
		{Type: TokenIdent, Lit: "users"},
		{Type: TokenKeyword, Lit: "WHERE"},
		{Type: TokenIdent, Lit: "id"},
		{Type: TokenOperator, Lit: ">="},
		{Type: TokenParameter, Lit: "$1"},
		{Type: TokenKeyword, Lit: "AND"},
		{Type: TokenIdent, Lit: "s"},
		{Type: TokenKeyword, Lit: "IS"},
		{Type: TokenKeyword, Lit: "NOT"},
		{Type: TokenKeyword, Lit: "NULL"},
		{Type: TokenPunct, Lit: ";"},
	}
	if len(got) != len(want) {
		t.Fatalf("jumlah token = %d (%+v), mau %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i].Type != want[i].Type || got[i].Lit != want[i].Lit {
			t.Fatalf("token %d = %s %q, mau %s %q", i, got[i].Type, got[i].Lit, want[i].Type, want[i].Lit)
		}
	}
	if !got[0].IsKeyword("select") || !got[8].IsOperator(">=") || !got[2].IsPunct(",") {
		t.Fatalf("helper pencocokan token gagal: %+v", got)
	}
}

func TestLexer_posisiToken(t *testing.T) {
	got := lexAll(t, "SELECT\n  nama FROM t", Postgres)
	if len(got) != 4 {
		t.Fatalf("token = %+v", got)
	}
	if got[0].Pos != (Pos{Offset: 0, Line: 1, Column: 1}) {
		t.Fatalf("pos SELECT = %+v", got[0].Pos)
	}
	if got[1].Pos != (Pos{Offset: 9, Line: 2, Column: 3}) {
		t.Fatalf("pos nama = %+v", got[1].Pos)
	}
	if got[2].Pos != (Pos{Offset: 14, Line: 2, Column: 8}) {
		t.Fatalf("pos FROM = %+v", got[2].Pos)
	}
}

func TestLexer_identifierBerisiAngka(t *testing.T) {
	got := lexAll(t, "t1 users_2 x$y", Postgres)
	if len(got) != 3 || got[0].Lit != "t1" || got[1].Lit != "users_2" || got[2].Lit != "x$y" {
		t.Fatalf("token = %+v", got)
	}
	for _, tok := range got {
		if tok.Type != TokenIdent {
			t.Fatalf("token %q bertipe %s, mau IDENT", tok.Lit, tok.Type)
		}
	}
}

func TestLexer_angka(t *testing.T) {
	got := lexAll(t, "123 12.5 .5 1e10 1e-3 0xFF", MySQL)
	lits := make([]string, 0, len(got))
	for _, tok := range got {
		if tok.Type != TokenNumber {
			t.Fatalf("token %q bertipe %s, mau NUMBER", tok.Lit, tok.Type)
		}
		lits = append(lits, tok.Lit)
	}
	want := []string{"123", "12.5", ".5", "1e10", "1e-3", "0xFF"}
	if !reflect.DeepEqual(lits, want) {
		t.Fatalf("angka = %v, mau %v", lits, want)
	}
	// PostgreSQL tidak mengenal literal 0x: 0 lalu identifier xFF.
	pg := lexAll(t, "0xFF", Postgres)
	if len(pg) != 2 || pg[0].Type != TokenNumber || pg[0].Lit != "0" || pg[1].Type != TokenIdent || pg[1].Lit != "xFF" {
		t.Fatalf("0xFF di PostgreSQL = %+v", pg)
	}
}

func TestLexer_stringDanEscape(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		dialect Dialect
		want    []string
	}{
		{"pg quote ganda", `'it''s'`, Postgres, []string{"it's"}},
		{"pg backslash literal", `'a\nb'`, Postgres, []string{`a\nb`}},
		{"pg escape string", `E'a\nb'`, Postgres, []string{"a\nb"}},
		{"mysql backslash", `'a\nb'`, MySQL, []string{"a\nb"}},
		{"mysql kutip ganda string", `"kutip ''"`, MySQL, []string{"kutip ''"}},
		{"dua string", `'a' 'b'`, Postgres, []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lexAll(t, tc.src, tc.dialect)
			if len(got) != len(tc.want) {
				t.Fatalf("token = %+v, mau lit %v", got, tc.want)
			}
			for i, tok := range got {
				if tok.Type != TokenString || tok.Lit != tc.want[i] {
					t.Fatalf("token %d = %s %q, mau STRING %q", i, tok.Type, tok.Lit, tc.want[i])
				}
			}
		})
	}
}

func TestLexer_identifierTerkutip(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		dialect Dialect
		want    string
	}{
		{"pg kutip ganda", `"na""ma"`, Postgres, `na"ma`},
		{"mysql backtick", "`na``ma`", MySQL, "na`ma"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lexAll(t, tc.src, tc.dialect)
			if len(got) != 1 || got[0].Type != TokenIdent || got[0].Lit != tc.want {
				t.Fatalf("token = %+v, mau IDENT %q", got, tc.want)
			}
		})
	}
}

func TestLexer_komentarDialek(t *testing.T) {
	// PostgreSQL: "--" selalu komentar, komentar blok bersarang.
	got := lexAll(t, "SELECT 1--2\n/* a /* b */ c */ 3", Postgres)
	if len(got) != 3 || got[0].IsKeyword("SELECT") == false || got[1].Lit != "1" || got[2].Lit != "3" {
		t.Fatalf("PG komentar = %+v", got)
	}
	// MySQL: "--" tanpa spasi adalah minus, '#' komentar, blok tidak bersarang.
	got = lexAll(t, "SELECT 1--2 # komentar\n/* inner /* end */ 3", MySQL)
	lits := make([]string, 0, len(got))
	for _, tok := range got {
		lits = append(lits, tok.Lit)
	}
	want := []string{"SELECT", "1", "-", "-", "2", "3"}
	if !reflect.DeepEqual(lits, want) {
		t.Fatalf("MySQL komentar = %v, mau %v", lits, want)
	}
	// MySQL "--" dengan spasi adalah komentar.
	got = lexAll(t, "SELECT 1 -- komentar\n2", MySQL)
	if len(got) != 3 || got[2].Lit != "2" {
		t.Fatalf("MySQL -- spasi = %+v", got)
	}
}

func TestLexer_parameterDanOperatorDialek(t *testing.T) {
	pg := lexAll(t, "a ? b # c -> ->> #>> :: || <=", Postgres)
	pgLits := make([]string, 0, len(pg))
	for _, tok := range pg {
		if tok.Type != TokenIdent && tok.Type != TokenOperator {
			t.Fatalf("token PG tak terduga: %+v", tok)
		}
		pgLits = append(pgLits, tok.Lit)
	}
	wantPG := []string{"a", "?", "b", "#", "c", "->", "->>", "#>>", "::", "||", "<="}
	if !reflect.DeepEqual(pgLits, wantPG) {
		t.Fatalf("operator PG = %v, mau %v", pgLits, wantPG)
	}
	my := lexAll(t, "a ? ?1 $var", MySQL)
	if len(my) != 5 || my[1].Type != TokenParameter || my[1].Lit != "?" || my[2].Type != TokenParameter || my[2].Lit != "?" || my[3].Type != TokenNumber || my[3].Lit != "1" || my[4].Type != TokenIdent || my[4].Lit != "$var" {
		t.Fatalf("token MySQL = %+v", my)
	}
}

func TestLexer_errorToken(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		dialect Dialect
		wantPos Pos
	}{
		{"string tak ditutup", "SELECT 'abc", Postgres, Pos{Offset: 7, Line: 1, Column: 8}},
		{"komentar tak ditutup", "/* abc", Postgres, Pos{Offset: 0, Line: 1, Column: 1}},
		{"identifier kutip tak ditutup", `"abc`, Postgres, Pos{Offset: 0, Line: 1, Column: 1}},
		{"backtick di PG", "`x`", Postgres, Pos{Offset: 0, Line: 1, Column: 1}},
		{"parameter dolar salah", "$x", Postgres, Pos{Offset: 0, Line: 1, Column: 1}},
		{"karakter tak dikenal", "SELECT \\", Postgres, Pos{Offset: 7, Line: 1, Column: 8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := lexAll(t, tc.src, tc.dialect)
			if len(got) == 0 || got[len(got)-1].Type != TokenError {
				t.Fatalf("token = %+v, mau diakhiri ERROR", got)
			}
			errTok := got[len(got)-1]
			if errTok.Lit == "" || errTok.Pos != tc.wantPos {
				t.Fatalf("error = %+v, mau pos %+v", errTok, tc.wantPos)
			}
		})
	}
}

func TestLexer_identifierKosongError(t *testing.T) {
	got := lexAll(t, `""`, Postgres)
	if len(got) != 1 || got[0].Type != TokenError {
		t.Fatalf("token = %+v, mau ERROR identifier kosong", got)
	}
}

func FuzzLexer(f *testing.F) {
	seeds := []struct {
		src string
		d   byte
	}{
		{"SELECT 1", 0},
		{"SELECT 'a''b', \"x\" FROM t WHERE id >= $1", 0},
		{"SELECT `a`, ? FROM t # komentar\n", 1},
		{"/* a /* b */ c */ E'\\n'", 0},
		{"0xFF + 1.5e-3 -- komentar", 1},
		{"SELECT 'tidak ditutup", 0},
		{"`x`", 0},
	}
	for _, s := range seeds {
		f.Add(s.src, s.d)
	}
	f.Fuzz(func(t *testing.T, src string, d byte) {
		dialect := Postgres
		if d%2 == 1 {
			dialect = MySQL
		}
		l := NewLexer(src, dialect)
		for i := 0; i < len(src)+8; i++ {
			tok := l.Next()
			if tok.Pos.Offset < 0 || tok.Pos.Offset > len(src) || tok.Pos.Line < 1 || tok.Pos.Column < 1 {
				t.Fatalf("posisi tidak valid: %+v (len=%d)", tok.Pos, len(src))
			}
			if tok.Type == TokenEOF {
				if l.Next().Type != TokenEOF {
					t.Fatal("token setelah EOF bukan EOF")
				}
				return
			}
			if tok.Type == TokenError {
				if tok.Lit == "" {
					t.Fatal("TokenError tanpa pesan")
				}
				if l.Next().Type != TokenEOF {
					t.Fatal("token setelah Error bukan EOF")
				}
				return
			}
		}
		t.Fatalf("lexer melebihi batas token untuk sumber len=%d", len(src))
	})
}

package sql

import (
	"strings"
)

// Lexer memecah teks SQL menjadi token sesuai dialek.
type Lexer struct {
	src     string
	dialect Dialect
	off     int
	line    int
	col     int
	failed  bool

	errPending string
	errPos     Pos
}

// NewLexer membuat lexer untuk src dengan dialek tertentu.
func NewLexer(src string, dialect Dialect) *Lexer {
	return &Lexer{src: src, dialect: dialect, line: 1, col: 1}
}

// Next mengembalikan token berikutnya. Setelah TokenError atau TokenEOF,
// pemanggilan berikutnya mengembalikan TokenEOF.
func (l *Lexer) Next() Token {
	if l.failed {
		return Token{Type: TokenEOF, Pos: l.pos()}
	}
	l.skipSpaceAndComments()
	if tok, ok := l.pendingError(); ok {
		return tok
	}
	if l.off >= len(l.src) {
		return Token{Type: TokenEOF, Pos: l.pos()}
	}
	start := l.pos()
	c := l.src[l.off]
	switch {
	case isIdentStart(c, l.dialect):
		return l.lexIdentOrEscapeString(start)
	case c == '\'':
		return l.lexString(start, '\'', l.dialect == MySQL)
	case c == '"':
		if l.dialect == MySQL {
			return l.lexString(start, '"', true)
		}
		return l.lexQuotedIdent(start, '"')
	case c == '`':
		if l.dialect != MySQL {
			return l.fail(start, "identifier kutip balik hanya didukung dialek MySQL")
		}
		return l.lexQuotedIdent(start, '`')
	case isDigit(c) || (c == '.' && isDigit(l.peekAt(1))):
		return l.lexNumber(start)
	case c == '$':
		return l.lexDollar(start)
	case c == '?':
		l.advance()
		if l.dialect == MySQL {
			return Token{Type: TokenParameter, Lit: "?", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "?", Pos: start}
	default:
		return l.lexPunctOrOperator(start)
	}
}

func (l *Lexer) pos() Pos {
	return Pos{Offset: l.off, Line: l.line, Column: l.col}
}

func (l *Lexer) peek() byte {
	if l.off >= len(l.src) {
		return 0
	}
	return l.src[l.off]
}

func (l *Lexer) peekAt(n int) byte {
	i := l.off + n
	if i < 0 || i >= len(l.src) {
		return 0
	}
	return l.src[i]
}

func (l *Lexer) advance() byte {
	if l.off >= len(l.src) {
		return 0
	}
	c := l.src[l.off]
	l.off++
	if c == '\n' {
		l.line++
		l.col = 1
	} else {
		l.col++
	}
	return c
}

// skipSpaceAndComments melewati spasi dan komentar. Error komentar tidak
// ditutup dicatat lewat pendingError agar posisi tetap di awal komentar.
func (l *Lexer) skipSpaceAndComments() {
	for {
		for l.off < len(l.src) && isSpace(l.src[l.off]) {
			l.advance()
		}
		if l.off >= len(l.src) {
			return
		}
		if l.src[l.off] == '-' && l.peekAt(1) == '-' && l.lineCommentAllowed() {
			for l.off < len(l.src) && l.advance() != '\n' {
			}
			continue
		}
		if l.src[l.off] == '#' && l.dialect == MySQL {
			for l.off < len(l.src) && l.advance() != '\n' {
			}
			continue
		}
		if l.src[l.off] == '/' && l.peekAt(1) == '*' {
			commentPos := l.pos()
			if msg := l.skipBlockComment(); msg != "" {
				l.errPending = msg
				l.errPos = commentPos
				l.off = len(l.src)
			}
			continue
		}
		return
	}
}

// pendingError mengembalikan error komentar blok yang tertunda.
func (l *Lexer) pendingError() (Token, bool) {
	if l.errPending == "" {
		return Token{}, false
	}
	msg := l.errPending
	l.errPending = ""
	l.failed = true
	return Token{Type: TokenError, Lit: msg, Pos: l.errPos}, true
}

// lineCommentAllowed: MySQL mensyaratkan whitespace/kontrol setelah "--";
// PostgreSQL menerima "--" tanpa syarat.
func (l *Lexer) lineCommentAllowed() bool {
	if l.dialect == Postgres {
		return true
	}
	c := l.peekAt(2)
	return c == 0 || c <= ' '
}

// skipBlockComment mengembalikan pesan error bila komentar tidak ditutup.
// PostgreSQL mendukung komentar blok bersarang; MySQL tidak.
func (l *Lexer) skipBlockComment() string {
	l.advance() // /
	l.advance() // *
	depth := 1
	for l.off < len(l.src) {
		if l.src[l.off] == '/' && l.peekAt(1) == '*' {
			l.advance()
			l.advance()
			if l.dialect == Postgres {
				depth++
			}
			continue
		}
		if l.src[l.off] == '*' && l.peekAt(1) == '/' {
			l.advance()
			l.advance()
			depth--
			if depth == 0 {
				return ""
			}
			continue
		}
		l.advance()
	}
	return "komentar blok tidak ditutup"
}

func (l *Lexer) fail(start Pos, msg string) Token {
	l.failed = true
	return Token{Type: TokenError, Lit: msg, Pos: start}
}

func (l *Lexer) lexIdentOrEscapeString(start Pos) Token {
	// E'...' (PostgreSQL escape string) harus dikenali sebelum identifier
	// satu huruf dianggap kata kunci/identifier.
	if l.dialect == Postgres && l.peekAt(1) == '\'' && (l.src[l.off] == 'E' || l.src[l.off] == 'e') {
		l.advance()
		return l.lexString(start, '\'', true)
	}
	l.advance()
	for l.off < len(l.src) && isIdentContinue(l.src[l.off]) {
		l.advance()
	}
	lit := l.src[start.Offset:l.off]
	if IsKeyword(lit) {
		return Token{Type: TokenKeyword, Lit: lit, Pos: start}
	}
	return Token{Type: TokenIdent, Lit: lit, Pos: start}
}

func (l *Lexer) lexString(start Pos, quote byte, backslash bool) Token {
	l.advance() // kutip pembuka
	var b strings.Builder
	for {
		if l.off >= len(l.src) {
			return l.fail(start, "literal string tidak ditutup")
		}
		c := l.peek()
		if c == quote {
			l.advance()
			if l.peek() == quote {
				l.advance()
				b.WriteByte(quote)
				continue
			}
			return Token{Type: TokenString, Lit: b.String(), Pos: start}
		}
		if backslash && c == '\\' {
			l.advance()
			if l.off >= len(l.src) {
				return l.fail(start, "literal string tidak ditutup")
			}
			b.WriteByte(unescape(l.advance()))
			continue
		}
		b.WriteByte(l.advance())
	}
}

// unescape menerjemahkan escape byte MySQL/PostgreSQL E'...'.
func unescape(c byte) byte {
	switch c {
	case '0':
		return 0
	case 'b':
		return '\b'
	case 'n':
		return '\n'
	case 'r':
		return '\r'
	case 't':
		return '\t'
	case 'Z':
		return 0x1a
	default:
		return c
	}
}

func (l *Lexer) lexQuotedIdent(start Pos, quote byte) Token {
	l.advance() // kutip pembuka
	var b strings.Builder
	for {
		if l.off >= len(l.src) {
			msg := "identifier terkutip tidak ditutup"
			if quote == '`' {
				msg = "identifier kutip balik tidak ditutup"
			}
			return l.fail(start, msg)
		}
		c := l.peek()
		if c == quote {
			l.advance()
			if l.peek() == quote {
				l.advance()
				b.WriteByte(quote)
				continue
			}
			if b.Len() == 0 {
				return l.fail(start, "identifier terkutip kosong")
			}
			return Token{Type: TokenIdent, Lit: b.String(), Pos: start}
		}
		b.WriteByte(l.advance())
	}
}

func (l *Lexer) lexNumber(start Pos) Token {
	if l.dialect == MySQL && l.peek() == '0' && (l.peekAt(1) == 'x' || l.peekAt(1) == 'X') && isHexDigit(l.peekAt(2)) {
		l.advance()
		l.advance()
		for isHexDigit(l.peek()) {
			l.advance()
		}
		return Token{Type: TokenNumber, Lit: l.src[start.Offset:l.off], Pos: start}
	}
	for isDigit(l.peek()) {
		l.advance()
	}
	if l.peek() == '.' && l.peekAt(1) != '.' {
		l.advance()
		for isDigit(l.peek()) {
			l.advance()
		}
	}
	if l.peek() == 'e' || l.peek() == 'E' {
		next := l.peekAt(1)
		if isDigit(next) || ((next == '+' || next == '-') && isDigit(l.peekAt(2))) {
			l.advance()
			if l.peek() == '+' || l.peek() == '-' {
				l.advance()
			}
			for isDigit(l.peek()) {
				l.advance()
			}
		}
	}
	return Token{Type: TokenNumber, Lit: l.src[start.Offset:l.off], Pos: start}
}

func (l *Lexer) lexDollar(start Pos) Token {
	if l.dialect == MySQL {
		// '$' sudah ditangani identifier MySQL; jaga-jaga bila tidak.
		l.advance()
		return l.fail(start, "dolar tidak dikenal")
	}
	if !isDigit(l.peekAt(1)) {
		return l.fail(start, "parameter PostgreSQL harus berbentuk $<angka>")
	}
	l.advance()
	for isDigit(l.peek()) {
		l.advance()
	}
	return Token{Type: TokenParameter, Lit: l.src[start.Offset:l.off], Pos: start}
}

func (l *Lexer) lexPunctOrOperator(start Pos) Token {
	c := l.advance()
	switch c {
	case '(', ')', ',', ';', '.', '[', ']':
		return Token{Type: TokenPunct, Lit: string(c), Pos: start}
	case '<':
		if l.peek() == '=' {
			l.advance()
			return Token{Type: TokenOperator, Lit: "<=", Pos: start}
		}
		if l.peek() == '>' {
			l.advance()
			return Token{Type: TokenOperator, Lit: "<>", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "<", Pos: start}
	case '>':
		if l.peek() == '=' {
			l.advance()
			return Token{Type: TokenOperator, Lit: ">=", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: ">", Pos: start}
	case '!':
		if l.peek() == '=' {
			l.advance()
			return Token{Type: TokenOperator, Lit: "!=", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "!", Pos: start}
	case '|':
		if l.peek() == '|' {
			l.advance()
			return Token{Type: TokenOperator, Lit: "||", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "|", Pos: start}
	case ':':
		if l.peek() == ':' {
			l.advance()
			return Token{Type: TokenOperator, Lit: "::", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: ":", Pos: start}
	case '-':
		if l.peek() == '>' {
			l.advance()
			if l.peek() == '>' {
				l.advance()
				return Token{Type: TokenOperator, Lit: "->>", Pos: start}
			}
			return Token{Type: TokenOperator, Lit: "->", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "-", Pos: start}
	case '#':
		if l.dialect == Postgres && l.peek() == '>' {
			l.advance()
			if l.peek() == '>' {
				l.advance()
				return Token{Type: TokenOperator, Lit: "#>>", Pos: start}
			}
			return Token{Type: TokenOperator, Lit: "#>", Pos: start}
		}
		return Token{Type: TokenOperator, Lit: "#", Pos: start}
	case '=', '+', '*', '/', '%', '&', '^', '~', '@':
		return Token{Type: TokenOperator, Lit: string(c), Pos: start}
	default:
		return l.fail(start, "karakter tidak dikenal: "+string(c))
	}
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isIdentStart(c byte, dialect Dialect) bool {
	if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80 {
		return true
	}
	return dialect == MySQL && c == '$'
}

func isIdentContinue(c byte) bool {
	return isDigit(c) || isIdentStart(c, Postgres) || c == '$'
}

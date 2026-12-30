package sql

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseError kesalahan sintaks dengan posisi di sumber.
type ParseError struct {
	Pos     Pos
	Message string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("syntax error pada baris %d kolom %d: %s", e.Pos.Line, e.Pos.Column, e.Message)
}

// Parse memecah src menjadi daftar pernyataan SQL sesuai dialek.
func Parse(src string, dialect Dialect) ([]Statement, error) {
	toks, err := tokenize(src, dialect)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	var stmts []Statement
	for {
		for p.matchPunct(";") {
		}
		if p.cur().Type == TokenEOF {
			if p.err != nil {
				return nil, p.err
			}
			return stmts, nil
		}
		stmt := p.parseStatement()
		if p.err != nil {
			return nil, p.err
		}
		stmts = append(stmts, stmt)
		if p.cur().Type == TokenEOF {
			return stmts, nil
		}
		if !p.expectPunct(";") {
			return nil, p.err
		}
	}
}

func tokenize(src string, dialect Dialect) ([]Token, error) {
	l := NewLexer(src, dialect)
	var toks []Token
	for {
		tok := l.Next()
		if tok.Type == TokenError {
			return nil, &ParseError{Pos: tok.Pos, Message: tok.Lit}
		}
		toks = append(toks, tok)
		if tok.Type == TokenEOF {
			return toks, nil
		}
	}
}

type parser struct {
	toks []Token
	idx  int
	err  *ParseError
}

func (p *parser) cur() Token {
	if p.idx >= len(p.toks) {
		return Token{Type: TokenEOF}
	}
	return p.toks[p.idx]
}

func (p *parser) peek(n int) Token {
	i := p.idx + n
	if i < 0 || i >= len(p.toks) {
		return Token{Type: TokenEOF}
	}
	return p.toks[i]
}

func (p *parser) advance() Token {
	tok := p.cur()
	if p.idx < len(p.toks) {
		p.idx++
	}
	return tok
}

func (p *parser) fail(format string, args ...any) {
	if p.err == nil {
		p.err = &ParseError{Pos: p.cur().Pos, Message: fmt.Sprintf(format, args...)}
	}
}

func describeToken(t Token) string {
	if t.Type == TokenEOF {
		return "akhir pernyataan"
	}
	if t.Lit != "" {
		return fmt.Sprintf("%s %q", t.Type, t.Lit)
	}
	return t.Type.String()
}

func (p *parser) matchKeyword(kw string) bool {
	if p.cur().IsKeyword(kw) {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectKeyword(kw string) bool {
	if p.matchKeyword(kw) {
		return true
	}
	p.fail("diharapkan kata kunci %s, dapat %s", kw, describeToken(p.cur()))
	return false
}

func (p *parser) matchPunct(s string) bool {
	if p.cur().IsPunct(s) {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectPunct(s string) bool {
	if p.matchPunct(s) {
		return true
	}
	p.fail("diharapkan %q, dapat %s", s, describeToken(p.cur()))
	return false
}

func (p *parser) matchOperator(op string) bool {
	if p.cur().IsOperator(op) {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectIdent() (string, bool) {
	if p.cur().Type == TokenIdent {
		return p.advance().Lit, true
	}
	p.fail("diharapkan identifier, dapat %s", describeToken(p.cur()))
	return "", false
}

func (p *parser) parseStatement() Statement {
	if p.cur().Type != TokenKeyword {
		p.fail("pernyataan SQL harus diawali kata kunci, dapat %s", describeToken(p.cur()))
		return nil
	}
	switch strings.ToUpper(p.cur().Lit) {
	case "SELECT":
		return p.parseSelect()
	case "SHOW":
		return p.parseConfig(true)
	case "SET":
		if p.nextIsWord("TRANSACTION") {
			return p.parseSetTransaction()
		}
		return p.parseConfig(false)
	case "BEGIN":
		return p.parseBegin()
	case "START":
		return p.parseStartTransaction()
	case "COMMIT", "END":
		return p.parseCommit()
	case "ROLLBACK", "ABORT":
		return p.parseRollback()
	case "SAVEPOINT":
		return p.parseSavepoint()
	case "RELEASE":
		return p.parseRelease()
	case "INSERT":
		return p.parseInsert()
	case "UPDATE":
		return p.parseUpdate()
	case "DELETE":
		return p.parseDelete()
	case "COPY":
		return p.parseCopy()
	case "CREATE":
		return p.parseCreate()
	case "DROP":
		return p.parseDrop()
	case "PREPARE":
		return p.parsePrepare()
	case "EXECUTE":
		return p.parseExecute()
	case "DEALLOCATE":
		return p.parseDeallocate()
	default:
		p.fail("pernyataan %s belum didukung", p.cur().Lit)
		return nil
	}
}

func (p *parser) nextIsWord(word string) bool {
	tok := p.peek(1)
	return (tok.Type == TokenKeyword || tok.Type == TokenIdent) && strings.EqualFold(tok.Lit, word)
}

// parseTransactionModes membaca daftar mode transaksi dipisah koma sampai
// token berikutnya bukan mode transaksi lagi.
func (p *parser) parseTransactionModes() TransactionMode {
	var mode TransactionMode
	needMode := false
	for {
		matched := false
		switch {
		case p.matchWord("ISOLATION"):
			if !p.expectWord("LEVEL") {
				return mode
			}
			switch {
			case p.matchWord("READ"):
				switch {
				case p.matchWord("COMMITTED"):
					mode.Isolation = IsolationReadCommitted
				case p.matchWord("UNCOMMITTED"):
					mode.Isolation = IsolationReadCommitted
				default:
					p.fail("diharapkan COMMITTED atau UNCOMMITTED setelah READ")
					return mode
				}
			case p.matchWord("REPEATABLE"):
				if !p.expectWord("READ") {
					return mode
				}
				mode.Isolation = IsolationRepeatableRead
			case p.matchWord("SERIALIZABLE"):
				mode.Isolation = IsolationSerializable
			default:
				p.fail("level isolasi tidak dikenal: %s", describeToken(p.cur()))
				return mode
			}
			mode.IsolationSet = true
			matched = true
		case p.matchWord("READ"):
			switch {
			case p.matchWord("ONLY"):
				mode.ReadOnly = true
				mode.ReadOnlySet = true
			case p.matchWord("WRITE"):
				mode.ReadOnly = false
				mode.ReadOnlySet = true
			default:
				p.fail("diharapkan ONLY atau WRITE setelah READ")
				return mode
			}
			matched = true
		}
		if !matched {
			if needMode {
				p.fail("diharapkan mode transaksi setelah koma, dapat %s", describeToken(p.cur()))
			}
			return mode
		}
		needMode = p.matchPunct(",")
	}
}

func (p *parser) parseBegin() Statement {
	p.expectKeyword("BEGIN")
	if p.matchWord("WORK") || p.matchWord("TRANSACTION") {
	}
	mode := p.parseTransactionModes()
	if p.err != nil {
		return nil
	}
	return &BeginStmt{Mode: mode}
}

func (p *parser) parseStartTransaction() Statement {
	p.expectKeyword("START")
	if !p.expectWord("TRANSACTION") {
		return nil
	}
	mode := p.parseTransactionModes()
	if p.err != nil {
		return nil
	}
	return &BeginStmt{Mode: mode, Start: true}
}

func (p *parser) parseCommit() Statement {
	p.advance()
	if p.matchWord("WORK") || p.matchWord("TRANSACTION") {
	}
	return &CommitStmt{}
}

func (p *parser) parseRollback() Statement {
	p.advance()
	if p.matchWord("WORK") || p.matchWord("TRANSACTION") {
	}
	if p.matchWord("TO") {
		p.matchWord("SAVEPOINT")
		name, ok := p.expectIdent()
		if !ok {
			return nil
		}
		return &RollbackToStmt{Name: name}
	}
	return &RollbackStmt{}
}

func (p *parser) parseSetTransaction() Statement {
	p.expectKeyword("SET")
	if !p.expectWord("TRANSACTION") {
		return nil
	}
	mode := p.parseTransactionModes()
	if p.err != nil {
		return nil
	}
	if !mode.IsolationSet && !mode.ReadOnlySet {
		p.fail("SET TRANSACTION memerlukan mode isolasi atau READ ONLY/WRITE")
		return nil
	}
	return &SetTransactionStmt{Mode: mode}
}

func (p *parser) parseSavepoint() Statement {
	p.expectKeyword("SAVEPOINT")
	name, ok := p.expectIdent()
	if !ok {
		return nil
	}
	return &SavepointStmt{Name: name}
}

func (p *parser) parseRelease() Statement {
	p.expectKeyword("RELEASE")
	p.matchWord("SAVEPOINT")
	name, ok := p.expectIdent()
	if !ok {
		return nil
	}
	return &ReleaseStmt{Name: name}
}

func (p *parser) parseConfig(show bool) Statement {
	if show {
		p.expectKeyword("SHOW")
		name, ok := p.parseConfigName()
		if ok && strings.EqualFold(name, "TIME") && p.matchWord("ZONE") {
			name = "TimeZone"
		}
		if ok {
			return &ConfigStmt{Name: name, Show: true}
		}
		return nil
	}
	p.expectKeyword("SET")
	p.matchKeyword("SESSION")
	name, ok := p.parseConfigName()
	if !ok {
		return nil
	}
	if strings.EqualFold(name, "TIME") && p.matchWord("ZONE") {
		name = "TimeZone"
		if p.matchKeyword("DEFAULT") {
			return &ConfigStmt{Name: name, Default: true}
		}
		value, ok := p.parseConfigWord()
		if !ok {
			return nil
		}
		return &ConfigStmt{Name: name, Value: value, ValueSet: true}
	}
	if !p.matchKeyword("TO") && !p.matchOperator("=") {
		p.fail("SET memerlukan TO atau =")
		return nil
	}
	if p.matchKeyword("DEFAULT") {
		return &ConfigStmt{Name: name, Default: true}
	}
	value, ok := p.parseConfigValue()
	if !ok {
		return nil
	}
	return &ConfigStmt{Name: name, Value: value, ValueSet: true}
}

func (p *parser) parseConfigValue() (string, bool) {
	value, ok := p.parseConfigWord()
	if !ok {
		return "", false
	}
	if p.matchPunct(",") {
		second, ok := p.parseConfigWord()
		if !ok {
			return "", false
		}
		value += ", " + second
	}
	return value, true
}

// parseConfigName membaca nama parameter. Berbeda dari nilainya, nama harus
// identifier: literal string atau angka adalah error sintaks di PostgreSQL.
func (p *parser) parseConfigName() (string, bool) {
	tok := p.cur()
	if (tok.Type == TokenIdent || tok.Type == TokenKeyword) && tok.Lit != "" {
		p.advance()
		return tok.Lit, true
	}
	p.fail("diharapkan nama parameter sesi, dapat %s", describeToken(tok))
	return "", false
}

func (p *parser) parseConfigWord() (string, bool) {
	tok := p.cur()
	if tok.Type == TokenIdent || tok.Type == TokenKeyword || tok.Type == TokenString || tok.Type == TokenNumber {
		p.advance()
		return tok.Lit, true
	}
	p.fail("diharapkan nama atau nilai parameter sesi, dapat %s", describeToken(tok))
	return "", false
}

func (p *parser) parseQualifiedName() QualifiedName {
	first, ok := p.expectIdent()
	if !ok {
		return nil
	}
	name := QualifiedName{first}
	for p.matchPunct(".") {
		part, ok := p.expectIdent()
		if !ok {
			return nil
		}
		name = append(name, part)
	}
	return name
}

func (p *parser) parseOptionalAlias() string {
	if p.matchKeyword("AS") {
		alias, _ := p.expectIdent()
		return alias
	}
	if p.cur().Type == TokenIdent {
		return p.advance().Lit
	}
	return ""
}

func (p *parser) parseSelect() *SelectStmt {
	p.expectKeyword("SELECT")
	stmt := &SelectStmt{}
	if p.matchKeyword("DISTINCT") {
		stmt.Distinct = true
	} else {
		p.matchKeyword("ALL")
	}
	stmt.Items = p.parseSelectItems()
	if p.err != nil {
		return stmt
	}
	if p.matchKeyword("FROM") {
		stmt.From = p.parseFromList()
		if p.err != nil {
			return stmt
		}
	}
	if p.matchKeyword("WHERE") {
		stmt.Where = p.parseExpr()
		if p.err != nil {
			return stmt
		}
	}
	if p.matchKeyword("GROUP") {
		if !p.expectKeyword("BY") {
			return stmt
		}
		stmt.GroupBy = p.parseExprList()
		if p.err != nil {
			return stmt
		}
	}
	if p.matchKeyword("HAVING") {
		stmt.Having = p.parseExpr()
		if p.err != nil {
			return stmt
		}
	}
	if p.matchKeyword("ORDER") {
		if !p.expectKeyword("BY") {
			return stmt
		}
		for {
			expr := p.parseExpr()
			if p.err != nil {
				return stmt
			}
			desc := false
			if p.matchKeyword("DESC") {
				desc = true
			} else {
				p.matchKeyword("ASC")
			}
			stmt.OrderBy = append(stmt.OrderBy, OrderBy{Expr: expr, Desc: desc})
			if !p.matchPunct(",") {
				break
			}
		}
	}
	if p.matchKeyword("LIMIT") {
		if !p.matchKeyword("ALL") {
			stmt.Limit = p.parseExpr()
			if p.err != nil {
				return stmt
			}
		}
	}
	if p.matchKeyword("OFFSET") {
		stmt.Offset = p.parseExpr()
		if p.err != nil {
			return stmt
		}
	}
	if p.matchKeyword("FOR") {
		lock := &LockClause{}
		switch {
		case p.matchKeyword("UPDATE"):
			lock.Strength = "UPDATE"
		case p.matchKeyword("SHARE"):
			lock.Strength = "SHARE"
		default:
			p.fail("FOR hanya mendukung UPDATE atau SHARE, dapat %s", describeToken(p.cur()))
			return stmt
		}
		if p.matchKeyword("NOWAIT") {
			lock.Nowait = true
		} else if p.matchKeyword("SKIP") {
			if !p.expectKeyword("LOCKED") {
				return stmt
			}
			lock.SkipLocked = true
		}
		stmt.Lock = lock
	}
	return stmt
}

func (p *parser) parseSelectItems() []SelectItem {
	var items []SelectItem
	for {
		if p.err != nil {
			return items
		}
		var expr Expr
		if p.cur().IsOperator("*") {
			p.advance()
			expr = &Star{}
		} else {
			expr = p.parseExpr()
			if p.err != nil {
				return items
			}
		}
		item := SelectItem{Expr: expr}
		if p.cur().IsKeyword("AS") {
			p.advance()
			alias, ok := p.expectIdent()
			if !ok {
				return items
			}
			item.Alias = alias
		} else if p.cur().Type == TokenIdent {
			item.Alias = p.advance().Lit
		}
		items = append(items, item)
		if !p.matchPunct(",") {
			return items
		}
	}
}

func (p *parser) parseFromList() []FromClause {
	var from []FromClause
	for {
		if p.err != nil {
			return from
		}
		base := p.parseTableRef()
		if p.err != nil {
			return from
		}
		clause := FromClause{Base: base}
		for {
			joinType := p.parseJoinType()
			if p.err != nil {
				return from
			}
			if joinType == "" {
				break
			}
			table := p.parseTableRef()
			if p.err != nil {
				return from
			}
			join := JoinClause{Type: joinType, Table: table}
			if p.matchKeyword("ON") {
				join.On = p.parseExpr()
				if p.err != nil {
					return from
				}
			} else if p.matchKeyword("USING") {
				if !p.expectPunct("(") {
					return from
				}
				for {
					col, ok := p.expectIdent()
					if !ok {
						return from
					}
					join.Using = append(join.Using, col)
					if !p.matchPunct(",") {
						break
					}
				}
				if !p.expectPunct(")") {
					return from
				}
			} else if joinType != "CROSS" {
				p.fail("%s JOIN memerlukan ON atau USING", joinType)
				return from
			}
			clause.Joins = append(clause.Joins, join)
		}
		from = append(from, clause)
		if !p.matchPunct(",") {
			return from
		}
	}
}

func (p *parser) parseTableRef() TableRef {
	name := p.parseQualifiedName()
	if p.err != nil {
		return TableRef{}
	}
	return TableRef{Name: name, Alias: p.parseOptionalAlias()}
}

func (p *parser) parseJoinType() string {
	switch {
	case p.matchKeyword("JOIN"):
		return "INNER"
	case p.matchKeyword("INNER"):
		if p.expectKeyword("JOIN") {
			return "INNER"
		}
		return ""
	case p.matchKeyword("LEFT"):
		p.matchKeyword("OUTER")
		if p.expectKeyword("JOIN") {
			return "LEFT"
		}
		return ""
	case p.matchKeyword("RIGHT"):
		p.matchKeyword("OUTER")
		if p.expectKeyword("JOIN") {
			return "RIGHT"
		}
		return ""
	case p.matchKeyword("FULL"):
		p.matchKeyword("OUTER")
		if p.expectKeyword("JOIN") {
			return "FULL"
		}
		return ""
	case p.matchKeyword("CROSS"):
		if p.expectKeyword("JOIN") {
			return "CROSS"
		}
		return ""
	default:
		return ""
	}
}

func (p *parser) parseInsert() *InsertStmt {
	p.expectKeyword("INSERT")
	p.expectKeyword("INTO")
	stmt := &InsertStmt{Table: p.parseQualifiedName()}
	if p.err != nil {
		return stmt
	}
	if p.matchPunct("(") {
		for {
			col, ok := p.expectIdent()
			if !ok {
				return stmt
			}
			stmt.Columns = append(stmt.Columns, col)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.expectPunct(")") {
			return stmt
		}
	}
	if !p.expectKeyword("VALUES") {
		return stmt
	}
	for {
		if !p.expectPunct("(") {
			return stmt
		}
		var row []Expr
		if p.cur().IsPunct(")") {
			p.fail("VALUES memerlukan setidaknya satu ekspresi")
			return stmt
		}
		for {
			expr := p.parseExpr()
			if p.err != nil {
				return stmt
			}
			row = append(row, expr)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.expectPunct(")") {
			return stmt
		}
		stmt.Rows = append(stmt.Rows, row)
		if !p.matchPunct(",") {
			break
		}
	}
	stmt.Returning = p.parseOptionalReturning()
	return stmt
}

func (p *parser) parseUpdate() *UpdateStmt {
	p.expectKeyword("UPDATE")
	stmt := &UpdateStmt{Table: p.parseQualifiedName()}
	if p.err != nil {
		return stmt
	}
	stmt.Alias = p.parseOptionalAlias()
	if !p.expectKeyword("SET") {
		return stmt
	}
	for {
		target := p.parseColumnRef()
		if p.err != nil {
			return stmt
		}
		if !p.cur().IsOperator("=") {
			p.fail("diharapkan %q, dapat %s", "=", describeToken(p.cur()))
			return stmt
		}
		p.advance()
		value := p.parseExpr()
		if p.err != nil {
			return stmt
		}
		stmt.Assignments = append(stmt.Assignments, Assignment{Target: target, Value: value})
		if !p.matchPunct(",") {
			break
		}
	}
	if p.matchKeyword("WHERE") {
		stmt.Where = p.parseExpr()
		if p.err != nil {
			return stmt
		}
	}
	stmt.Returning = p.parseOptionalReturning()
	return stmt
}

func (p *parser) parseDelete() *DeleteStmt {
	p.expectKeyword("DELETE")
	p.expectKeyword("FROM")
	stmt := &DeleteStmt{Table: p.parseQualifiedName()}
	if p.err != nil {
		return stmt
	}
	stmt.Alias = p.parseOptionalAlias()
	if p.matchKeyword("WHERE") {
		stmt.Where = p.parseExpr()
		if p.err != nil {
			return stmt
		}
	}
	stmt.Returning = p.parseOptionalReturning()
	return stmt
}

func (p *parser) parseCopy() *CopyStmt {
	p.expectKeyword("COPY")
	stmt := &CopyStmt{}
	if p.matchPunct("(") {
		stmt.Query = p.parseSelect()
		if p.err != nil {
			return stmt
		}
		if !p.expectPunct(")") {
			return stmt
		}
	} else {
		stmt.Table = p.parseQualifiedName()
		if p.err != nil {
			return stmt
		}
		if p.matchPunct("(") {
			for {
				col, ok := p.expectIdent()
				if !ok {
					return stmt
				}
				stmt.Columns = append(stmt.Columns, col)
				if !p.matchPunct(",") {
					break
				}
			}
			if !p.expectPunct(")") {
				return stmt
			}
		}
	}
	if p.matchKeyword("FROM") {
		if stmt.Query != nil {
			p.fail("COPY query hanya mendukung TO STDOUT")
			return stmt
		}
		if !p.matchWord("STDIN") {
			p.fail("diharapkan STDIN, dapat %s", describeToken(p.cur()))
			return stmt
		}
		stmt.Direction = CopyIn
	} else if p.matchWord("TO") {
		if !p.matchWord("STDOUT") {
			p.fail("diharapkan STDOUT, dapat %s", describeToken(p.cur()))
			return stmt
		}
		stmt.Direction = CopyOut
	} else {
		p.fail("diharapkan FROM atau TO, dapat %s", describeToken(p.cur()))
		return stmt
	}
	if p.matchKeyword("WITH") {
		if p.cur().Type == TokenEOF || p.cur().IsPunct(";") {
			p.fail("opsi COPY diharapkan setelah WITH")
			return stmt
		}
		if p.cur().IsPunct("(") {
			p.parseCopyOptionsParen(stmt)
		} else {
			p.parseCopyLegacyOptions(stmt)
		}
	} else if p.cur().IsPunct("(") {
		p.parseCopyOptionsParen(stmt)
	} else if p.cur().Type != TokenEOF && !p.cur().IsPunct(";") {
		p.parseCopyLegacyOptions(stmt)
	}
	if p.err != nil {
		return stmt
	}
	p.finalizeCopyOptions(stmt)
	return stmt
}

func (p *parser) parseCopyOptionsParen(stmt *CopyStmt) {
	if !p.expectPunct("(") {
		return
	}
	for {
		tok := p.cur()
		if tok.Type != TokenIdent && tok.Type != TokenKeyword {
			p.fail("opsi COPY harus berupa nama, dapat %s", describeToken(tok))
			return
		}
		p.advance()
		name := strings.ToUpper(tok.Lit)
		switch name {
		case "FORMAT":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Format = strings.ToLower(val)
			stmt.opts.format = true
		case "HEADER":
			stmt.opts.header = true
			if p.cur().IsPunct(",") || p.cur().IsPunct(")") {
				stmt.Header = true
			} else {
				val, ok := p.parseCopyOptionValue()
				if !ok {
					return
				}
				b, err := ParseBool(val)
				if err != nil {
					p.fail("nilai HEADER tidak valid: %s", val)
					return
				}
				stmt.Header = b
			}
		case "DELIMITER":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Delimiter = val
			stmt.opts.delimiter = true
		case "NULL":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Null = val
			stmt.opts.null = true
		case "QUOTE":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Quote = val
			stmt.opts.quote = true
		case "ESCAPE":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Escape = val
			stmt.opts.escape = true
		case "ENCODING":
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Encoding = val
			stmt.opts.encoding = true
		default:
			p.fail("opsi COPY tidak dikenal: %s", tok.Lit)
			return
		}
		if p.matchPunct(",") {
			continue
		}
		break
	}
	if p.err != nil {
		return
	}
	p.expectPunct(")")
}

func (p *parser) parseCopyLegacyOptions(stmt *CopyStmt) {
	for {
		tok := p.cur()
		if tok.Type == TokenEOF || tok.IsPunct(";") {
			return
		}
		if tok.Type != TokenIdent && tok.Type != TokenKeyword {
			p.fail("opsi COPY tidak valid: %s", describeToken(tok))
			return
		}
		p.advance()
		switch strings.ToUpper(tok.Lit) {
		case "BINARY":
			stmt.Format = "binary"
			stmt.opts.format = true
		case "CSV":
			stmt.Format = "csv"
			stmt.opts.format = true
		case "TEXT":
			stmt.Format = "text"
			stmt.opts.format = true
		case "HEADER":
			stmt.Header = true
			stmt.opts.header = true
		case "DELIMITER":
			p.matchKeyword("AS")
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Delimiter = val
			stmt.opts.delimiter = true
		case "NULL":
			p.matchKeyword("AS")
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Null = val
			stmt.opts.null = true
		case "QUOTE":
			p.matchKeyword("AS")
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Quote = val
			stmt.opts.quote = true
		case "ESCAPE":
			p.matchKeyword("AS")
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Escape = val
			stmt.opts.escape = true
		case "ENCODING":
			p.matchKeyword("AS")
			val, ok := p.parseCopyOptionValue()
			if !ok {
				return
			}
			stmt.Encoding = val
			stmt.opts.encoding = true
		default:
			p.fail("opsi COPY tidak dikenal: %s", tok.Lit)
			return
		}
	}
}

func (p *parser) parseCopyOptionValue() (string, bool) {
	tok := p.cur()
	switch tok.Type {
	case TokenString, TokenIdent, TokenKeyword, TokenNumber:
		p.advance()
		return tok.Lit, true
	default:
		p.fail("nilai opsi COPY tidak valid: %s", describeToken(tok))
		return "", false
	}
}

func (p *parser) finalizeCopyOptions(stmt *CopyStmt) {
	format := strings.ToLower(stmt.Format)
	if format == "" {
		format = "text"
	}
	stmt.Format = format
	switch format {
	case "text":
		if !stmt.opts.delimiter {
			stmt.Delimiter = "\t"
		}
		if !stmt.opts.null {
			stmt.Null = `\N`
		}
		if !stmt.opts.encoding {
			stmt.Encoding = "UTF8"
		}
	case "csv":
		if !stmt.opts.delimiter {
			stmt.Delimiter = ","
		}
		if !stmt.opts.null {
			stmt.Null = ""
		}
		if !stmt.opts.quote {
			stmt.Quote = `"`
		}
		if !stmt.opts.escape {
			stmt.Escape = stmt.Quote
		}
		if !stmt.opts.encoding {
			stmt.Encoding = "UTF8"
		}
	case "binary":
		if !stmt.opts.encoding {
			stmt.Encoding = "UTF8"
		}
	}
}

func (p *parser) parseOptionalReturning() []SelectItem {
	if !p.matchKeyword("RETURNING") {
		return nil
	}
	return p.parseSelectItems()
}

func (p *parser) parseCreate() Statement {
	p.expectKeyword("CREATE")
	switch {
	case p.matchKeyword("TABLE"):
		return p.parseCreateTable()
	case p.cur().IsKeyword("UNIQUE"), p.cur().IsKeyword("INDEX"):
		return p.parseCreateIndex()
	default:
		p.fail("CREATE hanya mendukung TABLE atau INDEX, dapat %s", describeToken(p.cur()))
		return nil
	}
}

func (p *parser) parseCreateTable() *CreateTableStmt {
	stmt := &CreateTableStmt{}
	if p.matchKeyword("IF") {
		p.expectKeyword("NOT")
		p.expectKeyword("EXISTS")
		stmt.IfNotExists = true
	}
	stmt.Name = p.parseQualifiedName()
	if p.err != nil {
		return stmt
	}
	if !p.expectPunct("(") {
		return stmt
	}
	for {
		if p.isTableConstraintStart() {
			constraint := p.parseTableConstraint()
			if p.err != nil {
				return stmt
			}
			stmt.Constraints = append(stmt.Constraints, constraint)
		} else {
			col := p.parseColumnDef()
			if p.err != nil {
				return stmt
			}
			stmt.Columns = append(stmt.Columns, col)
		}
		if !p.matchPunct(",") {
			break
		}
	}
	p.expectPunct(")")
	return stmt
}

func (p *parser) parseCreateIndex() *CreateIndexStmt {
	stmt := &CreateIndexStmt{}
	if p.matchKeyword("UNIQUE") {
		stmt.Unique = true
	}
	if !p.expectKeyword("INDEX") {
		return stmt
	}
	if p.matchKeyword("IF") {
		if !p.expectKeyword("NOT") {
			return stmt
		}
		if !p.expectKeyword("EXISTS") {
			return stmt
		}
		stmt.IfNotExists = true
	}
	stmt.Name = p.parseQualifiedName()
	if p.err != nil {
		return stmt
	}
	if !p.expectKeyword("ON") {
		return stmt
	}
	stmt.Table = p.parseQualifiedName()
	if p.err != nil {
		return stmt
	}
	if !p.expectPunct("(") {
		return stmt
	}
	for {
		col, ok := p.expectIdent()
		if !ok {
			return stmt
		}
		stmt.Columns = append(stmt.Columns, col)
		if !p.matchPunct(",") {
			break
		}
	}
	p.expectPunct(")")
	return stmt
}

func (p *parser) isTableConstraintStart() bool {
	tok := p.cur()
	if !tok.IsKeyword("CONSTRAINT") && !tok.IsKeyword("PRIMARY") && !tok.IsKeyword("UNIQUE") &&
		!tok.IsKeyword("CHECK") && !tok.IsKeyword("FOREIGN") {
		return false
	}
	// Kolom yang kebetulan bernama kata kunci di atas tidak didukung tanpa
	// kutip; bentuk constraint selalu diikuti pola khusus.
	return true
}

func (p *parser) parseColumnDef() ColumnDef {
	name, ok := p.expectIdent()
	if !ok {
		return ColumnDef{}
	}
	col := ColumnDef{Name: name, Type: p.parseTypeName()}
	if p.err != nil {
		return col
	}
	for p.cur().Type != TokenEOF && !p.cur().IsPunct(",") && !p.cur().IsPunct(")") {
		constraint, ok := p.parseColumnConstraint()
		if !ok {
			return col
		}
		col.Constraints = append(col.Constraints, constraint)
	}
	return col
}

func (p *parser) parseOptionalConstraintName() string {
	if p.matchKeyword("CONSTRAINT") {
		name, _ := p.expectIdent()
		return name
	}
	return ""
}

func (p *parser) parseColumnConstraint() (ColumnConstraint, bool) {
	c := ColumnConstraint{Name: p.parseOptionalConstraintName()}
	if p.err != nil {
		return c, false
	}
	switch {
	case p.matchKeyword("PRIMARY"):
		if !p.expectKeyword("KEY") {
			return c, false
		}
		c.Kind = "PRIMARY KEY"
	case p.matchKeyword("UNIQUE"):
		c.Kind = "UNIQUE"
	case p.matchKeyword("NOT"):
		if !p.expectKeyword("NULL") {
			return c, false
		}
		c.Kind = "NOT NULL"
	case p.matchKeyword("NULL"):
		c.Kind = "NULL"
	case p.matchKeyword("DEFAULT"):
		c.Kind = "DEFAULT"
		c.Expr = p.parseExpr()
		if p.err != nil {
			return c, false
		}
	case p.matchKeyword("CHECK"):
		if !p.expectPunct("(") {
			return c, false
		}
		c.Kind = "CHECK"
		c.Expr = p.parseExpr()
		if p.err != nil {
			return c, false
		}
		if !p.expectPunct(")") {
			return c, false
		}
	case p.matchKeyword("REFERENCES"):
		c.Kind = "REFERENCES"
		c.Ref = p.parseForeignKeyRef()
		if p.err != nil {
			return c, false
		}
	default:
		p.fail("constraint kolom tidak dikenal: %s", describeToken(p.cur()))
		return c, false
	}
	return c, true
}

func (p *parser) parseForeignKeyRef() *ForeignKeyRef {
	ref := &ForeignKeyRef{Table: p.parseQualifiedName()}
	if p.err != nil {
		return ref
	}
	if p.matchPunct("(") {
		for {
			col, ok := p.expectIdent()
			if !ok {
				return ref
			}
			ref.Columns = append(ref.Columns, col)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.expectPunct(")") {
			return ref
		}
	}
	return ref
}

func (p *parser) parseTableConstraint() TableConstraint {
	c := TableConstraint{Name: p.parseOptionalConstraintName()}
	if p.err != nil {
		return c
	}
	switch {
	case p.matchKeyword("PRIMARY"):
		if !p.expectKeyword("KEY") {
			return c
		}
		c.Kind = "PRIMARY KEY"
		c.Columns = p.parseIdentList()
	case p.matchKeyword("UNIQUE"):
		c.Kind = "UNIQUE"
		c.Columns = p.parseIdentList()
	case p.matchKeyword("CHECK"):
		c.Kind = "CHECK"
		if !p.expectPunct("(") {
			return c
		}
		c.Expr = p.parseExpr()
		if p.err != nil {
			return c
		}
		p.expectPunct(")")
	case p.matchKeyword("FOREIGN"):
		if !p.expectKeyword("KEY") {
			return c
		}
		c.Kind = "FOREIGN KEY"
		c.Columns = p.parseIdentList()
		if p.err != nil {
			return c
		}
		if !p.expectKeyword("REFERENCES") {
			return c
		}
		c.Ref = p.parseForeignKeyRef()
	default:
		p.fail("constraint tabel tidak dikenal: %s", describeToken(p.cur()))
	}
	return c
}

func (p *parser) parseIdentList() []string {
	if !p.expectPunct("(") {
		return nil
	}
	var cols []string
	for {
		col, ok := p.expectIdent()
		if !ok {
			return cols
		}
		cols = append(cols, col)
		if !p.matchPunct(",") {
			break
		}
	}
	if !p.expectPunct(")") {
		return cols
	}
	return cols
}

func (p *parser) parseDrop() Statement {
	p.expectKeyword("DROP")
	switch {
	case p.matchKeyword("TABLE"):
		return p.parseDropTable()
	case p.matchKeyword("INDEX"):
		return p.parseDropIndex()
	default:
		p.fail("DROP hanya mendukung TABLE atau INDEX, dapat %s", describeToken(p.cur()))
		return nil
	}
}

func (p *parser) parseDropTable() *DropTableStmt {
	stmt := &DropTableStmt{}
	if p.matchKeyword("IF") {
		p.expectKeyword("EXISTS")
		stmt.IfExists = true
	}
	for {
		name := p.parseQualifiedName()
		if p.err != nil {
			return stmt
		}
		stmt.Names = append(stmt.Names, name)
		if !p.matchPunct(",") {
			return stmt
		}
	}
}

func (p *parser) parseDropIndex() *DropIndexStmt {
	stmt := &DropIndexStmt{}
	if p.matchKeyword("IF") {
		if !p.expectKeyword("EXISTS") {
			return stmt
		}
		stmt.IfExists = true
	}
	stmt.Name = p.parseQualifiedName()
	if p.err != nil {
		return stmt
	}
	if p.matchKeyword("ON") {
		stmt.Table = p.parseQualifiedName()
	}
	return stmt
}

func (p *parser) parsePrepare() *PrepareStmt {
	p.expectKeyword("PREPARE")
	stmt := &PrepareStmt{}
	name, ok := p.expectIdent()
	if !ok {
		return stmt
	}
	stmt.Name = name
	if p.matchPunct("(") {
		if p.cur().IsPunct(")") {
			p.fail("daftar tipe parameter PREPARE tidak boleh kosong")
			return stmt
		}
		for {
			typ := p.parseTypeName()
			if p.err != nil {
				return stmt
			}
			stmt.ParamTypes = append(stmt.ParamTypes, typ)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.expectPunct(")") {
			return stmt
		}
	}
	if !p.expectKeyword("AS") {
		return stmt
	}
	body := p.parseStatement()
	if p.err != nil {
		return stmt
	}
	switch body.(type) {
	case *SelectStmt, *InsertStmt, *UpdateStmt, *DeleteStmt:
		stmt.Stmt = body
	default:
		p.fail("PREPARE hanya mendukung SELECT, INSERT, UPDATE, atau DELETE")
	}
	return stmt
}

func (p *parser) parseExecute() *ExecuteStmt {
	p.expectKeyword("EXECUTE")
	stmt := &ExecuteStmt{}
	name, ok := p.expectIdent()
	if !ok {
		return stmt
	}
	stmt.Name = name
	if p.matchPunct("(") {
		if p.matchPunct(")") {
			return stmt
		}
		stmt.Args = p.parseExprList()
		if p.err != nil {
			return stmt
		}
		p.expectPunct(")")
	}
	return stmt
}

func (p *parser) parseDeallocate() *DeallocateStmt {
	p.expectKeyword("DEALLOCATE")
	p.matchKeyword("PREPARE")
	if p.matchKeyword("ALL") {
		return &DeallocateStmt{All: true}
	}
	stmt := &DeallocateStmt{}
	name, ok := p.expectIdent()
	if !ok {
		return stmt
	}
	stmt.Name = name
	return stmt
}

func (p *parser) parseExprList() []Expr {
	var list []Expr
	for {
		expr := p.parseExpr()
		if p.err != nil {
			return list
		}
		list = append(list, expr)
		if !p.matchPunct(",") {
			return list
		}
	}
}

func (p *parser) parseExpr() Expr {
	return p.parseOr()
}

func (p *parser) parseOr() Expr {
	left := p.parseAnd()
	if p.err != nil {
		return nil
	}
	for p.matchKeyword("OR") {
		right := p.parseAnd()
		if p.err != nil {
			return nil
		}
		left = &BinaryExpr{Left: left, Op: "OR", Right: right}
	}
	return left
}

func (p *parser) parseAnd() Expr {
	left := p.parseNot()
	if p.err != nil {
		return nil
	}
	for p.matchKeyword("AND") {
		right := p.parseNot()
		if p.err != nil {
			return nil
		}
		left = &BinaryExpr{Left: left, Op: "AND", Right: right}
	}
	return left
}

func (p *parser) parseNot() Expr {
	if p.matchKeyword("NOT") {
		inner := p.parseNot()
		if p.err != nil {
			return nil
		}
		return &UnaryExpr{Op: "NOT", Expr: inner}
	}
	return p.parseComparison()
}

func (p *parser) parseComparison() Expr {
	left := p.parseAdd()
	if p.err != nil {
		return nil
	}
	for {
		if p.matchKeyword("IS") {
			not := p.matchKeyword("NOT")
			what := ""
			for _, kw := range []string{"NULL", "TRUE", "FALSE", "UNKNOWN"} {
				if p.matchKeyword(kw) {
					what = kw
					break
				}
			}
			if what == "" {
				p.fail("IS memerlukan NULL/TRUE/FALSE/UNKNOWN, dapat %s", describeToken(p.cur()))
				return nil
			}
			left = &IsExpr{Expr: left, Not: not, What: what}
			continue
		}
		not := false
		if p.cur().IsKeyword("NOT") && (p.peek(1).IsKeyword("IN") || p.peek(1).IsKeyword("BETWEEN") ||
			p.peek(1).IsKeyword("LIKE") || p.peek(1).IsKeyword("ILIKE")) {
			p.advance()
			not = true
		}
		if p.matchKeyword("IN") {
			if !p.expectPunct("(") {
				return nil
			}
			list := p.parseExprList()
			if p.err != nil {
				return nil
			}
			if !p.expectPunct(")") {
				return nil
			}
			left = &InExpr{Expr: left, List: list, Not: not}
			continue
		}
		if p.matchKeyword("BETWEEN") {
			low := p.parseAdd()
			if p.err != nil {
				return nil
			}
			if !p.expectKeyword("AND") {
				return nil
			}
			high := p.parseAdd()
			if p.err != nil {
				return nil
			}
			left = &BetweenExpr{Expr: left, Low: low, High: high, Not: not}
			continue
		}
		if p.cur().IsKeyword("LIKE") || p.cur().IsKeyword("ILIKE") {
			ilike := p.cur().IsKeyword("ILIKE")
			p.advance()
			pattern := p.parseAdd()
			if p.err != nil {
				return nil
			}
			left = &LikeExpr{Expr: left, Pattern: pattern, Not: not, ILike: ilike}
			continue
		}
		if p.cur().Type == TokenOperator && isComparisonOp(p.cur().Lit) {
			op := p.advance().Lit
			right := p.parseAdd()
			if p.err != nil {
				return nil
			}
			left = &BinaryExpr{Left: left, Op: op, Right: right}
			continue
		}
		return left
	}
}

func isComparisonOp(op string) bool {
	switch op {
	case "=", "<>", "!=", "<", "<=", ">", ">=":
		return true
	default:
		return false
	}
}

func (p *parser) parseAdd() Expr {
	left := p.parseMul()
	if p.err != nil {
		return nil
	}
	for p.cur().Type == TokenOperator && (p.cur().Lit == "+" || p.cur().Lit == "-" || p.cur().Lit == "||") {
		op := p.advance().Lit
		right := p.parseMul()
		if p.err != nil {
			return nil
		}
		left = &BinaryExpr{Left: left, Op: op, Right: right}
	}
	return left
}

func (p *parser) parseMul() Expr {
	left := p.parseUnary()
	if p.err != nil {
		return nil
	}
	for p.cur().Type == TokenOperator && (p.cur().Lit == "*" || p.cur().Lit == "/" || p.cur().Lit == "%") {
		op := p.advance().Lit
		right := p.parseUnary()
		if p.err != nil {
			return nil
		}
		left = &BinaryExpr{Left: left, Op: op, Right: right}
	}
	return left
}

func (p *parser) parseUnary() Expr {
	if p.cur().Type == TokenOperator && (p.cur().Lit == "-" || p.cur().Lit == "+" || p.cur().Lit == "~") {
		op := p.advance().Lit
		inner := p.parseUnary()
		if p.err != nil {
			return nil
		}
		return &UnaryExpr{Op: op, Expr: inner}
	}
	return p.parsePostfix()
}

func (p *parser) parsePostfix() Expr {
	expr := p.parsePrimary()
	if p.err != nil {
		return nil
	}
	for p.cur().IsOperator("::") {
		p.advance()
		typ := p.parseTypeName()
		if p.err != nil {
			return nil
		}
		expr = &CastExpr{Expr: expr, Type: typ}
	}
	return expr
}

func (p *parser) parsePrimary() Expr {
	tok := p.cur()
	switch tok.Type {
	case TokenNumber:
		p.advance()
		return &Literal{Kind: LiteralNumber, Value: tok.Lit}
	case TokenString:
		p.advance()
		return &Literal{Kind: LiteralString, Value: tok.Lit}
	case TokenParameter:
		p.advance()
		return &Literal{Kind: LiteralParameter, Value: tok.Lit}
	case TokenIdent:
		name := p.advance().Lit
		if strings.EqualFold(name, "current_user") && !p.cur().IsPunct("(") {
			return &FuncCall{Name: "current_user"}
		}
		if p.cur().IsPunct("(") {
			return p.parseFuncCall(name)
		}
		parts := []string{name}
		for p.matchPunct(".") {
			part, ok := p.expectIdent()
			if !ok {
				return nil
			}
			parts = append(parts, part)
		}
		return &ColumnRef{Parts: parts}
	case TokenPunct:
		if p.matchPunct("(") {
			expr := p.parseExpr()
			if p.err != nil {
				return nil
			}
			if !p.expectPunct(")") {
				return nil
			}
			return expr
		}
	case TokenKeyword:
		switch strings.ToUpper(tok.Lit) {
		case "CURRENT":
			p.advance()
			if !p.matchWord("USER") {
				p.fail("CURRENT hanya didukung sebagai CURRENT_USER")
				return nil
			}
			return &FuncCall{Name: "current_user"}
		case "NULL":
			p.advance()
			return &Literal{Kind: LiteralNull, Value: "NULL"}
		case "TRUE", "FALSE":
			p.advance()
			return &Literal{Kind: LiteralBool, Value: strings.ToLower(tok.Lit)}
		case "DEFAULT":
			p.advance()
			return &Literal{Kind: LiteralDefault, Value: "DEFAULT"}
		case "CAST":
			p.advance()
			if !p.expectPunct("(") {
				return nil
			}
			expr := p.parseExpr()
			if p.err != nil {
				return nil
			}
			if !p.expectKeyword("AS") {
				return nil
			}
			typ := p.parseTypeName()
			if p.err != nil {
				return nil
			}
			if !p.expectPunct(")") {
				return nil
			}
			return &CastExpr{Expr: expr, Type: typ}
		}
	}
	p.fail("ekspresi tidak diharapkan: %s", describeToken(tok))
	return nil
}

func (p *parser) parseFuncCall(name string) Expr {
	p.expectPunct("(")
	call := &FuncCall{Name: name}
	if p.matchPunct(")") {
		return call
	}
	if p.cur().IsOperator("*") {
		p.advance()
		call.Star = true
		if !p.expectPunct(")") {
			return nil
		}
		return call
	}
	call.Args = p.parseExprList()
	if p.err != nil {
		return nil
	}
	if !p.expectPunct(")") {
		return nil
	}
	return call
}

func (p *parser) parseColumnRef() *ColumnRef {
	first, ok := p.expectIdent()
	if !ok {
		return nil
	}
	ref := &ColumnRef{Parts: []string{first}}
	for p.matchPunct(".") {
		part, ok := p.expectIdent()
		if !ok {
			return nil
		}
		ref.Parts = append(ref.Parts, part)
	}
	return ref
}

// matchWord mencocokkan kata tanpa memandang apakah lexer mengelompokkannya
// sebagai kata kunci atau identifier (mis. VARYING/ZONE yang non-reserved).
func (p *parser) matchWord(word string) bool {
	tok := p.cur()
	if (tok.Type == TokenKeyword || tok.Type == TokenIdent) && strings.EqualFold(tok.Lit, word) {
		p.advance()
		return true
	}
	return false
}

func (p *parser) expectWord(word string) bool {
	if p.matchWord(word) {
		return true
	}
	p.fail("diharapkan %s, dapat %s", word, describeToken(p.cur()))
	return false
}

func (p *parser) parseTypeName() TypeName {
	tok := p.cur()
	if tok.Type != TokenIdent && tok.Type != TokenKeyword {
		p.fail("diharapkan nama tipe, dapat %s", describeToken(tok))
		return TypeName{}
	}
	p.advance()
	name := strings.ToUpper(tok.Lit)
	switch name {
	case "DOUBLE":
		if p.matchWord("PRECISION") {
			name = "DOUBLE PRECISION"
		}
	case "CHARACTER":
		if p.matchWord("VARYING") {
			name = "CHARACTER VARYING"
		}
	case "TIMESTAMP", "TIME":
		if p.matchWord("WITH") {
			if p.expectWord("TIME") && p.expectWord("ZONE") {
				name += " WITH TIME ZONE"
			}
		} else if p.matchWord("WITHOUT") {
			if p.expectWord("TIME") && p.expectWord("ZONE") {
				name += " WITHOUT TIME ZONE"
			}
		}
	}
	typ := TypeName{Name: name}
	if p.matchPunct("(") {
		for {
			if p.cur().Type != TokenNumber {
				p.fail("argumen tipe harus angka, dapat %s", describeToken(p.cur()))
				return TypeName{}
			}
			n, err := strconv.Atoi(p.advance().Lit)
			if err != nil {
				p.fail("argumen tipe tidak valid: %v", err)
				return TypeName{}
			}
			typ.Args = append(typ.Args, n)
			if !p.matchPunct(",") {
				break
			}
		}
		if !p.expectPunct(")") {
			return TypeName{}
		}
	}
	return typ
}

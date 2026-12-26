package sql

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Olyssara/IcoriaDB/internal/errs"
)

// evalCtx konteks evaluasi ekspresi. agg != nil berarti ekspresi sedang
// dievaluasi dalam konteks grup agregasi; aliases dipakai ORDER BY untuk
// merujuk nama kolom hasil proyeksi.
type evalCtx struct {
	params  []Value
	aliases map[string]Value
	agg     *aggScope
	runtime *sessionRuntime
}

// aggScope kumpulan baris satu grup agregasi.
type aggScope struct {
	rows []*rowEnv
}

var aggregateNames = map[string]struct{}{
	"count": {}, "sum": {}, "avg": {}, "min": {}, "max": {},
}

func isAggregateCall(f *FuncCall) bool {
	if f == nil {
		return false
	}
	_, ok := aggregateNames[strings.ToLower(f.Name)]
	return ok
}

// containsAggregate melaporkan apakah ekspresi memuat pemanggilan fungsi
// agregat. Ekspresi tidak memiliki subquery sehingga penelusuran rekursif
// cukup.
func containsAggregate(e Expr) bool {
	switch v := e.(type) {
	case nil:
		return false
	case *FuncCall:
		if isAggregateCall(v) {
			return true
		}
		for _, a := range v.Args {
			if containsAggregate(a) {
				return true
			}
		}
	case *UnaryExpr:
		return containsAggregate(v.Expr)
	case *BinaryExpr:
		return containsAggregate(v.Left) || containsAggregate(v.Right)
	case *IsExpr:
		return containsAggregate(v.Expr)
	case *BetweenExpr:
		return containsAggregate(v.Expr) || containsAggregate(v.Low) || containsAggregate(v.High)
	case *InExpr:
		if containsAggregate(v.Expr) {
			return true
		}
		for _, item := range v.List {
			if containsAggregate(item) {
				return true
			}
		}
	case *LikeExpr:
		return containsAggregate(v.Expr) || containsAggregate(v.Pattern)
	case *CastExpr:
		return containsAggregate(v.Expr)
	}
	return false
}

// evalExpr mengevaluasi satu ekspresi terhadap baris env dan konteks ec.
func evalExpr(e Expr, env *rowEnv, ec *evalCtx) (Value, error) {
	if ec == nil {
		ec = &evalCtx{}
	}
	switch v := e.(type) {
	case nil:
		return Value{}, errs.New("IC3001", "ekspresi nil", nil)
	case *Literal:
		return evalLiteral(v, ec)
	case *ColumnRef:
		return evalColumnRef(v, env, ec)
	case *UnaryExpr:
		return evalUnary(v, env, ec)
	case *BinaryExpr:
		return evalBinary(v, env, ec)
	case *IsExpr:
		return evalIs(v, env, ec)
	case *BetweenExpr:
		return evalBetween(v, env, ec)
	case *InExpr:
		return evalIn(v, env, ec)
	case *LikeExpr:
		return evalLike(v, env, ec)
	case *FuncCall:
		if isAggregateCall(v) {
			if ec.agg == nil {
				return Value{}, errs.New("IC3001", "fungsi agregat di luar konteks grup", nil)
			}
			return evalAggregate(v, env, ec)
		}
		return evalScalarFunc(v, env, ec)
	case *CastExpr:
		val, err := evalExpr(v.Expr, env, ec)
		if err != nil {
			return Value{}, err
		}
		ct, err := ParseTypeName(v.Type)
		if err != nil {
			return Value{}, err
		}
		return CastValue(val, ct)
	default:
		return Value{}, errs.New("IC3012", "jenis ekspresi belum didukung evaluator", nil)
	}
}

func evalLiteral(lit *Literal, ec *evalCtx) (Value, error) {
	switch lit.Kind {
	case LiteralNull:
		return NullValue(), nil
	case LiteralBool:
		b, err := ParseBool(lit.Value)
		if err != nil {
			return Value{}, err
		}
		return NewBoolValue(b), nil
	case LiteralString:
		return NewTextValue(lit.Value), nil
	case LiteralNumber:
		return parseNumberLiteral(lit.Value)
	case LiteralParameter:
		return resolveParam(lit.Value, ec.params)
	case LiteralDefault:
		return Value{}, errs.New("IC3012", "DEFAULT hanya sah pada definisi/klausa DML", nil)
	default:
		return Value{}, errs.New("IC3001", "jenis literal tidak dikenal", nil)
	}
}

func parseNumberLiteral(src string) (Value, error) {
	// Bilangan bulat tanpa titik/eksponen diperlakukan sebagai INT bila
	// muat; selebihnya NUMERIC agar presisi tetap eksak.
	if !strings.ContainsAny(src, ".eE") {
		if n, err := strconv.ParseInt(src, 10, 64); err == nil {
			return NewIntValue(n), nil
		}
	}
	d, err := ParseDecimal(src)
	if err != nil {
		return Value{}, err
	}
	return NewNumericValue(d), nil
}

func resolveParam(lit string, params []Value) (Value, error) {
	if strings.HasPrefix(lit, "$") {
		n, err := strconv.Atoi(lit[1:])
		if err != nil || n < 1 {
			return Value{}, errs.New("IC3001", "parameter tidak valid: "+lit, nil)
		}
		if n > len(params) {
			return Value{}, errs.New("IC3010", "parameter "+lit+" tidak disediakan", nil)
		}
		return params[n-1].Clone(), nil
	}
	if lit == "?" {
		if len(params) != 1 {
			return Value{}, errs.New("IC3012", "parameter posisional ? memerlukan prepared statement", nil)
		}
		return params[0].Clone(), nil
	}
	return Value{}, errs.New("IC3001", "parameter tidak dikenal: "+lit, nil)
}

func evalColumnRef(ref *ColumnRef, env *rowEnv, ec *evalCtx) (Value, error) {
	if env == nil {
		return Value{}, errs.New("IC3003", "referensi kolom tanpa FROM: "+strings.Join(ref.Parts, "."), nil)
	}
	if len(ref.Parts) == 1 && ec.aliases != nil {
		if v, ok := ec.aliases[ref.Parts[0]]; ok {
			return v.Clone(), nil
		}
	}
	idx, err := env.resolveColumn(ref.Parts)
	if err != nil {
		return Value{}, err
	}
	return env.vals[idx].Clone(), nil
}

func evalUnary(u *UnaryExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	v, err := evalExpr(u.Expr, env, ec)
	if err != nil {
		return Value{}, err
	}
	switch strings.ToUpper(u.Op) {
	case "NOT":
		return not3(v)
	case "+":
		if v.IsNull() {
			return NullValue(), nil
		}
		if v.Kind != ValueInt && v.Kind != ValueNumeric {
			return Value{}, errs.New("IC3010", "operator + memerlukan nilai numerik", nil)
		}
		return v, nil
	case "-":
		if v.IsNull() {
			return NullValue(), nil
		}
		switch v.Kind {
		case ValueInt:
			if v.Int == math.MinInt64 {
				return Value{}, errs.New("IC3011", "negasi INT di luar rentang", nil)
			}
			return NewIntValue(-v.Int), nil
		case ValueNumeric:
			if v.Num == nil {
				return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
			}
			return NewNumericValue(v.Num.Neg()), nil
		default:
			return Value{}, errs.New("IC3010", "operator - memerlukan nilai numerik", nil)
		}
	default:
		return Value{}, errs.New("IC3001", "operator unary tidak dikenal: "+u.Op, nil)
	}
}

func evalBinary(b *BinaryExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	op := strings.ToUpper(b.Op)
	switch op {
	case "AND":
		left, err := evalExpr(b.Left, env, ec)
		if err != nil {
			return Value{}, err
		}
		lb, err := requireBool3(left, "AND")
		if err != nil {
			return Value{}, err
		}
		if lb.Kind == ValueBool && !lb.Bool {
			return NewBoolValue(false), nil
		}
		right, err := evalExpr(b.Right, env, ec)
		if err != nil {
			return Value{}, err
		}
		rb, err := requireBool3(right, "AND")
		if err != nil {
			return Value{}, err
		}
		return and3(lb, rb), nil
	case "OR":
		left, err := evalExpr(b.Left, env, ec)
		if err != nil {
			return Value{}, err
		}
		lb, err := requireBool3(left, "OR")
		if err != nil {
			return Value{}, err
		}
		if lb.Kind == ValueBool && lb.Bool {
			return NewBoolValue(true), nil
		}
		right, err := evalExpr(b.Right, env, ec)
		if err != nil {
			return Value{}, err
		}
		rb, err := requireBool3(right, "OR")
		if err != nil {
			return Value{}, err
		}
		return or3(lb, rb), nil
	}
	left, err := evalExpr(b.Left, env, ec)
	if err != nil {
		return Value{}, err
	}
	right, err := evalExpr(b.Right, env, ec)
	if err != nil {
		return Value{}, err
	}
	switch op {
	case "=", "<>", "!=", "<", "<=", ">", ">=":
		return compareOp(op, left, right)
	case "+", "-", "*", "/", "%":
		return arithmeticOp(op, left, right)
	case "||":
		if left.IsNull() || right.IsNull() {
			return NullValue(), nil
		}
		if left.Kind != ValueText || right.Kind != ValueText {
			return Value{}, errs.New("IC3010", "operator || memerlukan TEXT", nil)
		}
		return NewTextValue(left.Text + right.Text), nil
	default:
		return Value{}, errs.New("IC3001", "operator biner tidak dikenal: "+b.Op, nil)
	}
}

func requireBool3(v Value, op string) (Value, error) {
	if v.IsNull() || v.Kind == ValueBool {
		return v, nil
	}
	return Value{}, errs.New("IC3010", "operator "+op+" memerlukan BOOLEAN", nil)
}

func not3(v Value) (Value, error) {
	v, err := requireBool3(v, "NOT")
	if err != nil {
		return Value{}, err
	}
	if v.IsNull() {
		return NullValue(), nil
	}
	return NewBoolValue(!v.Bool), nil
}

func and3(a, b Value) Value {
	if a.IsNull() && b.IsNull() {
		return NullValue()
	}
	if a.IsNull() {
		if b.Bool {
			return NullValue()
		}
		return NewBoolValue(false)
	}
	if a.Bool {
		if b.IsNull() {
			return NullValue()
		}
		return NewBoolValue(b.Bool)
	}
	return NewBoolValue(false)
}

func or3(a, b Value) Value {
	if a.IsNull() && b.IsNull() {
		return NullValue()
	}
	if a.IsNull() {
		if b.Bool {
			return NewBoolValue(true)
		}
		return NullValue()
	}
	if a.Bool {
		return NewBoolValue(true)
	}
	if b.IsNull() {
		return NullValue()
	}
	return NewBoolValue(b.Bool)
}

// promoteNumeric menyelaraskan INT dan NUMERIC ke representasi bersama.
func promoteNumeric(a, b Value) (Value, Value, error) {
	if a.IsNull() || b.IsNull() {
		return a, b, nil
	}
	valid := func(v Value) bool { return v.Kind == ValueInt || v.Kind == ValueNumeric }
	if !valid(a) || !valid(b) {
		return Value{}, Value{}, errs.New("IC3010", "operasi memerlukan nilai numerik", nil)
	}
	if a.Kind == ValueInt && b.Kind == ValueNumeric {
		a = NewNumericValue(newDecimal(big.NewInt(a.Int), 0))
	}
	if b.Kind == ValueInt && a.Kind == ValueNumeric {
		b = NewNumericValue(newDecimal(big.NewInt(b.Int), 0))
	}
	return a, b, nil
}

func isNumericValue(v Value) bool { return v.Kind == ValueInt || v.Kind == ValueNumeric }

// coerceComparable mempromosikan INT/NUMERIC bila keduanya numerik; tipe
// lain dibandingkan apa adanya dan ditolak CompareValues bila tidak cocok.
func coerceComparable(a, b Value) (Value, Value, error) {
	aNum := isNumericValue(a)
	bNum := isNumericValue(b)
	if aNum && bNum {
		return promoteNumeric(a, b)
	}
	if aNum != bNum {
		return Value{}, Value{}, errs.New("IC3010", "tidak dapat membandingkan tipe berbeda", nil)
	}
	return a, b, nil
}

func compareOp(op string, a, b Value) (Value, error) {
	if a.IsNull() || b.IsNull() {
		return NullValue(), nil
	}
	a, b, err := coerceComparable(a, b)
	if err != nil {
		return Value{}, err
	}
	cmp, err := CompareValues(a, b)
	if err != nil {
		return Value{}, err
	}
	var res bool
	switch op {
	case "=":
		res = cmp == 0
	case "<>", "!=":
		res = cmp != 0
	case "<":
		res = cmp < 0
	case "<=":
		res = cmp <= 0
	case ">":
		res = cmp > 0
	case ">=":
		res = cmp >= 0
	default:
		return Value{}, errs.New("IC3001", "operator perbandingan tidak dikenal: "+op, nil)
	}
	return NewBoolValue(res), nil
}

func arithmeticOp(op string, a, b Value) (Value, error) {
	if a.IsNull() || b.IsNull() {
		return NullValue(), nil
	}
	a, b, err := promoteNumeric(a, b)
	if err != nil {
		return Value{}, err
	}
	if a.Kind == ValueNumeric {
		return numericArithmetic(op, a.Num, b.Num)
	}
	return intArithmetic(op, a.Int, b.Int)
}

func intArithmetic(op string, a, b int64) (Value, error) {
	switch op {
	case "+":
		z := new(big.Int).Add(big.NewInt(a), big.NewInt(b))
		if !z.IsInt64() {
			return Value{}, errs.New("IC3011", "penjumlahan INT di luar rentang", nil)
		}
		return NewIntValue(z.Int64()), nil
	case "-":
		z := new(big.Int).Sub(big.NewInt(a), big.NewInt(b))
		if !z.IsInt64() {
			return Value{}, errs.New("IC3011", "pengurangan INT di luar rentang", nil)
		}
		return NewIntValue(z.Int64()), nil
	case "*":
		z := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
		if !z.IsInt64() {
			return Value{}, errs.New("IC3011", "perkalian INT di luar rentang", nil)
		}
		return NewIntValue(z.Int64()), nil
	case "/":
		if b == 0 {
			return Value{}, errs.New("IC3009", "pembagian dengan nol", nil)
		}
		if a == math.MinInt64 && b == -1 {
			return Value{}, errs.New("IC3011", "pembagian INT di luar rentang", nil)
		}
		return NewIntValue(a / b), nil
	case "%":
		if b == 0 {
			return Value{}, errs.New("IC3009", "modulo dengan nol", nil)
		}
		if a == math.MinInt64 && b == -1 {
			return NewIntValue(0), nil
		}
		return NewIntValue(a % b), nil
	default:
		return Value{}, errs.New("IC3001", "operator aritmetika tidak dikenal: "+op, nil)
	}
}

func numericArithmetic(op string, a, b *Decimal) (Value, error) {
	if a == nil || b == nil {
		return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
	}
	switch op {
	case "+":
		return NewNumericValue(a.Add(b)), nil
	case "-":
		return NewNumericValue(a.Sub(b)), nil
	case "*":
		return NewNumericValue(a.Mul(b)), nil
	case "/":
		q, err := a.Div(b)
		if err != nil {
			return Value{}, err
		}
		return NewNumericValue(q), nil
	case "%":
		r, err := a.Mod(b)
		if err != nil {
			return Value{}, err
		}
		return NewNumericValue(r), nil
	default:
		return Value{}, errs.New("IC3001", "operator aritmetika tidak dikenal: "+op, nil)
	}
}

func evalIs(is *IsExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	v, err := evalExpr(is.Expr, env, ec)
	if err != nil {
		return Value{}, err
	}
	var res bool
	switch strings.ToUpper(is.What) {
	case "NULL":
		res = v.IsNull()
	case "TRUE":
		res = v.Kind == ValueBool && v.Bool
	case "FALSE":
		res = v.Kind == ValueBool && !v.Bool
	case "UNKNOWN":
		res = v.IsNull()
	default:
		return Value{}, errs.New("IC3001", "IS tidak dikenal: "+is.What, nil)
	}
	if is.Not {
		res = !res
	}
	return NewBoolValue(res), nil
}

func evalBetween(b *BetweenExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	val, err := evalExpr(b.Expr, env, ec)
	if err != nil {
		return Value{}, err
	}
	low, err := evalExpr(b.Low, env, ec)
	if err != nil {
		return Value{}, err
	}
	high, err := evalExpr(b.High, env, ec)
	if err != nil {
		return Value{}, err
	}
	ge, err := compareOp(">=", val, low)
	if err != nil {
		return Value{}, err
	}
	le, err := compareOp("<=", val, high)
	if err != nil {
		return Value{}, err
	}
	res := and3(ge, le)
	if b.Not {
		return not3(res)
	}
	return res, nil
}

func evalIn(in *InExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	val, err := evalExpr(in.Expr, env, ec)
	if err != nil {
		return Value{}, err
	}
	if val.IsNull() {
		return NullValue(), nil
	}
	sawNull := false
	for _, item := range in.List {
		iv, err := evalExpr(item, env, ec)
		if err != nil {
			return Value{}, err
		}
		eq, err := compareOp("=", val, iv)
		if err != nil {
			return Value{}, err
		}
		if eq.IsNull() {
			sawNull = true
			continue
		}
		if eq.Bool {
			if in.Not {
				return NewBoolValue(false), nil
			}
			return NewBoolValue(true), nil
		}
	}
	var res Value
	if sawNull {
		res = NullValue()
	} else {
		res = NewBoolValue(false)
	}
	if in.Not {
		return not3(res)
	}
	return res, nil
}

func evalLike(l *LikeExpr, env *rowEnv, ec *evalCtx) (Value, error) {
	val, err := evalExpr(l.Expr, env, ec)
	if err != nil {
		return Value{}, err
	}
	pat, err := evalExpr(l.Pattern, env, ec)
	if err != nil {
		return Value{}, err
	}
	if val.IsNull() || pat.IsNull() {
		return NullValue(), nil
	}
	if val.Kind != ValueText || pat.Kind != ValueText {
		return Value{}, errs.New("IC3010", "LIKE memerlukan TEXT", nil)
	}
	matched := likeMatch(val.Text, pat.Text, l.ILike)
	if l.Not {
		matched = !matched
	}
	return NewBoolValue(matched), nil
}

type likeToken struct {
	anySeq bool
	anyOne bool
	r      rune
}

func likeMatch(s, pattern string, fold bool) bool {
	if fold {
		s = strings.ToLower(s)
		pattern = strings.ToLower(pattern)
	}
	sr := []rune(s)
	tokens := make([]likeToken, 0, len(pattern))
	pr := []rune(pattern)
	for i := 0; i < len(pr); i++ {
		switch pr[i] {
		case '\\':
			if i+1 < len(pr) {
				i++
				tokens = append(tokens, likeToken{r: pr[i]})
			} else {
				tokens = append(tokens, likeToken{r: '\\'})
			}
		case '%':
			if len(tokens) == 0 || !tokens[len(tokens)-1].anySeq {
				tokens = append(tokens, likeToken{anySeq: true})
			}
		case '_':
			tokens = append(tokens, likeToken{anyOne: true})
		default:
			tokens = append(tokens, likeToken{r: pr[i]})
		}
	}
	// DP dua baris: dp[j] = tokens[:i] cocok dengan sr[:j].
	dp := make([]bool, len(sr)+1)
	dp[0] = true
	for _, tok := range tokens {
		next := make([]bool, len(sr)+1)
		if tok.anySeq {
			seen := false
			for j := 0; j <= len(sr); j++ {
				if dp[j] {
					seen = true
				}
				next[j] = seen
			}
		} else {
			for j := 1; j <= len(sr); j++ {
				if !dp[j-1] {
					continue
				}
				if tok.anyOne || sr[j-1] == tok.r {
					next[j] = true
				}
			}
		}
		dp = next
	}
	return dp[len(sr)]
}

func evalScalarFunc(f *FuncCall, env *rowEnv, ec *evalCtx) (Value, error) {
	name := strings.ToLower(f.Name)
	if f.Star {
		return Value{}, errs.New("IC3001", "bintang hanya sah pada COUNT(*)", nil)
	}
	switch name {
	case "version", "current_database", "current_user":
		if len(f.Args) != 0 {
			return Value{}, errs.New("IC3001", name+" tidak menerima argumen", nil)
		}
		if ec.runtime == nil {
			return NewTextValue(""), nil
		}
		switch name {
		case "version":
			return NewTextValue(ec.runtime.version), nil
		case "current_database":
			return NewTextValue(ec.runtime.database), nil
		default:
			return NewTextValue(ec.runtime.user), nil
		}
	case "coalesce":
		if len(f.Args) == 0 {
			return Value{}, errs.New("IC3001", "coalesce memerlukan argumen", nil)
		}
		for _, arg := range f.Args {
			v, err := evalExpr(arg, env, ec)
			if err != nil {
				return Value{}, err
			}
			if !v.IsNull() {
				return v, nil
			}
		}
		return NullValue(), nil
	case "nullif":
		if len(f.Args) != 2 {
			return Value{}, errs.New("IC3001", "nullif memerlukan dua argumen", nil)
		}
		a, err := evalExpr(f.Args[0], env, ec)
		if err != nil {
			return Value{}, err
		}
		b, err := evalExpr(f.Args[1], env, ec)
		if err != nil {
			return Value{}, err
		}
		eq, err := compareOp("=", a, b)
		if err != nil {
			return Value{}, err
		}
		if eq.Kind == ValueBool && eq.Bool {
			return NullValue(), nil
		}
		if a.IsNull() {
			// NULLIF(NULL, x) = NULL (bukan x); nilai a memang NULL.
			return NullValue(), nil
		}
		return a, nil
	case "lower", "upper":
		if len(f.Args) != 1 {
			return Value{}, errs.New("IC3001", name+" memerlukan satu argumen", nil)
		}
		v, err := evalExpr(f.Args[0], env, ec)
		if err != nil {
			return Value{}, err
		}
		if v.IsNull() {
			return NullValue(), nil
		}
		if v.Kind != ValueText {
			return Value{}, errs.New("IC3010", name+" memerlukan TEXT", nil)
		}
		if name == "lower" {
			return NewTextValue(strings.ToLower(v.Text)), nil
		}
		return NewTextValue(strings.ToUpper(v.Text)), nil
	case "length":
		if len(f.Args) != 1 {
			return Value{}, errs.New("IC3001", "length memerlukan satu argumen", nil)
		}
		v, err := evalExpr(f.Args[0], env, ec)
		if err != nil {
			return Value{}, err
		}
		if v.IsNull() {
			return NullValue(), nil
		}
		switch v.Kind {
		case ValueText:
			return NewIntValue(int64(utf8.RuneCountInString(v.Text))), nil
		case ValueBytes:
			return NewIntValue(int64(len(v.Raw))), nil
		default:
			return Value{}, errs.New("IC3010", "length memerlukan TEXT atau BYTEA", nil)
		}
	case "abs":
		if len(f.Args) != 1 {
			return Value{}, errs.New("IC3001", "abs memerlukan satu argumen", nil)
		}
		v, err := evalExpr(f.Args[0], env, ec)
		if err != nil {
			return Value{}, err
		}
		if v.IsNull() {
			return NullValue(), nil
		}
		switch v.Kind {
		case ValueInt:
			if v.Int == math.MinInt64 {
				return Value{}, errs.New("IC3011", "abs INT di luar rentang", nil)
			}
			if v.Int < 0 {
				return NewIntValue(-v.Int), nil
			}
			return v, nil
		case ValueNumeric:
			if v.Num == nil {
				return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
			}
			if v.Num.Sign() < 0 {
				return NewNumericValue(v.Num.Neg()), nil
			}
			return v, nil
		default:
			return Value{}, errs.New("IC3010", "abs memerlukan nilai numerik", nil)
		}
	case "concat":
		var sb strings.Builder
		for _, arg := range f.Args {
			v, err := evalExpr(arg, env, ec)
			if err != nil {
				return Value{}, err
			}
			if v.IsNull() {
				continue
			}
			text, err := CastValue(v, ColumnType{Kind: DataText})
			if err != nil {
				return Value{}, err
			}
			sb.WriteString(text.Text)
		}
		return NewTextValue(sb.String()), nil
	case "round":
		if len(f.Args) < 1 || len(f.Args) > 2 {
			return Value{}, errs.New("IC3001", "round memerlukan satu atau dua argumen", nil)
		}
		v, err := evalExpr(f.Args[0], env, ec)
		if err != nil {
			return Value{}, err
		}
		if v.IsNull() {
			return NullValue(), nil
		}
		var digits int64
		if len(f.Args) == 2 {
			dv, err := evalExpr(f.Args[1], env, ec)
			if err != nil {
				return Value{}, err
			}
			if dv.IsNull() || dv.Kind != ValueInt {
				return Value{}, errs.New("IC3010", "argumen digit round harus INT", nil)
			}
			digits = dv.Int
		}
		switch v.Kind {
		case ValueInt:
			if digits >= 0 {
				return v, nil
			}
			scale := -digits
			if scale > 18 {
				return NewIntValue(0), nil
			}
			factor := pow10(int(scale))
			q, r := new(big.Int).QuoRem(big.NewInt(v.Int), factor, new(big.Int))
			absR := new(big.Int).Abs(r)
			absR.Lsh(absR, 1)
			if absR.Cmp(factor) >= 0 {
				if v.Int < 0 {
					q.Sub(q, big.NewInt(1))
				} else {
					q.Add(q, big.NewInt(1))
				}
			}
			if !q.IsInt64() {
				return Value{}, errs.New("IC3011", "hasil round di luar rentang", nil)
			}
			return NewIntValue(q.Int64()), nil
		case ValueNumeric:
			if v.Num == nil {
				return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
			}
			if digits > 18 {
				digits = 18
			}
			if digits < -18 {
				return NewNumericValue(newDecimal(big.NewInt(0), 0)), nil
			}
			if digits < math.MinInt32 || digits > math.MaxInt32 {
				return Value{}, errs.New("IC3011", "argumen digit round di luar rentang", nil)
			}
			return NewNumericValue(v.Num.Rescale(int32(digits))), nil
		default:
			return Value{}, errs.New("IC3010", "round memerlukan nilai numerik", nil)
		}
	default:
		return Value{}, errs.New("IC3012", "fungsi belum didukung: "+f.Name, nil)
	}
}

func evalAggregate(f *FuncCall, rep *rowEnv, ec *evalCtx) (Value, error) {
	name := strings.ToLower(f.Name)
	rows := ec.agg.rows
	if f.Star {
		if name != "count" || len(f.Args) != 0 {
			return Value{}, errs.New("IC3001", "bintang hanya sah pada COUNT(*)", nil)
		}
		return NewIntValue(int64(len(rows))), nil
	}
	if len(f.Args) != 1 {
		return Value{}, errs.New("IC3001", name+" memerlukan satu argumen", nil)
	}
	// Argumen agregat dievaluasi per baris tanpa konteks agregat agar
	// agregat bersarang ditolak.
	argCtx := &evalCtx{params: ec.params, runtime: ec.runtime}
	var (
		count    int64
		hasValue bool
		first    Value
		intSum   int64
		decSum   *Decimal
		isDec    bool
	)
	for _, row := range rows {
		v, err := evalExpr(f.Args[0], row, argCtx)
		if err != nil {
			return Value{}, err
		}
		if v.IsNull() {
			continue
		}
		count++
		if !hasValue {
			first = v.Clone()
			hasValue = true
		}
		switch name {
		case "count":
			// hanya menghitung non-NULL
		case "sum", "avg":
			switch v.Kind {
			case ValueInt:
				if isDec {
					decSum = decSum.Add(newDecimal(big.NewInt(v.Int), 0))
				} else {
					z := new(big.Int).Add(big.NewInt(intSum), big.NewInt(v.Int))
					if !z.IsInt64() {
						return Value{}, errs.New("IC3011", "jumlah agregat di luar rentang", nil)
					}
					intSum = z.Int64()
				}
			case ValueNumeric:
				if v.Num == nil {
					return Value{}, errs.New("IC3010", "nilai numerik nil", nil)
				}
				if !isDec {
					isDec = true
					decSum = newDecimal(big.NewInt(intSum), 0)
				}
				decSum = decSum.Add(v.Num)
			default:
				return Value{}, errs.New("IC3010", name+" memerlukan nilai numerik", nil)
			}
		case "min", "max":
			cmp, err := CompareValues(first, v)
			if err != nil {
				return Value{}, err
			}
			if (name == "min" && cmp > 0) || (name == "max" && cmp < 0) {
				first = v.Clone()
			}
		}
	}
	_ = rep
	switch name {
	case "count":
		return NewIntValue(count), nil
	case "sum":
		if !hasValue {
			return NullValue(), nil
		}
		if isDec {
			return NewNumericValue(decSum), nil
		}
		return NewIntValue(intSum), nil
	case "avg":
		if !hasValue {
			return NullValue(), nil
		}
		total := decSum
		if !isDec {
			total = newDecimal(big.NewInt(intSum), 0)
		}
		q, err := total.Div(newDecimal(big.NewInt(count), 0))
		if err != nil {
			return Value{}, err
		}
		return NewNumericValue(q), nil
	case "min", "max":
		if !hasValue {
			return NullValue(), nil
		}
		return first, nil
	default:
		return Value{}, errs.New("IC3012", "agregat belum didukung: "+f.Name, nil)
	}
}

// canonicalValueKey menghasilkan kunci hash kanonik untuk join. Nilai NULL
// tidak dapat di-hash (ok=false) karena NULL tidak pernah sama dengan NULL.
func canonicalValueKey(v Value) (string, bool, error) {
	if v.IsNull() {
		return "", false, nil
	}
	switch v.Kind {
	case ValueInt:
		return "n" + newDecimal(big.NewInt(v.Int), 0).String(), true, nil
	case ValueNumeric:
		if v.Num == nil {
			return "", false, errs.New("IC3010", "nilai numerik nil", nil)
		}
		return "n" + v.Num.String(), true, nil
	case ValueBool:
		if v.Bool {
			return "b1", true, nil
		}
		return "b0", true, nil
	case ValueText:
		return "s" + v.Text, true, nil
	case ValueBytes:
		return "y" + string(v.Raw), true, nil
	case ValueTimestamp:
		return "t" + strconv.FormatInt(v.Int, 10), true, nil
	case ValueUUID:
		return "u" + string(v.UUID[:]), true, nil
	default:
		return "", false, errs.New("IC3001", "jenis nilai hash tidak dikenal", nil)
	}
}

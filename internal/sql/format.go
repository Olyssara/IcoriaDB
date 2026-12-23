package sql

import (
	"strconv"
	"strings"
)

// formatExpr merender ekspresi AST menjadi SQL yang dapat diparse ulang.
// Dipakai untuk menyimpan DEFAULT/CHECK di katalog tanpa bergantung pada
// posisi token sumber.
func formatExpr(e Expr) string {
	switch v := e.(type) {
	case nil:
		return ""
	case *Literal:
		switch v.Kind {
		case LiteralNull:
			return "NULL"
		case LiteralBool:
			return strings.ToUpper(v.Value)
		case LiteralString:
			return "'" + strings.ReplaceAll(v.Value, "'", "''") + "'"
		case LiteralParameter, LiteralDefault:
			return v.Value
		default:
			return v.Value
		}
	case *ColumnRef:
		parts := make([]string, 0, len(v.Parts))
		for _, part := range v.Parts {
			parts = append(parts, formatIdent(part))
		}
		return strings.Join(parts, ".")
	case *Star:
		return "*"
	case *UnaryExpr:
		if v.Op == "NOT" {
			return "NOT (" + formatExpr(v.Expr) + ")"
		}
		return "(" + v.Op + formatExpr(v.Expr) + ")"
	case *BinaryExpr:
		return "(" + formatExpr(v.Left) + " " + v.Op + " " + formatExpr(v.Right) + ")"
	case *IsExpr:
		if v.Not {
			return "(" + formatExpr(v.Expr) + " IS NOT " + strings.ToUpper(v.What) + ")"
		}
		return "(" + formatExpr(v.Expr) + " IS " + strings.ToUpper(v.What) + ")"
	case *BetweenExpr:
		op := "BETWEEN"
		if v.Not {
			op = "NOT BETWEEN"
		}
		return "(" + formatExpr(v.Expr) + " " + op + " " + formatExpr(v.Low) + " AND " + formatExpr(v.High) + ")"
	case *InExpr:
		parts := make([]string, 0, len(v.List))
		for _, item := range v.List {
			parts = append(parts, formatExpr(item))
		}
		op := "IN"
		if v.Not {
			op = "NOT IN"
		}
		return "(" + formatExpr(v.Expr) + " " + op + " (" + strings.Join(parts, ", ") + "))"
	case *LikeExpr:
		op := "LIKE"
		if v.ILike {
			op = "ILIKE"
		}
		if v.Not {
			op = "NOT " + op
		}
		return "(" + formatExpr(v.Expr) + " " + op + " " + formatExpr(v.Pattern) + ")"
	case *FuncCall:
		name := formatIdent(v.Name)
		if v.Star {
			return name + "(*)"
		}
		parts := make([]string, 0, len(v.Args))
		for _, arg := range v.Args {
			parts = append(parts, formatExpr(arg))
		}
		return name + "(" + strings.Join(parts, ", ") + ")"
	case *CastExpr:
		return "CAST(" + formatExpr(v.Expr) + " AS " + formatTypeName(v.Type) + ")"
	default:
		return ""
	}
}

func formatIdent(name string) string {
	if name == "" {
		return `""`
	}
	simple := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		alpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		digit := c >= '0' && c <= '9'
		if (i == 0 && !alpha) || (i > 0 && !alpha && !digit) {
			simple = false
			break
		}
	}
	if simple && !IsKeyword(name) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func formatTypeName(t TypeName) string {
	name := t.Name
	switch name {
	case "DOUBLE PRECISION", "CHARACTER VARYING",
		"TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE",
		"TIME WITH TIME ZONE", "TIME WITHOUT TIME ZONE":
	default:
		if !isSimpleTypeWord(name) {
			name = `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		}
	}
	if len(t.Args) == 0 {
		return name
	}
	parts := make([]string, 0, len(t.Args))
	for _, arg := range t.Args {
		parts = append(parts, strconv.Itoa(arg))
	}
	return name + "(" + strings.Join(parts, ", ") + ")"
}

func isSimpleTypeWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		digit := c >= '0' && c <= '9'
		if (i == 0 && !alpha) || (i > 0 && !alpha && !digit) {
			return false
		}
	}
	return true
}

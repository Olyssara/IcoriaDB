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
		return strings.Join(v.Parts, ".")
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
		if v.Star {
			return v.Name + "(*)"
		}
		parts := make([]string, 0, len(v.Args))
		for _, arg := range v.Args {
			parts = append(parts, formatExpr(arg))
		}
		return v.Name + "(" + strings.Join(parts, ", ") + ")"
	case *CastExpr:
		return "CAST(" + formatExpr(v.Expr) + " AS " + formatTypeName(v.Type) + ")"
	default:
		return ""
	}
}

func formatTypeName(t TypeName) string {
	if len(t.Args) == 0 {
		return t.Name
	}
	parts := make([]string, 0, len(t.Args))
	for _, arg := range t.Args {
		parts = append(parts, strconv.Itoa(arg))
	}
	return t.Name + "(" + strings.Join(parts, ", ") + ")"
}

package campaignpack

import (
	"math"
	"strings"
	"testing"
)

// TestEvalExpressionArithmetic verifies operator precedence, left-to-right
// associativity, parentheses, unary +/-, integer division, and variable
// substitution against first-principles expected results.
func TestEvalExpressionArithmetic(t *testing.T) {
	vars := map[string]int{
		"tier":  3,
		"mod":   4,
		"level": 5,
		"neg":   -2,
	}
	cases := []struct {
		expr string
		want int
	}{
		{"10", 10},
		{"10 + tier", 13},
		{"10 + 2 * tier", 16},
		{"(10 + 2) * tier", 36},
		{"10 + mod + tier", 17},
		{"20 - 5 - 3", 12},
		{"20 / 3", 6},
		{"-20 / 3", -6},
		{"24 / 4 / 2", 3},
		{"-tier + 10", 7},
		{"+tier * 2", 6},
		{"-(tier + mod)", -7},
		{"--tier", 3},
		{"10 + neg * 3", 4},
		{"(level + 1) / 2 + 8", 11},
	}

	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			if err := ValidateExpression(tc.expr); err != nil {
				t.Fatalf("ValidateExpression(%q) unexpected error: %v", tc.expr, err)
			}
			got, err := EvalExpression(tc.expr, vars)
			if err != nil {
				t.Fatalf("EvalExpression(%q) unexpected error: %v", tc.expr, err)
			}
			if got != tc.want {
				t.Errorf("EvalExpression(%q) = %d, want %d", tc.expr, got, tc.want)
			}
		})
	}
}

// TestEvalExpressionErrors checks that invalid expressions, unknown variables,
// division by zero, overflow, and resource bounds (length, tokens, depth) all
// fail cleanly without panicking.
func TestEvalExpressionErrors(t *testing.T) {
	vars := map[string]int{
		"zero": 0,
		"big":  math.MaxInt64,
	}

	deepParens := strings.Repeat("(", MaxExprDepth+1) + "1" + strings.Repeat(")", MaxExprDepth+1)
	deepUnary := strings.Repeat("-", MaxExprDepth+1) + "1"
	tooManyTokens := strings.Repeat("1+", MaxExprTokens/2+2) + "1"
	tooLong := strings.Repeat("1", MaxFormulaLen+1)

	cases := []struct {
		name string
		expr string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"unknown variable", "10 + missing_var"},
		{"division by literal zero", "10 / 0"},
		{"division by variable zero", "10 / zero"},
		{"unclosed paren", "(10 + 2"},
		{"extra closing paren", "10 + 2)"},
		{"trailing operator", "10 +"},
		{"double operator", "10 * / 2"},
		{"unexpected character", "10 + $tier"},
		{"function call syntax rejected", "max(1, 2)"},
		{"adjacent literals", "10 20"},
		{"add overflow", "big + 1"},
		{"mul overflow", "big * 2"},
		{"depth limit parens", deepParens},
		{"depth limit unary", deepUnary},
		{"token limit", tooManyTokens},
		{"length limit", tooLong},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := EvalExpression(tc.expr, vars); err == nil {
				t.Fatalf("EvalExpression(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// TestEvalFormulaMissingReturnsError ensures EvalFormula reports an error when
// the requested formula name is not defined in the pack.
func TestEvalFormulaMissingReturnsError(t *testing.T) {
	p := &Pack{
		Version:  SupportedVersion,
		Formulas: map[string]string{"known": "10 + tier"},
	}
	if _, err := p.EvalFormula("unknown", map[string]int{"tier": 1}); err == nil {
		t.Fatal("expected error for missing formula")
	}
}

package campaignpack

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Expression evaluation bounds. These prevent adversarial formulas in imported
// campaign packs from exhausting stack or CPU in the gateway or worker.
const (
	// MaxFormulaLen caps the raw character length of a formula expression.
	MaxFormulaLen = 256

	// MaxExprTokens caps the number of lexical tokens produced from a formula.
	MaxExprTokens = 128

	// MaxExprDepth caps parenthesized and unary nesting depth during parsing.
	MaxExprDepth = 16
)

type tokenKind int

const (
	tokEOF tokenKind = iota
	tokInt
	tokIdent
	tokPlus
	tokMinus
	tokStar
	tokSlash
	tokLParen
	tokRParen
)

type token struct {
	kind tokenKind
	text string
	val  int64
	pos  int
}

// ValidateExpression checks that expr is a syntactically valid bounded
// arithmetic expression without evaluating variable values.
func ValidateExpression(expr string) error {
	tokens, err := tokenize(expr)
	if err != nil {
		return err
	}
	p := exprParser{tokens: tokens, syntaxOnly: true}
	if _, err := p.parseExpr(); err != nil {
		return err
	}
	if p.peek().kind != tokEOF {
		return fmt.Errorf("unexpected token %q at position %d", p.peek().text, p.peek().pos)
	}
	return nil
}

// EvalExpression parses and evaluates a bounded integer arithmetic expression
// supporting +, -, *, /, unary +/-, parentheses, integer literals, and named
// integer variables from vars. Division truncates toward zero (Go integer
// semantics) and returns an error on division by zero or integer overflow.
func EvalExpression(expr string, vars map[string]int) (int, error) {
	tokens, err := tokenize(expr)
	if err != nil {
		return 0, err
	}
	p := exprParser{tokens: tokens, vars: vars}
	val, err := p.parseExpr()
	if err != nil {
		return 0, err
	}
	if p.peek().kind != tokEOF {
		return 0, fmt.Errorf("unexpected token %q at position %d", p.peek().text, p.peek().pos)
	}
	if val < math.MinInt || val > math.MaxInt {
		return 0, fmt.Errorf("expression result %d overflows int", val)
	}
	return int(val), nil
}

func tokenize(expr string) ([]token, error) {
	if len(expr) > MaxFormulaLen {
		return nil, fmt.Errorf("expression exceeds max length (%d > %d)", len(expr), MaxFormulaLen)
	}
	if strings.TrimSpace(expr) == "" {
		return nil, errors.New("expression must not be empty")
	}

	var tokens []token
	i := 0
	for i < len(expr) {
		c := expr[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if len(tokens) >= MaxExprTokens {
			return nil, fmt.Errorf("expression exceeds max token count (%d)", MaxExprTokens)
		}

		switch c {
		case '+':
			tokens = append(tokens, token{kind: tokPlus, text: "+", pos: i})
			i++
		case '-':
			tokens = append(tokens, token{kind: tokMinus, text: "-", pos: i})
			i++
		case '*':
			tokens = append(tokens, token{kind: tokStar, text: "*", pos: i})
			i++
		case '/':
			tokens = append(tokens, token{kind: tokSlash, text: "/", pos: i})
			i++
		case '(':
			tokens = append(tokens, token{kind: tokLParen, text: "(", pos: i})
			i++
		case ')':
			tokens = append(tokens, token{kind: tokRParen, text: ")", pos: i})
			i++
		default:
			switch {
			case isDigit(c):
				start := i
				for i < len(expr) && isDigit(expr[i]) {
					i++
				}
				raw := expr[start:i]
				v, err := strconv.ParseInt(raw, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("invalid integer literal %q at position %d: %w", raw, start, err)
				}
				tokens = append(tokens, token{kind: tokInt, text: raw, val: v, pos: start})
			case isIdentStart(c):
				start := i
				for i < len(expr) && isIdentPart(expr[i]) {
					i++
				}
				tokens = append(tokens, token{kind: tokIdent, text: expr[start:i], pos: start})
			default:
				return nil, fmt.Errorf("unexpected character %q at position %d", c, i)
			}
		}
	}

	tokens = append(tokens, token{kind: tokEOF, pos: len(expr)})
	return tokens, nil
}

type exprParser struct {
	tokens     []token
	pos        int
	depth      int
	vars       map[string]int
	syntaxOnly bool
}

func (p *exprParser) peek() token {
	if p.pos >= len(p.tokens) {
		return token{kind: tokEOF}
	}
	return p.tokens[p.pos]
}

func (p *exprParser) next() token {
	tok := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return tok
}

func (p *exprParser) enterDepth() error {
	p.depth++
	if p.depth > MaxExprDepth {
		return fmt.Errorf("expression exceeds max nesting depth (%d)", MaxExprDepth)
	}
	return nil
}

func (p *exprParser) leaveDepth() {
	p.depth--
}

// parseExpr parses additive expressions: term (('+' | '-') term)*
func (p *exprParser) parseExpr() (int64, error) {
	left, err := p.parseTerm()
	if err != nil {
		return 0, err
	}
	for {
		tok := p.peek()
		if tok.kind != tokPlus && tok.kind != tokMinus {
			return left, nil
		}
		p.next()
		right, err := p.parseTerm()
		if err != nil {
			return 0, err
		}
		if p.syntaxOnly {
			continue
		}
		if tok.kind == tokPlus {
			left, err = checkedAdd(left, right)
		} else {
			left, err = checkedSub(left, right)
		}
		if err != nil {
			return 0, err
		}
	}
}

// parseTerm parses multiplicative expressions: unary (('*' | '/') unary)*
func (p *exprParser) parseTerm() (int64, error) {
	left, err := p.parseUnary()
	if err != nil {
		return 0, err
	}
	for {
		tok := p.peek()
		if tok.kind != tokStar && tok.kind != tokSlash {
			return left, nil
		}
		p.next()
		right, err := p.parseUnary()
		if err != nil {
			return 0, err
		}
		if p.syntaxOnly {
			continue
		}
		if tok.kind == tokStar {
			left, err = checkedMul(left, right)
		} else {
			left, err = checkedDiv(left, right)
		}
		if err != nil {
			return 0, err
		}
	}
}

// parseUnary parses unary '+' / '-' prefix operators.
func (p *exprParser) parseUnary() (int64, error) {
	tok := p.peek()
	if tok.kind == tokPlus || tok.kind == tokMinus {
		if err := p.enterDepth(); err != nil {
			return 0, err
		}
		defer p.leaveDepth()
		p.next()
		v, err := p.parseUnary()
		if err != nil {
			return 0, err
		}
		if p.syntaxOnly || tok.kind == tokPlus {
			return v, nil
		}
		if v == math.MinInt64 {
			return 0, errors.New("integer overflow negating minimum int64")
		}
		return -v, nil
	}
	return p.parsePrimary()
}

// parsePrimary parses integer literals, variable references, and parenthesized sub-expressions.
func (p *exprParser) parsePrimary() (int64, error) {
	tok := p.next()
	switch tok.kind {
	case tokInt:
		return tok.val, nil
	case tokIdent:
		if p.syntaxOnly {
			return 0, nil
		}
		v, ok := p.vars[tok.text]
		if !ok {
			return 0, fmt.Errorf("unknown variable %q", tok.text)
		}
		return int64(v), nil
	case tokLParen:
		if err := p.enterDepth(); err != nil {
			return 0, err
		}
		defer p.leaveDepth()
		v, err := p.parseExpr()
		if err != nil {
			return 0, err
		}
		closing := p.next()
		if closing.kind != tokRParen {
			return 0, fmt.Errorf("expected ')' at position %d", closing.pos)
		}
		return v, nil
	default:
		if tok.kind == tokEOF {
			return 0, fmt.Errorf("unexpected end of expression at position %d", tok.pos)
		}
		return 0, fmt.Errorf("unexpected token %q at position %d", tok.text, tok.pos)
	}
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || isDigit(c)
}

func checkedAdd(a, b int64) (int64, error) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, errors.New("integer overflow in addition")
	}
	return a + b, nil
}

func checkedSub(a, b int64) (int64, error) {
	if (b < 0 && a > math.MaxInt64+b) || (b > 0 && a < math.MinInt64+b) {
		return 0, errors.New("integer overflow in subtraction")
	}
	return a - b, nil
}

func checkedMul(a, b int64) (int64, error) {
	if a == 0 || b == 0 {
		return 0, nil
	}
	if (a == math.MinInt64 && b == -1) || (b == math.MinInt64 && a == -1) {
		return 0, errors.New("integer overflow in multiplication")
	}
	res := a * b
	if res/b != a {
		return 0, errors.New("integer overflow in multiplication")
	}
	return res, nil
}

func checkedDiv(a, b int64) (int64, error) {
	if b == 0 {
		return 0, errors.New("division by zero")
	}
	if a == math.MinInt64 && b == -1 {
		return 0, errors.New("integer overflow in division")
	}
	return a / b, nil
}

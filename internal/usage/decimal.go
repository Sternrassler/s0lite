package usage

import (
	"math/big"
	"strconv"
	"strings"
	"unicode"
)

const decimalPrecision = 28

// Decimal bildet endliche Dezimalzahlen mit Koeffizient und Exponent nach:
// Der Exponent und nachgestellte Nullen bleiben erhalten ("0.10" -> 10E-2).
// Rechenoperationen (Mul, Add, Scaleb) runden je Operation auf 28 signifikante
// Stellen (ROUND_HALF_EVEN).
type Decimal struct {
	coeff *big.Int
	exp   int
}

// NewDecimal liefert coeff * 10^exp.
func NewDecimal(coeff int64, exp int) Decimal {
	return Decimal{coeff: big.NewInt(coeff), exp: exp}
}

// DecimalFromInt liefert Decimal(n) mit Exponent 0.
func DecimalFromInt(n *big.Int) Decimal {
	if n == nil {
		return Decimal{}
	}
	return Decimal{coeff: new(big.Int).Set(n)}
}

func (d Decimal) coefficient() *big.Int {
	if d.coeff == nil {
		return new(big.Int)
	}
	return d.coeff
}

// IsZero meldet, ob der Koeffizient 0 ist.
func (d Decimal) IsZero() bool { return d.coeff == nil || d.coeff.Sign() == 0 }

// Exponent liefert den Exponenten der Dezimaldarstellung.
func (d Decimal) Exponent() int { return d.exp }

// Coefficient liefert eine Kopie des vorzeichenbehafteten Koeffizienten.
func (d Decimal) Coefficient() *big.Int { return new(big.Int).Set(d.coefficient()) }

// Rat liefert den exakten Wert als Bruch.
func (d Decimal) Rat() *big.Rat {
	r := new(big.Rat).SetInt(d.coefficient())
	return r.Mul(r, pow10Rat(d.exp))
}

func digitCount(abs *big.Int) int {
	if abs.Sign() == 0 {
		return 1
	}
	return len(abs.String())
}

func pow10Int(k int) *big.Int {
	if k <= 0 {
		return big.NewInt(1)
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(k)), nil)
}

func pow10Rat(k int) *big.Rat {
	abs := k
	if abs < 0 {
		abs = -abs
	}
	n := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(abs)), nil)
	if k >= 0 {
		return new(big.Rat).SetInt(n)
	}
	return new(big.Rat).SetFrac(big.NewInt(1), n)
}

func roundDecimal(x *big.Rat) *big.Rat {
	if x == nil || x.Sign() == 0 {
		return new(big.Rat)
	}
	abs := new(big.Rat).Abs(x)
	exp := len(abs.Num().String()) - len(abs.Denom().String())
	if abs.Cmp(pow10Rat(exp)) < 0 {
		exp--
	}
	scale := decimalPrecision - 1 - exp
	scaled := new(big.Rat).Mul(abs, pow10Rat(scale))
	quo, rem := new(big.Int).QuoRem(scaled.Num(), scaled.Denom(), new(big.Int))
	twice := rem.Lsh(rem, 1).Cmp(scaled.Denom())
	if twice > 0 || (twice == 0 && quo.Bit(0) == 1) {
		quo.Add(quo, big.NewInt(1))
	}
	out := new(big.Rat).SetInt(quo)
	out.Mul(out, pow10Rat(-scale))
	if x.Sign() < 0 {
		out.Neg(out)
	}
	return out
}

func (d Decimal) fix() Decimal {
	if d.IsZero() {
		return Decimal{exp: d.exp}
	}
	abs := new(big.Int).Abs(d.coeff)
	drop := digitCount(abs) - decimalPrecision
	if drop <= 0 {
		return d
	}
	unit := pow10Int(drop)
	quo, rem := new(big.Int).QuoRem(abs, unit, new(big.Int))
	twice := rem.Lsh(rem, 1).Cmp(unit)
	if twice > 0 || (twice == 0 && quo.Bit(0) == 1) {
		quo.Add(quo, big.NewInt(1))
	}
	exp := d.exp + drop
	if digitCount(quo) > decimalPrecision {
		quo.Quo(quo, big.NewInt(10))
		exp++
	}
	if d.coeff.Sign() < 0 {
		quo.Neg(quo)
	}
	return Decimal{coeff: quo, exp: exp}
}

func (d Decimal) rescaled(exp int) Decimal {
	c := new(big.Int).Mul(d.coefficient(), pow10Int(d.exp-exp))
	return Decimal{coeff: c, exp: exp}
}

// Mul multipliziert zwei Decimals und rundet auf 28 Stellen (ROUND_HALF_EVEN).
func (d Decimal) Mul(o Decimal) Decimal {
	c := new(big.Int).Mul(d.coefficient(), o.coefficient())
	return Decimal{coeff: c, exp: d.exp + o.exp}.fix()
}

// Add addiert zwei Decimals und rundet auf 28 Stellen (ROUND_HALF_EVEN).
func (d Decimal) Add(o Decimal) Decimal {
	exp := min(d.exp, o.exp)
	switch {
	case d.IsZero() && o.IsZero():
		return Decimal{exp: exp}.fix()
	case d.IsZero():
		return o.rescaled(max(exp, o.exp-decimalPrecision-1)).fix()
	case o.IsZero():
		return d.rescaled(max(exp, d.exp-decimalPrecision-1)).fix()
	}
	hi, lo := d, o
	if d.exp < o.exp {
		hi, lo = o, d
	}
	hiAbs := new(big.Int).Abs(hi.coeff)
	loAbs := new(big.Int).Abs(lo.coeff)
	limit := hi.exp + min(-1, digitCount(hiAbs)-decimalPrecision-2)
	loExp := lo.exp
	if digitCount(loAbs)+lo.exp-1 < limit {
		loAbs = big.NewInt(1)
		loExp = limit
	}
	hiAbs.Mul(hiAbs, pow10Int(hi.exp-loExp))
	if hi.coeff.Sign() < 0 {
		hiAbs.Neg(hiAbs)
	}
	if lo.coeff.Sign() < 0 {
		loAbs.Neg(loAbs)
	}
	sum := hiAbs.Add(hiAbs, loAbs)
	return Decimal{coeff: sum, exp: loExp}.fix()
}

// Scaleb multipliziert d mit 10^k und rundet auf 28 Stellen.
func (d Decimal) Scaleb(k int) Decimal {
	return Decimal{coeff: d.coeff, exp: d.exp + k}.fix()
}

// String liefert die Standard-Textform (str(Decimal)).
func (d Decimal) String() string {
	c := d.coefficient()
	digits := new(big.Int).Abs(c).String()
	sign := ""
	if c.Sign() < 0 {
		sign = "-"
	}
	leftDigits := d.exp + len(digits)
	dotPlace := 1
	if d.exp <= 0 && leftDigits > -6 {
		dotPlace = leftDigits
	}
	var intPart, fracPart string
	switch {
	case dotPlace <= 0:
		intPart = "0"
		fracPart = "." + strings.Repeat("0", -dotPlace) + digits
	case dotPlace >= len(digits):
		intPart = digits + strings.Repeat("0", dotPlace-len(digits))
	default:
		intPart = digits[:dotPlace]
		fracPart = "." + digits[dotPlace:]
	}
	expPart := ""
	if e := leftDigits - dotPlace; e != 0 {
		expPart = "E" + strconv.FormatInt(int64(e), 10)
		if e > 0 {
			expPart = "E+" + strconv.FormatInt(int64(e), 10)
		}
	}
	return sign + intPart + fracPart + expPart
}

// DecimalFromRat wandelt einen Bruch in ein Decimal ohne nachgestellte Nullen um.
func DecimalFromRat(value *big.Rat) Decimal {
	if value == nil || value.Sign() == 0 {
		return Decimal{}
	}
	value = roundDecimal(value)
	den := new(big.Int).Set(value.Denom())
	digits := 0
	for _, p := range []int64{2, 5} {
		count := 0
		bp := big.NewInt(p)
		for {
			q, r := new(big.Int).QuoRem(den, bp, new(big.Int))
			if r.Sign() != 0 {
				break
			}
			den = q
			count++
		}
		digits = max(digits, count)
	}
	scaled := new(big.Int).Mul(value.Num(), pow10Int(digits))
	scaled.Quo(scaled, value.Denom())
	return Decimal{coeff: scaled, exp: -digits}
}

// DecimalToStr formatiert einen Bruch exponentenfrei ohne nachgestellte Nullen.
func DecimalToStr(value *big.Rat) string {
	if value == nil {
		return "0"
	}
	value = roundDecimal(value)
	digits := 0
	den := new(big.Int).Set(value.Denom())
	for _, p := range []int64{2, 5} {
		count := 0
		bp := big.NewInt(p)
		for {
			q, r := new(big.Int).QuoRem(den, bp, new(big.Int))
			if r.Sign() != 0 {
				break
			}
			den = q
			count++
		}
		if count > digits {
			digits = count
		}
	}
	if den.Cmp(big.NewInt(1)) != 0 {
		digits = decimalPrecision
	}
	text := value.FloatString(digits)
	if strings.Contains(text, ".") {
		text = strings.TrimRight(text, "0")
		text = strings.TrimSuffix(text, ".")
	}
	if text == "-0" || text == "" {
		return "0"
	}
	return text
}

func pyIsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func pyStrip(s string) string {
	return strings.TrimFunc(s, pyIsSpace)
}

// ParseDecimalText parst endliche Dezimalliterale exakt als *big.Rat.
func ParseDecimalText(s string) *big.Rat {
	return parseDecimalText(pyStrip(s))
}

func parseDecimalText(s string) *big.Rat {
	if s == "" {
		return nil
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	digitRun := func() (string, bool) {
		start := i
		prevDigit := false
		for i < len(s) {
			switch {
			case s[i] >= '0' && s[i] <= '9':
				prevDigit = true
			case s[i] == '_' && prevDigit && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
				prevDigit = false
			default:
				return s[start:i], start != i
			}
			i++
		}
		return s[start:i], start != i
	}
	_, intOK := digitRun()
	fracOK := false
	if i < len(s) && s[i] == '.' {
		i++
		_, fracOK = digitRun()
	}
	if !intOK && !fracOK {
		return nil
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if _, ok := digitRun(); !ok {
			return nil
		}
	}
	if i != len(s) {
		return nil
	}
	clean := strings.ReplaceAll(s, "_", "")
	r, ok := new(big.Rat).SetString(clean)
	if !ok {
		return nil
	}
	return r
}

// ParseDecimal liest eine endliche Dezimalzahl unter Erhalt des Exponenten.
func ParseDecimal(text string) (Decimal, bool) {
	s := pyStrip(text)
	if parseDecimalText(s) == nil {
		return Decimal{}, false
	}
	s = strings.ReplaceAll(s, "_", "")
	exp := 0
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		n, err := strconv.Atoi(s[i+1:])
		if err != nil {
			return Decimal{}, false
		}
		exp = n
		s = s[:i]
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		exp -= len(s) - i - 1
		s = s[:i] + s[i+1:]
	}
	coeff, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return Decimal{}, false
	}
	if coeff.Sign() == 0 {
		return Decimal{exp: exp}, true
	}
	return Decimal{coeff: coeff, exp: exp}, true
}

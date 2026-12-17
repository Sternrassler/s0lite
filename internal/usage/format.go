package usage

import (
	"math/big"
	"strconv"
	"strings"
)

const (
	// CostUnknownLabel steht für einen unbekannten Kostenbetrag (nie 0,00 $).
	CostUnknownLabel = "unbekannt"
	zeroUSD          = "0,00 $"
)

// cent ist 0,01 als exakter Bruch.
var cent = big.NewRat(1, 100)

// groupThousands setzt den deutschen Tausenderpunkt in eine Dezimalziffernfolge
// (optional mit führendem Minus).
func groupThousands(digits string) string {
	sign := ""
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}
	if len(digits) <= 3 {
		return sign + digits
	}
	var b strings.Builder
	b.WriteString(sign)
	lead := len(digits) % 3
	if lead > 0 {
		b.WriteString(digits[:lead])
	}
	for i := lead; i < len(digits); i += 3 {
		if b.Len() > len(sign) {
			b.WriteByte('.')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

// FormatTokens liefert die deutsche Tausendertrennung: 1234567 -> "1.234.567".
func FormatTokens(value int) string {
	return groupThousands(strconv.Itoa(value))
}

// FormatUSD zeigt einen USD-Betrag mit deutschem Komma; gerundet wird erst hier
// (ROUND_HALF_UP auf Cent). nil (unbekannt) und 0 bleiben unterscheidbar:
// "unbekannt" gegenüber "0,00 $". Ab 0,01 $ mit zwei Nachkommastellen
// ("3,17 $"), darunter "< 0,01 $".
func FormatUSD(value *big.Rat) string {
	if value == nil {
		return CostUnknownLabel
	}
	if value.Sign() <= 0 {
		return zeroUSD
	}
	if value.Cmp(cent) < 0 {
		return "< 0,01 $"
	}
	// ROUND_HALF_UP bei positivem Betrag: floor(value * 100 + 1/2).
	scaled := new(big.Rat).Mul(value, big.NewRat(100, 1))
	scaled.Add(scaled, big.NewRat(1, 2))
	cents := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	whole, frac := new(big.Int).QuoRem(cents, big.NewInt(100), new(big.Int))
	fracText := strconv.FormatInt(frac.Int64(), 10)
	if len(fracText) < 2 {
		fracText = "0" + fracText
	}
	return groupThousands(whole.String()) + "," + fracText + " $"
}

// FormatCostTotal zeigt die Summe als Untergrenze ("≥ 3,17 $"), wenn
// bepreiste und unbepreiste Aufrufe gemischt sind. Ohne bepreisten Aufruf
// (total == nil) steht "unbekannt", nie 0.
func FormatCostTotal(total *big.Rat, uncostedCalls int) string {
	if total == nil {
		return CostUnknownLabel
	}
	if uncostedCalls > 0 {
		shown := FormatUSD(total)
		if total.Sign() > 0 && total.Cmp(cent) < 0 {
			shown = zeroUSD
		}
		return "≥ " + shown
	}
	return FormatUSD(total)
}

package usage

import (
	"math/big"
	"strings"
	"testing"
)

func TestShippedPriceTableLoadsAndResolves(t *testing.T) {
	tbl, err := GetPriceTable()
	if err != nil {
		t.Fatalf("GetPriceTable() Fehler: %v", err)
	}
	if tbl.SchemaVersion != PricesSchemaVersion {
		t.Fatalf("SchemaVersion = %d, erwartet %d", tbl.SchemaVersion, PricesSchemaVersion)
	}
	if len(tbl.Models) == 0 {
		t.Fatal("Preistabelle enthält keine Modelle")
	}

	// DSWF-2-Modelle & aktuelle Modelle
	for _, name := range []string{
		"claude-haiku-5-5",
		"claude-sonnet-5-5",
		"claude-opus-5-5",
		"gpt-6-sol",
		"claude-sonnet-4-5",
		"openrouter/anthropic/claude-sonnet-4-5",
		"openai/gpt-4o",
		"kimi-k2-0905-preview",
		"deepseek-chat",
	} {
		if m := tbl.Resolve(name); m == nil {
			t.Errorf("Modell %q nicht aufgelöst", name)
		}
	}

	// :free darf niemals auf bezahltes Modell gemappt werden
	for _, freeName := range []string{
		"openrouter/anthropic/claude-sonnet-4-5:free",
		"deepseek/deepseek-chat:free",
		"some-model:FREE",
	} {
		if m := tbl.Resolve(freeName); m != nil {
			t.Errorf(":free-Modell %q darf nicht auf bezahltes Modell %q aufgelöst werden", freeName, m.ID)
		}
	}
}

func TestDecimalPreservesTrailingZerosAndRoundsHalfEven(t *testing.T) {
	d, ok := ParseDecimal("0.10")
	if !ok {
		t.Fatal("ParseDecimal(\"0.10\") fehlgeschlagen")
	}
	if d.Coefficient().Int64() != 10 || d.Exponent() != -2 {
		t.Fatalf("0.10 -> (%v, %d), erwartet (10, -2)", d.Coefficient(), d.Exponent())
	}

	// 28 signifikante Stellen + ROUND_HALF_EVEN
	a, _ := ParseDecimal("1.0000000000000000000000000005") // 28 Stellen + .5 am Ende
	b, _ := ParseDecimal("1")
	sum := a.Mul(b)
	// Letzte Ziffer ist 0 (gerade) -> ROUND_HALF_EVEN rundet auf ...000 statt ...001
	if got := DecimalToStr(sum.Rat()); got != "1" {
		t.Fatalf("ROUND_HALF_EVEN unerwartet: %q", got)
	}
}

func TestComputeCostExactPartsAndFallback(t *testing.T) {
	tbl, err := GetPriceTable()
	if err != nil {
		t.Fatal(err)
	}
	on := Date{Year: 2026, Month: 12, Day: 17}

	// claude-haiku-5-5 short: input=0.10, cache_read=0.01, cache_write_short=0.125, cache_write_long=0.20, output=0.50
	res, err := ComputeCost(TokenUsage{
		Model:           "claude-haiku-5-5",
		InputUncached:   1_000_000,
		CacheRead:       500_000,
		CacheWriteShort: 200_000,
		CacheWriteLong:  100_000,
		Output:          100_000,
		MaxRequestInput: 50_000,
	}, tbl, on)
	if err != nil {
		t.Fatalf("ComputeCost Fehler: %v", err)
	}
	if res.USD == nil {
		t.Fatal("ComputeCost USD == nil")
	}
	// 0.10 + 0.005 + (0.025 + 0.02) + 0.05 = 0.20
	if got := DecimalToStr(res.USD); got != "0.2" {
		t.Fatalf("ComputeCost USD = %q, erwartet \"0.2\"", got)
	}
	if res.PriceRef != "claude-haiku-5-5@2026-01-01/standard/short" {
		t.Fatalf("PriceRef = %q", res.PriceRef)
	}

	// Long-Context-Schwelle strikt > 100000
	resLong, err := ComputeCost(TokenUsage{
		Model:           "claude-haiku-5-5",
		InputUncached:   1_000_000,
		MaxRequestInput: 100_001,
	}, tbl, on)
	if err != nil {
		t.Fatal(err)
	}
	if resLong.PriceRef != "claude-haiku-5-5@2026-01-01/standard/long" {
		t.Fatalf("Long PriceRef = %q", resLong.PriceRef)
	}
	if got := DecimalToStr(resLong.USD); got != "0.5" {
		t.Fatalf("Long USD = %q, erwartet \"0.5\"", got)
	}

	// Unbekanntes Modell ohne ReportedCostUSD -> USD == nil (nie 0)
	resUnknown, err := ComputeCost(TokenUsage{
		Model:         "nonexistent-model-xyz",
		InputUncached: 1000,
	}, tbl, on)
	if err != nil {
		t.Fatal(err)
	}
	if resUnknown.USD != nil || resUnknown.Reason != ReasonUnknownModel {
		t.Fatalf("Unbekanntes Modell unerwartet: %+v", resUnknown)
	}

	// Unbekanntes Modell MIT ReportedCostUSD -> Fallback genutzt
	rep := 0.1234
	resFallback, err := ComputeCost(TokenUsage{
		Model:           "nonexistent-model-xyz",
		InputUncached:   1000,
		ReportedCostUSD: &rep,
	}, tbl, on)
	if err != nil {
		t.Fatal(err)
	}
	if resFallback.USD == nil || DecimalToStr(resFallback.USD) != "0.1234" {
		t.Fatalf("Fallback ReportedCostUSD unerwartet: %+v", resFallback)
	}

	// Bekanntes Modell bevorzugt Preistabelle gegenüber ReportedCostUSD
	wrongRep := 99.0
	resTableWins, err := ComputeCost(TokenUsage{
		Model:           "claude-haiku-5-5",
		InputUncached:   1_000_000,
		ReportedCostUSD: &wrongRep,
	}, tbl, on)
	if err != nil {
		t.Fatal(err)
	}
	if DecimalToStr(resTableWins.USD) != "0.1" {
		t.Fatalf("Preistabelle muss Vorrang vor ReportedCostUSD haben, bekam %q", DecimalToStr(resTableWins.USD))
	}
}

func TestFormatUSDAndFormatCostTotal(t *testing.T) {
	if got := FormatUSD(nil); got != "unbekannt" {
		t.Fatalf("nil -> %q, erwartet unbekannt", got)
	}
	if got := FormatUSD(big.NewRat(0, 1)); got != "0,00 $" {
		t.Fatalf("0 -> %q", got)
	}
	if got := FormatUSD(big.NewRat(1, 200)); got != "< 0,01 $" {
		t.Fatalf("0.005 -> %q", got)
	}
	// ROUND_HALF_UP: 0.015 -> 0,02 $
	if got := FormatUSD(big.NewRat(15, 1000)); got != "0,02 $" {
		t.Fatalf("0.015 -> %q", got)
	}
	if got := FormatUSD(big.NewRat(1234567, 1000)); got != "1.234,57 $" {
		t.Fatalf("1234.567 -> %q", got)
	}
	if got := FormatCostTotal(nil, 1); got != "unbekannt" {
		t.Fatalf("nil + uncosted -> %q", got)
	}
	if got := FormatCostTotal(big.NewRat(1, 200), 1); got != "≥ 0,00 $" {
		t.Fatalf("0.005 + uncosted -> %q", got)
	}
	if got := FormatCostTotal(big.NewRat(158, 100), 1); got != "≥ 1,58 $" {
		t.Fatalf("1.58 + uncosted -> %q", got)
	}
	if got := groupThousands("1234567"); got != "1.234.567" {
		t.Fatalf("groupThousands -> %q", got)
	}
}

func TestApplyConfigOverridesAndValidation(t *testing.T) {
	tbl, err := GetPriceTable()
	if err != nil {
		t.Fatal(err)
	}

	overridden, err := ApplyConfigOverrides(tbl, map[string]any{
		"my-local-custom-model": map[string]any{
			"input":  2.5,
			"output": 5.0,
		},
	})
	if err != nil {
		t.Fatalf("ApplyConfigOverrides Fehler: %v", err)
	}
	res, err := ComputeCost(TokenUsage{
		Model:         "my-local-custom-model",
		InputUncached: 1_000_000,
		Output:        1_000_000,
	}, overridden, Date{Year: 2026, Month: 12, Day: 17})
	if err != nil {
		t.Fatal(err)
	}
	if res.USD == nil || DecimalToStr(res.USD) != "7.5" {
		t.Fatalf("Override-Kosten = %v", res.USD)
	}

	// Ungültiges JSON / unbekannter Schlüssel wird abgelehnt
	if _, err := LoadPriceTableJSON([]byte(`{"schema_version": 1, "models": [], "extra": 1}`)); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("Unbekannter Schlüssel hätte abgelehnt werden müssen: %v", err)
	}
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

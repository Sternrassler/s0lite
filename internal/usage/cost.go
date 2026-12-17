package usage

import (
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Gründe, warum kein Betrag berechnet werden kann.
const (
	ReasonUnknownModel = "unknown_model"
	ReasonNoPrice      = "no_price_for_date"
)

// CostPartKinds sind die Teile einer Kostenaufteilung in Referenzreihenfolge.
var CostPartKinds = []string{"input", "cache_read", "cache_write", "output"}

// TokenUsage beschreibt die normalisierten Token-Zähler eines LLM-Aufrufs für
// die Kostenrechnung.
type TokenUsage struct {
	InputUncached         int
	CacheRead             int
	CacheWriteShort       int
	CacheWriteLong        int
	CacheWriteUnspecified int
	Output                int
	Reasoning             int
	MaxRequestInput       int
	ServiceMode           string
	Model                 string
	ReportedCostUSD       *float64
}

// CostPart ist ein benannter Kostenanteil (input, cache_read, cache_write, output).
type CostPart struct {
	Name string
	USD  *big.Rat
}

// CostResult sind die Kosten eines Aufrufs in USD (USD == nil: unbekannt)
// samt Preisreferenz und Aufteilung.
type CostResult struct {
	USD                 *big.Rat
	USDDec              Decimal
	PriceRef            string
	PricesSchemaVersion int
	Reason              string
	Parts               []CostPart
}

func unknownCost(reason string) CostResult {
	return CostResult{PricesSchemaVersion: PricesSchemaVersion, Reason: reason}
}

func priceRef(modelID string, entry *PriceEntry) string {
	return modelID + "@" + entry.ValidFrom.String() + "/" + entry.ServiceMode + "/" + entry.Context
}

func tokensTimes(tokens int, price Decimal) Decimal {
	return NewDecimal(int64(tokens), 0).Mul(price).Scaleb(-6)
}

func normalizeServiceMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "fast":
		return "fast"
	case "batch":
		return "batch"
	default:
		return "standard"
	}
}

func fallbackReportedCost(reported *float64, schemaVersion int, reason string) CostResult {
	if reported == nil || math.IsNaN(*reported) || math.IsInf(*reported, 0) || *reported < 0 {
		return unknownCost(reason)
	}
	text := strconv.FormatFloat(*reported, 'g', -1, 64)
	dec, ok := ParseDecimal(text)
	if !ok {
		return unknownCost(reason)
	}
	return CostResult{
		USD:                 dec.Rat(),
		USDDec:              dec,
		PriceRef:            "reported",
		PricesSchemaVersion: schemaVersion,
	}
}

// ComputeCost berechnet die Kosten eines LLM-Aufrufs in USD. Bei table == nil
// wird die eingebettete Tabelle (GetPriceTable) geladen. Fehlt ein Eintrag in der
// Preistabelle, greift nachrangig use.ReportedCostUSD; ist beides nicht vorhanden,
// ist CostResult.USD == nil (unbekannt, nie 0).
func ComputeCost(use TokenUsage, table *PriceTable, on Date) (CostResult, error) {
	if table == nil {
		shipped, err := GetPriceTable()
		if err != nil {
			return CostResult{}, err
		}
		table = shipped
	}
	if on.Year == 0 {
		now := time.Now().UTC()
		on = Date{Year: now.Year(), Month: int(now.Month()), Day: now.Day()}
	}

	var priced *ModelPrices
	if name := pyStrip(use.Model); name != "" {
		priced = table.Resolve(name)
	}
	if priced == nil {
		return fallbackReportedCost(use.ReportedCostUSD, table.SchemaVersion, ReasonUnknownModel), nil
	}

	mode := normalizeServiceMode(use.ServiceMode)
	ctxKind := priced.ContextFor(use.MaxRequestInput)
	entry := priced.EntryAt(mode, ctxKind, on)
	if entry == nil {
		return fallbackReportedCost(use.ReportedCostUSD, table.SchemaVersion, ReasonNoPrice), nil
	}

	cacheWriteShortTokens := new(big.Int).Add(
		big.NewInt(int64(use.CacheWriteShort)),
		big.NewInt(int64(use.CacheWriteUnspecified)),
	)
	price := entry.decimals()
	cacheWrite := DecimalFromInt(cacheWriteShortTokens).Mul(price[2]).
		Add(NewDecimal(int64(use.CacheWriteLong), 0).Mul(price[3])).Scaleb(-6)
	partDecimals := [4]Decimal{
		tokensTimes(use.InputUncached, price[0]),
		tokensTimes(use.CacheRead, price[1]),
		cacheWrite,
		tokensTimes(use.Output, price[4]),
	}
	parts := make([]CostPart, len(CostPartKinds))
	total := Decimal{}
	for i, kind := range CostPartKinds {
		parts[i] = CostPart{Name: kind, USD: partDecimals[i].Rat()}
		total = total.Add(partDecimals[i])
	}
	return CostResult{
		USD:                 total.Rat(),
		USDDec:              total,
		PriceRef:            priceRef(priced.ID, entry),
		PricesSchemaVersion: table.SchemaVersion,
		Parts:               parts,
	}, nil
}

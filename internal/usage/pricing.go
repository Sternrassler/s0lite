package usage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/assets"
)

// PricesSchemaVersion ist die unterstützte schema_version der Preistabelle.
const PricesSchemaVersion = 1

// ServiceModes sind die erlaubten service_mode-Werte.
var ServiceModes = []string{"standard", "fast", "batch"}

// Contexts sind die erlaubten Kontextstufen.
var Contexts = []string{"short", "long"}

// PriceFields sind die Preisfelder eines Eintrags (USD pro 1 Mio. Tokens).
var PriceFields = []string{"input", "cache_read", "cache_write_short", "cache_write_long", "output"}

var (
	topKeys       = []string{"schema_version", "models"}
	modelRequired = []string{"id", "provider", "source_url", "retrieved_at", "prices"}
	modelKeys     = append(append([]string{}, modelRequired...), "aliases", "long_context_threshold")
	priceRequired = append([]string{"valid_from", "service_mode", "context"}, PriceFields...)
)

// Date ist ein Kalenderdatum ohne Zeitzone (YYYY-MM-DD).
type Date struct {
	Year  int
	Month int
	Day   int
}

// NewDate liefert das Datum und ob es ein gültiges Kalenderdatum ist (Jahr 1..9999).
func NewDate(year, month, day int) (Date, bool) {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return Date{}, false
	}
	if day > daysIn(year, month) {
		return Date{}, false
	}
	return Date{Year: year, Month: month, Day: day}, true
}

func daysIn(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// Compare liefert -1, 0 oder 1.
func (d Date) Compare(o Date) int {
	switch {
	case d.Year != o.Year:
		return cmpInt(d.Year, o.Year)
	case d.Month != o.Month:
		return cmpInt(d.Month, o.Month)
	}
	return cmpInt(d.Day, o.Day)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// String liefert die ISO-Form YYYY-MM-DD.
func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
}

// PriceEntry ist ein Preissatz (USD pro 1 Mio. Tokens), gültig ab ValidFrom (inklusiv).
type PriceEntry struct {
	ValidFrom       Date
	ServiceMode     string
	Context         string
	Input           *big.Rat
	CacheRead       *big.Rat
	CacheWriteShort *big.Rat
	CacheWriteLong  *big.Rat
	Output          *big.Rat

	literals *[5]Decimal
}

func (e *PriceEntry) decimals() [5]Decimal {
	if e.literals != nil {
		return *e.literals
	}
	rats := [5]*big.Rat{e.Input, e.CacheRead, e.CacheWriteShort, e.CacheWriteLong, e.Output}
	var out [5]Decimal
	for i, r := range rats {
		out[i] = DecimalFromRat(r)
	}
	return out
}

func (e PriceEntry) clone() PriceEntry {
	cp := e
	if e.Input != nil {
		cp.Input = new(big.Rat).Set(e.Input)
	}
	if e.CacheRead != nil {
		cp.CacheRead = new(big.Rat).Set(e.CacheRead)
	}
	if e.CacheWriteShort != nil {
		cp.CacheWriteShort = new(big.Rat).Set(e.CacheWriteShort)
	}
	if e.CacheWriteLong != nil {
		cp.CacheWriteLong = new(big.Rat).Set(e.CacheWriteLong)
	}
	if e.Output != nil {
		cp.Output = new(big.Rat).Set(e.Output)
	}
	if e.literals != nil {
		lits := *e.literals
		cp.literals = &lits
	}
	return cp
}

// ModelPrices sind Preise, Quelle und Aliase eines Modells.
type ModelPrices struct {
	ID                   string
	Provider             string
	Aliases              []string
	SourceURL            string
	RetrievedAt          Date
	LongContextThreshold *int64
	Prices               []PriceEntry
}

func (m *ModelPrices) clone() *ModelPrices {
	if m == nil {
		return nil
	}
	cp := &ModelPrices{
		ID:          m.ID,
		Provider:    m.Provider,
		Aliases:     append([]string(nil), m.Aliases...),
		SourceURL:   m.SourceURL,
		RetrievedAt: m.RetrievedAt,
		Prices:      make([]PriceEntry, len(m.Prices)),
	}
	if m.LongContextThreshold != nil {
		v := *m.LongContextThreshold
		cp.LongContextThreshold = &v
	}
	for i, p := range m.Prices {
		cp.Prices[i] = p.clone()
	}
	return cp
}

// ContextFor liefert "long", wenn maxRequestInput die Schwelle strikt
// überschreitet, sonst "short" (ohne Schwelle immer "short").
func (m *ModelPrices) ContextFor(maxRequestInput int) string {
	if m.LongContextThreshold != nil && int64(maxRequestInput) > *m.LongContextThreshold {
		return "long"
	}
	return "short"
}

// EntryAt liefert den zu on gültigen Eintrag (spätestes ValidFrom <= on) für
// Modus und Kontext oder nil.
func (m *ModelPrices) EntryAt(serviceMode, context string, on Date) *PriceEntry {
	var best *PriceEntry
	for i := range m.Prices {
		e := &m.Prices[i]
		if e.ServiceMode != serviceMode || e.Context != context {
			continue
		}
		if e.ValidFrom.Compare(on) <= 0 && (best == nil || e.ValidFrom.Compare(best.ValidFrom) > 0) {
			best = e
		}
	}
	return best
}

// PriceTable ist die geladene und validierte Preistabelle.
type PriceTable struct {
	SchemaVersion int
	Models        []*ModelPrices
	index         map[string]*ModelPrices
}

// Clone liefert eine tiefe Kopie der Preistabelle.
func (t *PriceTable) Clone() *PriceTable {
	if t == nil {
		return nil
	}
	cp := &PriceTable{
		SchemaVersion: t.SchemaVersion,
		Models:        make([]*ModelPrices, 0, len(t.Models)),
		index:         make(map[string]*ModelPrices, len(t.index)),
	}
	for _, m := range t.Models {
		mc := m.clone()
		cp.Models = append(cp.Models, mc)
		for _, name := range append([]string{mc.ID}, mc.Aliases...) {
			cp.index[name] = mc
		}
	}
	return cp
}

// Resolve löst eine Modell-ID oder einen Alias auf das Modell auf:
//  1. Exakter Treffer (nach Trim)
//  2. Antigravity Effort-Suffix (-low/-medium/-high/-xhigh)
//  3. Suffix nach letztem '/' (z. B. openrouter/anthropic/claude-sonnet-4-5),
//     sofern der Name nicht auf ':free' endet (nie kostenlos auf bezahlt mappen).
func (t *PriceTable) Resolve(name string) *ModelPrices {
	if t == nil {
		return nil
	}
	trimmed := pyStrip(name)
	if trimmed == "" {
		return nil
	}
	if m := t.index[trimmed]; m != nil {
		return m
	}
	if m := t.resolveAntigravity(trimmed); m != nil {
		return m
	}
	if strings.HasSuffix(strings.ToLower(trimmed), ":free") {
		return nil
	}
	if slash := strings.LastIndexByte(trimmed, '/'); slash >= 0 && slash+1 < len(trimmed) {
		suffix := pyStrip(trimmed[slash+1:])
		if suffix == "" || strings.HasSuffix(strings.ToLower(suffix), ":free") {
			return nil
		}
		if m := t.index[suffix]; m != nil {
			return m
		}
		if m := t.resolveAntigravity(suffix); m != nil {
			return m
		}
	}
	return nil
}

func (t *PriceTable) resolveAntigravity(name string) *ModelPrices {
	for _, suffix := range []string{"-low", "-medium", "-high", "-xhigh"} {
		if base, ok := strings.CutSuffix(name, suffix); ok {
			if m := t.index[base]; m != nil && m.Provider == "antigravity" {
				return m
			}
		}
	}
	return nil
}

func priceFail(format string, args ...any) error {
	return fmt.Errorf("Preistabelle ungültig: "+format, args...)
}

func inList(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func rejectUnknown(raw map[string]any, allowed []string, where string) error {
	var unknown []string
	for key := range raw {
		if !inList(allowed, key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return priceFail("unbekannter Schlüssel in %s: %s", where, strings.Join(unknown, ", "))
	}
	return nil
}

func requireKeys(raw map[string]any, keys []string, where string) error {
	for _, key := range keys {
		if _, ok := raw[key]; !ok {
			return priceFail("Pflichtfeld '%s' fehlt in %s", key, where)
		}
	}
	return nil
}

func parsePriceStr(value any, key, where string) (string, error) {
	s, ok := value.(string)
	if !ok || pyStrip(s) == "" {
		return "", priceFail("'%s' in %s muss ein nicht leerer String sein", key, where)
	}
	return pyStrip(s), nil
}

func asciiDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func parseISODate(s string) (Date, bool) {
	var ys, ms, ds string
	switch len(s) {
	case 7, 8, 10:
		if date, isWeek, ok := parseISOWeekDate(s); isWeek {
			return date, ok
		}
	}
	switch len(s) {
	case 10:
		if s[4] != '-' || s[7] != '-' {
			return Date{}, false
		}
		ys, ms, ds = s[0:4], s[5:7], s[8:10]
	case 8:
		ys, ms, ds = s[0:4], s[4:6], s[6:8]
	default:
		return Date{}, false
	}
	y, ok1 := asciiDigits(ys)
	m, ok2 := asciiDigits(ms)
	d, ok3 := asciiDigits(ds)
	if !ok1 || !ok2 || !ok3 {
		return Date{}, false
	}
	return NewDate(y, m, d)
}

func parseISOWeekDate(s string) (date Date, isWeek, ok bool) {
	if len(s) < 7 {
		return Date{}, false, false
	}
	pos := 4
	hasSep := s[4] == '-'
	if hasSep {
		pos = 5
	}
	if s[pos] != 'W' {
		return Date{}, false, false
	}
	year, yok := asciiDigits(s[0:4])
	if !yok || pos+3 > len(s) {
		return Date{}, true, false
	}
	week, wok := asciiDigits(s[pos+1 : pos+3])
	if !wok {
		return Date{}, true, false
	}
	p := pos + 3
	day := 1
	if p < len(s) {
		if hasSep {
			if s[p] != '-' {
				return Date{}, true, false
			}
			p++
		}
		if p+1 != len(s) {
			return Date{}, true, false
		}
		d, dok := asciiDigits(s[p : p+1])
		if !dok {
			return Date{}, true, false
		}
		day = d
	}
	if year < 1 || week < 1 || week > 53 || day < 1 || day > 7 {
		return Date{}, true, false
	}
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	monday := (int(jan4.Weekday()) + 6) % 7
	d := jan4.AddDate(0, 0, -monday+(week-1)*7+day-1)
	if week == 53 {
		if iy, iw := d.ISOWeek(); iy != year || iw != 53 {
			return Date{}, true, false
		}
	}
	date, ok = NewDate(d.Year(), int(d.Month()), d.Day())
	return date, true, ok
}

func parsePriceDate(value any, key, where string) (Date, error) {
	s, ok := value.(string)
	if !ok {
		return Date{}, priceFail("'%s' in %s muss ein Datum (YYYY-MM-DD) sein", key, where)
	}
	if date, ok := parseISODate(pyStrip(s)); ok {
		return date, nil
	}
	return Date{}, priceFail("'%s' in %s ist kein gültiges Datum (YYYY-MM-DD)", key, where)
}

func parsePriceLiteral(value any, key, where string) (*big.Rat, Decimal, error) {
	var rawText string
	switch t := value.(type) {
	case json.Number:
		rawText = t.String()
	case string:
		rawText = pyStrip(t)
	case int:
		rawText = strconv.Itoa(t)
	case int64:
		rawText = strconv.FormatInt(t, 10)
	case float64:
		rawText = strconv.FormatFloat(t, 'g', -1, 64)
	default:
		return nil, Decimal{}, priceFail("'%s' in %s muss eine Zahl sein", key, where)
	}
	rat := ParseDecimalText(rawText)
	if rat == nil || rat.Sign() < 0 {
		return nil, Decimal{}, priceFail("'%s' in %s muss eine endliche Zahl >= 0 sein", key, where)
	}
	dec, ok := ParseDecimal(rawText)
	if !ok {
		dec = DecimalFromRat(rat)
	}
	return rat, dec, nil
}

func parseThresholdInt(value any, key, where string) (int64, error) {
	switch t := value.(type) {
	case json.Number:
		n, err := strconv.ParseInt(t.String(), 10, 64)
		if err != nil || n < 1 {
			return 0, priceFail("'%s' in %s muss eine Ganzzahl >= 1 sein", key, where)
		}
		return n, nil
	case int:
		if t < 1 {
			return 0, priceFail("'%s' in %s muss eine Ganzzahl >= 1 sein", key, where)
		}
		return int64(t), nil
	case int64:
		if t < 1 {
			return 0, priceFail("'%s' in %s muss eine Ganzzahl >= 1 sein", key, where)
		}
		return t, nil
	case float64:
		n := int64(t)
		if float64(n) != t || n < 1 {
			return 0, priceFail("'%s' in %s muss eine Ganzzahl >= 1 sein", key, where)
		}
		return n, nil
	default:
		return 0, priceFail("'%s' in %s muss eine Ganzzahl >= 1 sein", key, where)
	}
}

func parsePriceEntry(rawAny any, where string) (PriceEntry, error) {
	raw, ok := rawAny.(map[string]any)
	if !ok || raw == nil {
		return PriceEntry{}, priceFail("%s muss ein Objekt sein", where)
	}
	if err := rejectUnknown(raw, priceRequired, where); err != nil {
		return PriceEntry{}, err
	}
	if err := requireKeys(raw, priceRequired, where); err != nil {
		return PriceEntry{}, err
	}
	mode, ok := raw["service_mode"].(string)
	if !ok || !inList(ServiceModes, mode) {
		return PriceEntry{}, priceFail("ungültiger service_mode in %s", where)
	}
	ctxName, ok := raw["context"].(string)
	if !ok || !inList(Contexts, ctxName) {
		return PriceEntry{}, priceFail("ungültiger context in %s", where)
	}
	entry := PriceEntry{ServiceMode: mode, Context: ctxName}
	var err error
	if entry.ValidFrom, err = parsePriceDate(raw["valid_from"], "valid_from", where); err != nil {
		return PriceEntry{}, err
	}
	var lits [5]Decimal
	targets := []**big.Rat{&entry.Input, &entry.CacheRead, &entry.CacheWriteShort, &entry.CacheWriteLong, &entry.Output}
	for i, field := range PriceFields {
		r, dec, perr := parsePriceLiteral(raw[field], field, where)
		if perr != nil {
			return PriceEntry{}, perr
		}
		*targets[i] = r
		lits[i] = dec
	}
	entry.literals = &lits
	return entry, nil
}

type periodKey struct {
	mode, context string
	from          Date
}

func parseModel(rawAny any, position int) (*ModelPrices, error) {
	where := fmt.Sprintf("models[%d]", position)
	raw, ok := rawAny.(map[string]any)
	if !ok || raw == nil {
		return nil, priceFail("%s muss ein Objekt sein", where)
	}
	if err := rejectUnknown(raw, modelKeys, where); err != nil {
		return nil, err
	}
	if err := requireKeys(raw, modelRequired, where); err != nil {
		return nil, err
	}
	id, err := parsePriceStr(raw["id"], "id", where)
	if err != nil {
		return nil, err
	}
	where = fmt.Sprintf("Modell '%s'", id)
	m := &ModelPrices{ID: id}
	if m.Provider, err = parsePriceStr(raw["provider"], "provider", where); err != nil {
		return nil, err
	}
	if m.SourceURL, err = parsePriceStr(raw["source_url"], "source_url", where); err != nil {
		return nil, err
	}
	if m.RetrievedAt, err = parsePriceDate(raw["retrieved_at"], "retrieved_at", where); err != nil {
		return nil, err
	}

	m.Aliases = []string{}
	if rawAliases, present := raw["aliases"]; present {
		list, isList := rawAliases.([]any)
		if !isList {
			return nil, priceFail("'aliases' in %s muss eine Liste sein", where)
		}
		for _, item := range list {
			alias, aerr := parsePriceStr(item, "aliases", where)
			if aerr != nil {
				return nil, aerr
			}
			m.Aliases = append(m.Aliases, alias)
		}
	}

	if thresholdRaw, present := raw["long_context_threshold"]; present {
		n, terr := parseThresholdInt(thresholdRaw, "long_context_threshold", where)
		if terr != nil {
			return nil, terr
		}
		m.LongContextThreshold = &n
	}

	rawPrices, isList := raw["prices"].([]any)
	if !isList || len(rawPrices) == 0 {
		return nil, priceFail("'prices' in %s muss eine nicht leere Liste sein", where)
	}
	entries := make([]PriceEntry, 0, len(rawPrices))
	for idx, item := range rawPrices {
		entry, eerr := parsePriceEntry(item, fmt.Sprintf("%s.prices[%d]", where, idx))
		if eerr != nil {
			return nil, eerr
		}
		entries = append(entries, entry)
	}
	seen := map[periodKey]bool{}
	for _, entry := range entries {
		if entry.Context == "long" && m.LongContextThreshold == nil {
			return nil, priceFail("%s hat long-Preise, aber keine long_context_threshold", where)
		}
		key := periodKey{entry.ServiceMode, entry.Context, entry.ValidFrom}
		if seen[key] {
			return nil, priceFail("%s: überlappende/doppelte Preise für %s/%s ab %s",
				where, entry.ServiceMode, entry.Context, entry.ValidFrom.String())
		}
		seen[key] = true
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.ServiceMode != b.ServiceMode {
			return a.ServiceMode < b.ServiceMode
		}
		if a.Context != b.Context {
			return a.Context < b.Context
		}
		return a.ValidFrom.Compare(b.ValidFrom) < 0
	})
	m.Prices = entries
	return m, nil
}

// LoadPriceTableJSON lädt und validiert eine Preistabelle aus JSON-Bytes.
// Zahlen werden über json.Decoder.UseNumber() exakt als Dezimalliterale gelesen.
func LoadPriceTableJSON(data []byte) (*PriceTable, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, priceFail("JSON nicht lesbar (%s)", err.Error())
	}
	if raw == nil {
		raw = map[string]any{}
	}
	if err := rejectUnknown(raw, topKeys, "der Tabelle"); err != nil {
		return nil, err
	}
	if err := requireKeys(raw, topKeys, "der Tabelle"); err != nil {
		return nil, err
	}
	versionOK := false
	switch v := raw["schema_version"].(type) {
	case json.Number:
		if n, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
			versionOK = n == PricesSchemaVersion
		} else if r := ParseDecimalText(v.String()); r != nil {
			versionOK = r.Cmp(big.NewRat(PricesSchemaVersion, 1)) == 0
		}
	case float64:
		versionOK = v == PricesSchemaVersion
	}
	if !versionOK {
		return nil, priceFail("schema_version muss %d sein", PricesSchemaVersion)
	}
	rawModels, isList := raw["models"].([]any)
	if !isList || len(rawModels) == 0 {
		return nil, priceFail("'models' muss eine nicht leere Liste sein")
	}
	table := &PriceTable{SchemaVersion: PricesSchemaVersion, index: map[string]*ModelPrices{}}
	for idx, item := range rawModels {
		m, err := parseModel(item, idx)
		if err != nil {
			return nil, err
		}
		table.Models = append(table.Models, m)
	}
	if err := table.rebuildIndex(); err != nil {
		return nil, err
	}
	return table, nil
}

func (t *PriceTable) rebuildIndex() error {
	idx := make(map[string]*ModelPrices, len(t.Models)*2)
	for _, m := range t.Models {
		for _, name := range append([]string{m.ID}, m.Aliases...) {
			if _, dup := idx[name]; dup {
				kind := "Alias"
				if name == m.ID && !inList(m.Aliases, name) {
					kind = "Modell-ID"
				}
				return priceFail("doppelte(r) %s '%s'", kind, name)
			}
			idx[name] = m
		}
	}
	t.index = idx
	return nil
}

func (t *PriceTable) upsertModel(m *ModelPrices) {
	for i, existing := range t.Models {
		if existing.ID == m.ID {
			t.Models[i] = m
			return
		}
	}
	t.Models = append(t.Models, m)
}

// ApplyConfigOverrides wendet optionale Preis-Overrides aus core.Config ("pricing")
// auf eine Kopie von base an. Unterstützt werden:
//   - {"models": [...]} mit vollständigen Modell-Einträgen
//   - {"<model-id>": {"input": ..., "cache_read": ..., "cache_write_short": ..., "cache_write_long": ..., "output": ...}}
func ApplyConfigOverrides(base *PriceTable, raw any) (*PriceTable, error) {
	if raw == nil {
		return base, nil
	}
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return base, nil
	}
	var out *PriceTable
	if base != nil {
		out = base.Clone()
	} else {
		out = &PriceTable{SchemaVersion: PricesSchemaVersion, index: map[string]*ModelPrices{}}
	}

	if rawModels, ok := m["models"].([]any); ok {
		for idx, item := range rawModels {
			parsed, err := parseModel(item, idx)
			if err != nil {
				return nil, err
			}
			out.upsertModel(parsed)
		}
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		if k == "models" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, modelID := range keys {
		spec, ok := m[modelID].(map[string]any)
		if !ok || spec == nil {
			continue
		}
		entryMap := map[string]any{
			"valid_from":        "1970-01-01",
			"service_mode":      "standard",
			"context":           "short",
			"input":             0,
			"cache_read":        0,
			"cache_write_short": 0,
			"cache_write_long":  0,
			"output":            0,
		}
		for _, field := range []string{"valid_from", "service_mode", "context", "input", "cache_read", "cache_write_short", "cache_write_long", "output"} {
			if v, exists := spec[field]; exists {
				entryMap[field] = v
			}
		}
		entry, err := parsePriceEntry(entryMap, "pricing."+modelID)
		if err != nil {
			return nil, err
		}
		providerName := "custom"
		if p, ok := spec["provider"].(string); ok && pyStrip(p) != "" {
			providerName = pyStrip(p)
		}
		out.upsertModel(&ModelPrices{
			ID:          pyStrip(modelID),
			Provider:    providerName,
			Aliases:     []string{},
			SourceURL:   "config",
			RetrievedAt: Date{Year: 2026, Month: 1, Day: 1},
			Prices:      []PriceEntry{entry},
		})
	}
	if err := out.rebuildIndex(); err != nil {
		return nil, err
	}
	return out, nil
}

var (
	shippedMu         sync.Mutex
	shippedTable      *PriceTable
	readShippedPrices = func() ([]byte, error) { return assets.FS.ReadFile("prices.json") }
)

// GetPriceTable liefert die eingebettete prices.json (einmal geladen, dann gecacht).
// Ein Ladefehler wird nicht gecacht, sodass ein erneuter Aufruf es wieder versucht.
func GetPriceTable() (*PriceTable, error) {
	shippedMu.Lock()
	defer shippedMu.Unlock()
	if shippedTable != nil {
		return shippedTable, nil
	}
	data, err := readShippedPrices()
	if err != nil {
		return nil, err
	}
	table, err := LoadPriceTableJSON(data)
	if err != nil {
		return nil, err
	}
	shippedTable = table
	return table, nil
}

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/tools"
)

type loopBreakerDecision int

const (
	loopBreakerAllow loopBreakerDecision = iota
	loopBreakerShortCircuit
	loopBreakerAbort
)

// toolLoopBreaker überwacht aufeinanderfolgende identische Tool-Fehlaufrufe
// innerhalb eines einzelnen Turns (turn-lokal, deterministisch nach Indexreihenfolge).
type toolLoopBreaker struct {
	limit          int
	lastSig        string
	failCount      int
	shortCircuited bool
}

func newToolLoopBreaker(limit int) *toolLoopBreaker {
	if limit <= 0 {
		limit = 0
	}
	return &toolLoopBreaker{limit: limit}
}

func (a *Agent) maxRepeatedToolErrors() int {
	if a == nil {
		return DefaultMaxRepeatedToolErrors
	}
	if a.MaxRepeatedToolErrors < 0 {
		return 0
	}
	if a.MaxRepeatedToolErrors > 0 {
		return a.MaxRepeatedToolErrors
	}
	if cfg := a.config(); cfg != nil {
		if raw, ok := cfg.Get("agent", "maxRepeatedToolErrors"); ok && raw != nil {
			if n, valid := parseLoopBreakerLimit(raw); valid {
				if n <= 0 {
					return 0
				}
				return n
			}
		}
	}
	return DefaultMaxRepeatedToolErrors
}

func parseLoopBreakerLimit(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int32:
		return int(v), true
	case int64:
		if v > int64(math.MaxInt) || v < int64(math.MinInt) {
			return 0, false
		}
		return int(v), true
	case float64:
		return floatToExactInt(v)
	case float32:
		return floatToExactInt(float64(v))
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i > int64(math.MaxInt) || i < int64(math.MinInt) {
				return 0, false
			}
			return int(i), true
		}
		if f, err := v.Float64(); err == nil {
			return floatToExactInt(f)
		}
		return 0, false
	default:
		return 0, false
	}
}

func floatToExactInt(f float64) (int, bool) {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, false
	}
	// -float64(math.MinInt) ist 2^63 (bzw. 2^31) exakt darstellbar und bildet die exklusive Obergrenze.
	if f < float64(math.MinInt) || f >= -float64(math.MinInt) {
		return 0, false
	}
	return int(f), true
}

func canonicalArgs(rawArgs string) string {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return ""
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return trimmed
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return trimmed
	}
	encoded, err := json.Marshal(val)
	if err != nil {
		return trimmed
	}
	return string(encoded)
}

func toolCallSignature(toolName, rawArgs string) string {
	sum := sha256.Sum256([]byte(toolName + "\x00" + canonicalArgs(rawArgs)))
	return hex.EncodeToString(sum[:])
}

func repeatedToolCallLoopError(toolName string) error {
	if name := strings.TrimSpace(toolName); name != "" {
		return fmt.Errorf("%w (%s)", ErrRepeatedToolCallLoop, name)
	}
	return ErrRepeatedToolCallLoop
}

func (b *toolLoopBreaker) enabled() bool {
	return b != nil && b.limit > 0
}

func (b *toolLoopBreaker) shortCircuitResult() tools.Result {
	return tools.Result{
		Text: fmt.Sprintf(
			"Error: identical failing tool call repeated %d times in a row; do not retry the exact same arguments — inspect the error, adjust parameters, or report the blocker.",
			b.limit,
		),
		OK: tools.BoolPtr(false),
	}
}

func (b *toolLoopBreaker) reset() {
	b.lastSig = ""
	b.failCount = 0
	b.shortCircuited = false
}

// prepareBatch prüft alle Tool-Calls eines Batches vor tools.Run deterministisch in
// msg.ToolCalls-Indexreihenfolge und liefert Signaturen, Entscheidungen sowie den ersten Abort-Index (-1 ohne Abbruch).
//
// Bewusstes Parallelitätsverhalten: Nach jedem erlaubten Call wird die Vorab-Simulation
// zurückgesetzt, weil sein Laufzeit-Ergebnis erst nach tools.Run feststeht. Enthält ein
// paralleler Batch vor Erreichen des Limits mehrere identische Fehlaufrufe (z. B. [A, A]
// nach bereits 2 Fehlschlägen bei Limit 3), laufen alle erlaubten Calls dieses Batches
// noch regulär über tools.Run; recordResult zählt sie anschließend deterministisch in
// msg.ToolCalls-Indexreihenfolge (failCount kann dadurch einmalig über limit steigen),
// sodass der nächste identische Versuch kurzgeschlossen wird.
func (b *toolLoopBreaker) prepareBatch(calls []llm.ToolCall) (sigs []string, decisions []loopBreakerDecision, abortIndex int) {
	sigs = make([]string, len(calls))
	decisions = make([]loopBreakerDecision, len(calls))
	abortIndex = -1
	if !b.enabled() {
		return sigs, decisions, abortIndex
	}

	sim := *b
	for i, tc := range calls {
		sig := toolCallSignature(tc.Function.Name, tc.Function.Arguments)
		sigs[i] = sig

		if sim.lastSig != "" && sig == sim.lastSig && sim.failCount >= sim.limit {
			if sim.shortCircuited {
				decisions[i] = loopBreakerAbort
				abortIndex = i
				return sigs, decisions, abortIndex
			}
			decisions[i] = loopBreakerShortCircuit
			sim.shortCircuited = true
			continue
		}

		decisions[i] = loopBreakerAllow
		// Ein regulär ausgeführter Call bricht die Kurzschluss-Kette vorab, weil sein Laufzeit-Ergebnis erst nach tools.Run feststeht.
		sim.reset()
	}
	return sigs, decisions, abortIndex
}

func (b *toolLoopBreaker) recordShortCircuit(sig string) {
	if !b.enabled() {
		return
	}
	if b.lastSig == sig && b.failCount >= b.limit {
		b.shortCircuited = true
	}
}

func (b *toolLoopBreaker) recordResult(sig string, res tools.Result) {
	if !b.enabled() {
		return
	}
	if res.OK == nil || *res.OK {
		b.reset()
		return
	}
	if sig != b.lastSig {
		b.lastSig = sig
		b.failCount = 1
		b.shortCircuited = false
		return
	}
	b.failCount++
}

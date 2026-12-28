package codex

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Sternrassler/s0lite/internal/llm"
)

type codexRawWindow struct {
	usedPercent   *float64
	windowMinutes int
	resetAt       int64
}

type codexRawFamily struct {
	name      string
	limitName string
	primary   codexRawWindow
	secondary codexRawWindow
}

func (f *codexRawFamily) hasData() bool {
	return f != nil && (f.primary.usedPercent != nil || f.secondary.usedPercent != nil)
}

func buildCodexRateLimits(providerName, model string, primary, secondary codexRawWindow) *llm.RateLimits {
	if primary.usedPercent == nil && secondary.usedPercent == nil {
		return nil
	}
	var fiveHour, sec *llm.RateLimitWindow
	assign := func(w codexRawWindow, isPrimary bool) {
		if w.usedPercent == nil {
			return
		}
		pct := *w.usedPercent
		if pct < 0 {
			pct = 0
		}
		switch {
		case w.windowMinutes > 0 && w.windowMinutes <= 360:
			if fiveHour == nil {
				fiveHour = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "5h",
				}
			}
		case w.windowMinutes >= 1440:
			if sec == nil {
				sec = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "Wk",
				}
			}
		default:
			if isPrimary && fiveHour == nil {
				fiveHour = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "5h",
				}
			} else if sec == nil {
				sec = &llm.RateLimitWindow{
					UsedPercent:   pct,
					WindowMinutes: w.windowMinutes,
					ResetAt:       w.resetAt,
					Label:         "Wk",
				}
			}
		}
	}
	assign(primary, true)
	assign(secondary, false)
	if fiveHour == nil && sec == nil {
		return nil
	}
	secLabel := ""
	if sec != nil {
		secLabel = "Wk"
	}
	return &llm.RateLimits{
		Provider:       providerName,
		Model:          model,
		FiveHour:       fiveHour,
		Secondary:      sec,
		SecondaryLabel: secLabel,
	}
}

func codexFamilyMatchesModel(fam *codexRawFamily, model string) bool {
	m := llm.NormalizeModelID(model)
	if m == "" || fam == nil {
		return false
	}
	if limitName := llm.NormalizeModelID(fam.limitName); limitName != "" && limitName == m {
		return true
	}
	fName := strings.ToLower(strings.TrimSpace(fam.name))
	if fName != "" && fName != "codex" {
		if llm.NormalizeModelID(fName) == m {
			return true
		}
		if suffix, ok := strings.CutPrefix(fName, "codex-"); ok && suffix != "" {
			if llm.NormalizeModelID(suffix) == m {
				return true
			}
		}
	}
	return false
}

func parseCodexRateLimitHeaders(hdr http.Header, providerName, model string) *llm.RateLimits {
	if hdr == nil {
		return nil
	}
	families := make(map[string]*codexRawFamily)
	getFam := func(name string) *codexRawFamily {
		f, ok := families[name]
		if !ok {
			f = &codexRawFamily{name: name}
			families[name] = f
		}
		return f
	}

	for rawKey, vals := range hdr {
		if len(vals) == 0 {
			continue
		}
		val := strings.TrimSpace(vals[0])
		if val == "" {
			continue
		}
		lowerKey := strings.ToLower(strings.TrimSpace(rawKey))
		if !strings.HasPrefix(lowerKey, "x-") {
			continue
		}
		rest := strings.TrimPrefix(lowerKey, "x-")
		parseWin := func(suffix string, target func(*codexRawFamily) *codexRawWindow, kind string) bool {
			if !strings.HasSuffix(rest, suffix) {
				return false
			}
			famName := strings.TrimSuffix(rest, suffix)
			if famName == "" {
				return false
			}
			fam := getFam(famName)
			win := target(fam)
			switch kind {
			case "pct":
				if f, err := strconv.ParseFloat(val, 64); err == nil {
					win.usedPercent = &f
				}
			case "min":
				if n, err := strconv.Atoi(val); err == nil && n > 0 {
					win.windowMinutes = n
				}
			case "reset":
				if n, err := strconv.ParseInt(val, 10, 64); err == nil && n > 0 {
					win.resetAt = n
				}
			}
			return true
		}

		primaryFn := func(f *codexRawFamily) *codexRawWindow { return &f.primary }
		secondaryFn := func(f *codexRawFamily) *codexRawWindow { return &f.secondary }

		switch {
		case parseWin("-primary-used-percent", primaryFn, "pct"):
		case parseWin("-primary-window-minutes", primaryFn, "min"):
		case parseWin("-primary-reset-at", primaryFn, "reset"):
		case parseWin("-secondary-used-percent", secondaryFn, "pct"):
		case parseWin("-secondary-window-minutes", secondaryFn, "min"):
		case parseWin("-secondary-reset-at", secondaryFn, "reset"):
		case strings.HasSuffix(rest, "-limit-name"):
			famName := strings.TrimSuffix(rest, "-limit-name")
			if famName != "" {
				getFam(famName).limitName = val
			}
		}
	}

	var activeNames []string
	for name, fam := range families {
		if fam.hasData() {
			activeNames = append(activeNames, name)
		}
	}
	if len(activeNames) == 0 {
		return nil
	}
	slices.Sort(activeNames)

	var chosen *codexRawFamily
	for _, name := range activeNames {
		if codexFamilyMatchesModel(families[name], model) {
			chosen = families[name]
			break
		}
	}
	if chosen == nil {
		if f, ok := families["codex"]; ok && f.hasData() {
			chosen = f
		}
	}
	if chosen == nil {
		return nil
	}
	return buildCodexRateLimits(providerName, model, chosen.primary, chosen.secondary)
}

type codexEventWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	WindowMinutes      int      `json:"window_minutes"`
	LimitWindowSeconds int      `json:"limit_window_seconds"`
	ResetAt            int64    `json:"reset_at"`
	ResetsAt           int64    `json:"resets_at"`
}

func (w *codexEventWindow) toRaw() codexRawWindow {
	if w == nil {
		return codexRawWindow{}
	}
	winMin := w.WindowMinutes
	if winMin <= 0 && w.LimitWindowSeconds > 0 {
		winMin = w.LimitWindowSeconds / 60
	}
	resetAt := w.ResetAt
	if resetAt == 0 && w.ResetsAt > 0 {
		resetAt = w.ResetsAt
	}
	return codexRawWindow{
		usedPercent:   w.UsedPercent,
		windowMinutes: winMin,
		resetAt:       resetAt,
	}
}

func parseCodexRateLimitsEvent(rawJSON, providerName, model string) *llm.RateLimits {
	var payload struct {
		Primary    *codexEventWindow `json:"primary"`
		Secondary  *codexEventWindow `json:"secondary"`
		RateLimits *struct {
			Primary   *codexEventWindow `json:"primary"`
			Secondary *codexEventWindow `json:"secondary"`
		} `json:"rate_limits"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &payload); err != nil {
		return nil
	}
	prim := payload.Primary
	sec := payload.Secondary
	if payload.RateLimits != nil {
		if prim == nil {
			prim = payload.RateLimits.Primary
		}
		if sec == nil {
			sec = payload.RateLimits.Secondary
		}
	}
	return buildCodexRateLimits(providerName, model, prim.toRaw(), sec.toRaw())
}

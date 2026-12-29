package kimi

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"

	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/chat"
	"github.com/Sternrassler/s0lite/internal/core"
	"github.com/Sternrassler/s0lite/internal/extensions"
	"github.com/Sternrassler/s0lite/internal/extensions/compact"

	"github.com/Sternrassler/s0lite/internal/llm"
	"github.com/Sternrassler/s0lite/internal/testutil"
)

func TestKimiUsagesParsingCachingAndHostGuard(t *testing.T) {
	// 1. Parser: limits[] (duration 300, flexFloat Strings) hat Vorrang vor usages.limit_5h; 30d Monatsfenster.
	raw := []byte(`{
		"limits": [
			{"window": {"duration": 300, "timeUnit": "TIME_UNIT_MINUTE"}, "detail": {"limit": "100", "used": "18", "resetTime": "2026-12-17T18:00:00Z"}}
		],
		"usages": {
			"limit_5h": {"used_ratio": 0, "reset_time": "2026-12-17T18:00:00Z"},
			"limit_month_total": {"used_ratio": 0.37, "reset_time": "2027-01-01T00:00:00Z"}
		}
	}`)
	limits := parseKimiUsages(raw, "kimi", "kimi-k2")
	if limits == nil || limits.FiveHour == nil || limits.Secondary == nil {
		t.Fatalf("parseKimiUsages lieferte unvollständige Limits: %+v", limits)
	}
	if limits.FiveHour.UsedPercent != 18 || limits.SecondaryLabel != "30d" || int(limits.Secondary.UsedPercent+0.5) != 37 {
		t.Fatalf("parseKimiUsages Werte unerwartet: 5h=%+v sec=%+v label=%q", limits.FiveHour, limits.Secondary, limits.SecondaryLabel)
	}

	// Fallback auf usages.limit_5h.used_ratio, wenn limits[] fehlt.
	fallbackRaw := []byte(`{"usages":{"limit_5h":{"used_ratio":"0.25","reset_time":"1792500000"}}}`)
	fb := parseKimiUsages(fallbackRaw, "kimi", "kimi-k2")
	if fb == nil || fb.FiveHour == nil || fb.FiveHour.UsedPercent != 25 || fb.FiveHour.ResetAt != 1792500000 {
		t.Fatalf("Fallback limit_5h unerwartet: %+v", fb)
	}

	// 2. Host-Guard ohne UsagesURL: nicht-Kimi-Host bekommt keinen /usages-Request.
	foreignHits := atomic.Int32{}
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer foreignSrv.Close()

	adapter := newAdapter()
	now := time.Unix(1700000000, 0)
	adapter.Now = func() time.Time { return now }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")

	if _, ok := adapter.resolveUsagesURL(llm.Provider{Name: "kimi", URL: foreignSrv.URL}); ok {
		t.Fatal("resolveUsagesURL hätte fremden HTTP-Host ohne UsagesURL ablehnen müssen")
	}
	if u, ok := adapter.resolveUsagesURL(llm.Provider{Name: "kimi", URL: DefaultURL}); !ok || u.String() != DefaultURL+"/usages" {
		t.Fatalf("resolveUsagesURL für DefaultURL unerwartet: %v, ok=%v", u, ok)
	}

	// 3. Asynchroner Fetch mit TTL-Cache (60s) über UsagesURL und Hook llm.rate_limits / llm.complete.
	var usageHits atomic.Int32
	var gotAuth atomic.Value
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usageHits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":22}}],"usages":{"limit_month_total":{"used_ratio":0.51}}}`)
	}))
	defer usageSrv.Close()

	adapter.UsagesURL = usageSrv.URL
	adapter.HTTPClient = usageSrv.Client()

	// Erste Anfrage über llm.rate_limits stößt Hintergrund-Fetch an, blockiert aber nicht.
	res, err := hooks.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
	if err != nil {
		t.Fatalf("llm.rate_limits Fehler: %v", err)
	}
	if res != nil {
		t.Fatalf("Vor erstem Fetch erwartet nil, bekam %+v", res)
	}

	testutil.WaitFor(t, 2*time.Second, "gecachte Kimi-Limits für kimi-k2", func() bool {
		r, err := hooks.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
		if err != nil {
			t.Fatal(err)
		}
		rl, ok := r.(*llm.RateLimits)
		if !ok || rl == nil {
			return false
		}
		if rl.FiveHour == nil || rl.FiveHour.UsedPercent != 22 || rl.Secondary == nil || int(rl.Secondary.UsedPercent+0.5) != 51 {
			t.Fatalf("Gecachte Kimi-Limits unerwartet: %+v", rl)
		}
		return true
	})
	if usageHits.Load() != 1 {
		t.Fatalf("Erwartete genau 1 /usages-Fetch innerhalb TTL, bekam %d", usageHits.Load())
	}
	if gotAuth.Load() != "Bearer kimi-tok" {
		t.Fatalf("Authorization Header unerwartet: %v", gotAuth.Load())
	}

	// API-Key-Modus verhindert /usages-Fetch komplett.
	now = now.Add(2 * time.Minute)
	if _, ok := adapter.canFetchUsages(llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "api-key"}}, cfg); ok {
		t.Fatal("Im api-key-Modus darf canFetchUsages nicht true liefern")
	}
	if foreignHits.Load() != 0 {
		t.Fatalf("Fremder Host wurde kontaktiert: %d", foreignHits.Load())
	}
}

func TestKimiUsagesRedirectGuardAndPerModelCache(t *testing.T) {

	// 1. Cross-Host-Redirect wird blockiert, Ziel-Server wird nicht kontaktiert.
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
	}))
	defer redirSrv.Close()

	adapter := newAdapter()
	cfg, _, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")
	adapter.UsagesURL = redirSrv.URL
	adapter.HTTPClient = redirSrv.Client()
	u, _ := url.Parse(redirSrv.URL)
	if limits, err := adapter.fetchUsages(context.Background(), cfg, u, "kimi", "kimi-k2"); err == nil || limits != nil {
		t.Fatalf("Cross-Host-Redirect hätte fehlschlagen müssen, bekam (%+v, %v)", limits, err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("Redirect-Ziel wurde trotz Host-Guard kontaktiert: %d", evilHits.Load())
	}

	// 2. Produktionspfad (UsagesURL == ""): Downgrade auf http://api.kimi.com wird abgelehnt.
	var sawHTTP atomic.Bool
	prodAdapter := newAdapter()
	cfgProd, _, _, _ := setupKimiTestPlugin(t, prodAdapter)
	prodAdapter.HTTPClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme == "http" {
				sawHTTP.Store(true)
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://api.kimi.com/coding/v1/usages"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		}),
	}
	prodURL, _ := url.Parse("https://api.kimi.com/coding/v1/usages")
	if limits, err := prodAdapter.fetchUsages(context.Background(), cfgProd, prodURL, "kimi", "kimi-k2"); err == nil || limits != nil {
		t.Fatalf("HTTPS->HTTP-Downgrade-Redirect hätte abgelehnt werden müssen: (%+v, %v)", limits, err)
	}
	if sawHTTP.Load() {
		t.Fatal("HTTP-Downgrade-Ziel darf nicht angefragt worden sein")
	}

	// 3. Cache ist pro Modell getrennt: Wechsel auf anderes Modell liefert nicht das alte Limit und löst eigenen Fetch aus.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":11}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":42}}]}`)
	}))
	defer srv.Close()

	modelAdapter := newAdapter()
	modelAdapter.UsagesURL = srv.URL
	modelAdapter.HTTPClient = srv.Client()
	modelAdapter.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
	_, hooks2, _, _ := setupKimiTestPlugin(t, modelAdapter)
	t.Setenv(EnvAccessToken, "kimi-tok")
	t.Setenv(EnvRefreshToken, "kimi-rt")
	t.Setenv(EnvExpiresAt, "2999999999")

	// Erstes Modell kimi-k2 abrufen.
	_, _ = hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
	testutil.WaitFor(t, 2*time.Second, "kimi-k2 Rate-Limit 11%", func() bool {
		r, _ := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-k2")
		rl, ok := r.(*llm.RateLimits)
		if !ok || rl == nil {
			return false
		}
		if rl.Model != "kimi-k2" || rl.FiveHour == nil || rl.FiveHour.UsedPercent != 11 {
			t.Fatalf("Erwartetes kimi-k2 Limit 11%%, bekam %+v", rl)
		}
		return true
	})

	// Modellwechsel auf kimi-for-coding innerhalb TTL: darf NICHT sofort kimi-k2-Wert (11%) liefern.
	switchedRes, err := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-for-coding")
	if err != nil {
		t.Fatal(err)
	}
	if switchedRes != nil {
		t.Fatalf("Nach Modellwechsel auf kimi-for-coding darf kein alter kimi-k2-Cache geliefert werden, bekam %+v", switchedRes)
	}
	var gotSwitched *llm.RateLimits
	testutil.WaitFor(t, 2*time.Second, "kimi-for-coding Rate-Limit 42%", func() bool {
		r, _ := hooks2.Invoke("llm.rate_limits", nil, llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}, "kimi-for-coding")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			gotSwitched = rl
			return true
		}
		return false
	})
	if gotSwitched == nil || gotSwitched.Model != "kimi-for-coding" || gotSwitched.FiveHour == nil || gotSwitched.FiveHour.UsedPercent != 42 {
		t.Fatalf("Erwartetes kimi-for-coding Limit 42%%, bekam %+v", gotSwitched)
	}
	if hits.Load() != 2 {
		t.Fatalf("Erwartete 2 getrennte /usages-Fetches je Modell, bekam %d", hits.Load())
	}
}

func TestKimiUsagesCacheInvalidatedOnAuthLogoutAndTTLExpiry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":25}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":77}}]}`)
	}))
	defer srv.Close()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	adapter := newAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	_, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok-1")
	t.Setenv(EnvRefreshToken, "kimi-rt-1")
	t.Setenv(EnvExpiresAt, "2999999999")

	oauthProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}
	_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil && rl.FiveHour != nil && rl.FiveHour.UsedPercent == 25 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Wechsel auf API-Key-Auth -> alter OAuth-Cache darf NICHT mehr geliefert werden.
	apiKeyProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "api-key"}}
	if r, err := hooks.Invoke("llm.rate_limits", nil, apiKeyProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Nach Wechsel auf api-key muss Cache verworfen werden, bekam (%+v, %v)", r, err)
	}
	if r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Cache wurde bei api-key-Wechsel invalidiert und muss vor neuem Fetch nil sein, bekam (%+v, %v)", r, err)
	}

	// Warten auf erneuten Fetch (77%).
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil && rl.FiveHour != nil && rl.FiveHour.UsedPercent == 77 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. TTL-Ablauf (noch eingeloggt) -> stale-while-revalidate liefert bekannten Wert, bis Hintergrund-Refresh fertig ist.
	mu.Lock()
	curNow = curNow.Add(2 * time.Minute)
	mu.Unlock()
	if got := adapter.cachedRateLimits(oauthProv, "kimi-k2", adapter.config()); got == nil || got.FiveHour == nil || got.FiveHour.UsedPercent != 77 {
		t.Fatalf("Stale-while-revalidate muss bei gleichem Auth-Kontext letzten Wert (77%%) behalten, bekam %+v", got)
	}

	// 3. Token-Wechsel invalidiert den Cache für das bisherige Konto.
	t.Setenv(EnvAccessToken, "kimi-tok-2")
	if got := adapter.cachedRateLimits(oauthProv, "kimi-k2", adapter.config()); got != nil {
		t.Fatalf("Nach Token-Wechsel darf alter Cache nicht geliefert werden, bekam %+v", got)
	}

	// 4. Logout simulieren -> sofort nil, kein neuer Fetch.
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	if r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2"); err != nil || r != nil {
		t.Fatalf("Nach Logout darf alter Cache nicht mehr geliefert werden, bekam (%+v, %v)", r, err)
	}
}

func TestKimiStatuslineLimitsClearedOnAPIKeySwitchAndLogout(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":25}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":55}}]}`)
	}))
	defer srv.Close()

	adapter := newAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }

	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	ui := core.NewUI(strings.NewReader(""), io.Discard, io.Discard, func() bool { return false })
	store := chat.NewStore(cfg, hooks, core.NewCommandRegistry(), ui)
	store.Start(nil)
	t.Cleanup(store.End)

	usageExt := compact.NewUsageExtension(cfg, hooks, store)
	testutil.InitPlugin(usageExt.Plugin(), hooks, nil)
	statuslineExt := extensions.NewStatuslineExtension(cfg, hooks, ui)
	testutil.InitPlugin(statuslineExt.Plugin(), hooks, nil)

	t.Setenv(EnvAccessToken, "kimi-tok-sl")
	t.Setenv(EnvRefreshToken, "kimi-rt-sl")
	t.Setenv(EnvExpiresAt, "2999999999")

	if err := cfg.Save(map[string]any{
		"provider": "kimi",
		"model":    "kimi-for-coding",
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "oauth"},
			},
		},
	}, false); err != nil {
		t.Fatal(err)
	}

	findLimits := func() string {
		for _, it := range statuslineExt.Items() {
			if it.Title == "limits" {
				return it.Text
			}
		}
		return ""
	}

	// 1. OAuth-Fetch füllt Statusline-Item "limits".
	_ = findLimits()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := findLimits(); got == "⏱ 5h:25%" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := findLimits(); got != "⏱ 5h:25%" {
		t.Fatalf("Erwartetes Statusline-Limit '⏱ 5h:25%%', bekam %q", got)
	}

	// 2. Wechsel auf API-Key-Auth -> Statusline-Item "limits" muss sofort leer sein.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "api-key"},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	if got := findLimits(); got != "" {
		t.Fatalf("Nach Wechsel auf api-key muss Statusline-Limit leer sein, bekam %q", got)
	}

	// 3. Zurück zu OAuth, zweiten Fetch abwarten -> 55%, danach Logout -> sofort leer.
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"kimi": map[string]any{
				"extras": map[string]any{"auth": "oauth"},
			},
		},
	}, true); err != nil {
		t.Fatal(err)
	}
	_ = findLimits()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := findLimits(); got == "⏱ 5h:55%" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := findLimits(); got != "⏱ 5h:55%" {
		t.Fatalf("Erwartetes Statusline-Limit '⏱ 5h:55%%', bekam %q", got)
	}

	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvRefreshToken, "")
	if got := findLimits(); got != "" {
		t.Fatalf("Nach Logout muss Statusline-Limit leer sein, bekam %q", got)
	}
}

func TestKimiUsagesFailureBackoffPreventsRequestStorm(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	adapter := newAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	_, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	t.Setenv(EnvAccessToken, "kimi-tok-bo")
	t.Setenv(EnvRefreshToken, "kimi-rt-bo")
	t.Setenv(EnvExpiresAt, "2999999999")

	oauthProv := llm.Provider{Name: "kimi", Extras: map[string]any{"auth": "oauth"}}
	for range 5 {
		_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("Bei HTTP 429 darf innerhalb des Backoff-Fensters nur 1 Versuch erfolgen, bekam %d", hits.Load())
	}

	// Nach Ablauf des Backoff-Fensters wird genau ein neuer Versuch erlaubt.
	mu.Lock()
	curNow = curNow.Add(2 * time.Minute)
	mu.Unlock()
	_, _ = hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hits.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() != 2 {
		t.Fatalf("Nach Ablauf des Backoffs muss genau 1 weiterer Versuch erfolgen, bekam %d", hits.Load())
	}
}

func makeKimiTestJWT(t *testing.T, expUnix int64) string {
	t.Helper()
	hdr, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"exp": expUnix})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestKimiCheckAuthReadyScenarios(t *testing.T) {
	fakeNow := time.Unix(1_760_000_000, 0)
	adapter := newAdapter()
	adapter.Now = func() time.Time { return fakeNow }
	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)

	failHTTP := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			t.Fatal("CheckAuthReady darf keinen Netzwerkaufruf auslösen")
			return nil, nil
		}),
	}
	client := llm.NewClient(cfg, hooks, failHTTP)
	prov, ok := llm.ProviderFromConfig(cfg, PresetName)
	if !ok {
		t.Fatal("Kimi-Preset fehlt")
	}

	// 1. Fehlende Credentials -> excluded (api-key).
	missing := client.CheckAuthReady(context.Background(), prov)
	if missing.Status != llm.AuthStatusExcluded || missing.Mode != llm.AuthModeAPIKey || len(missing.AuthContextHash) != 64 {
		t.Fatalf("Fehlende Credentials unerwartet: %+v", missing)
	}

	// 2. API-Key hat Vorrang vor OAuth, wenn kein expliziter OAuth-Modus gesetzt ist.
	const secretOAuth = "kimi-oauth-secret-tok"
	const secretRefresh = "kimi-oauth-secret-rt"
	const secretAPIKey = "sk-kimi-secret-api-key"
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, secretRefresh); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KIMI_API_KEY", secretAPIKey)

	apiWins := client.CheckAuthReady(context.Background(), prov)
	if apiWins.Status != llm.AuthStatusAvailable || apiWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("API-Key-Vorrang vor OAuth unerwartet: %+v", apiWins)
	}
	if strings.Contains(apiWins.AuthContextHash, secretAPIKey) || strings.Contains(apiWins.Reason, secretAPIKey) {
		t.Fatal("API-Key Secret darf nicht in AuthReadiness stehen")
	}

	// Expliziter Authorization-Header hat ebenfalls Vorrang vor OAuth.
	t.Setenv("KIMI_API_KEY", "")
	hdrProv := prov.Clone()
	hdrProv.Headers = map[string]string{"Authorization": "Bearer sk-kimi-hdr-secret"}
	hdrWins := client.CheckAuthReady(context.Background(), hdrProv)
	if hdrWins.Status != llm.AuthStatusAvailable || hdrWins.Mode != llm.AuthModeAPIKey {
		t.Fatalf("Authorization-Header-Vorrang vor OAuth unerwartet: %+v", hdrWins)
	}

	// 3. Gültiges OAuth-Access-Token (exp > now + RefreshSkew) -> available (oauth).
	oauthValid := client.CheckAuthReady(context.Background(), prov)
	if oauthValid.Status != llm.AuthStatusAvailable || oauthValid.Mode != llm.AuthModeOAuth || len(oauthValid.AuthContextHash) != 64 {
		t.Fatalf("Gültiges OAuth-Token unerwartet: %+v", oauthValid)
	}
	if strings.Contains(oauthValid.AuthContextHash, secretOAuth) || strings.Contains(oauthValid.AuthContextHash, secretRefresh) {
		t.Fatal("OAuth-Tokens dürfen nicht im AuthContextHash stehen")
	}

	// 4. Abgelaufenes Token + Refresh-Token -> unknown.
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredWithRT := client.CheckAuthReady(context.Background(), prov)
	if expiredWithRT.Status != llm.AuthStatusUnknown || expiredWithRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token + Refresh-Token muss unknown liefern: %+v", expiredWithRT)
	}

	// 5. Unbekannte Ablaufzeit (kein KIMI_OAUTH_EXPIRES_AT und kein JWT-exp) -> unknown.
	_ = cfg.SetEnv(EnvExpiresAt, "")
	_ = os.Unsetenv(EnvExpiresAt)
	unknownExp := client.CheckAuthReady(context.Background(), prov)
	if unknownExp.Status != llm.AuthStatusUnknown || unknownExp.Mode != llm.AuthModeOAuth {
		t.Fatalf("Unbekannte Ablaufzeit muss unknown liefern: %+v", unknownExp)
	}

	// JWT-exp Fallback ohne KIMI_OAUTH_EXPIRES_AT -> available bei gültigem JWT.
	if err := cfg.SetEnv(EnvAccessToken, makeKimiTestJWT(t, fakeNow.Add(1*time.Hour).Unix())); err != nil {
		t.Fatal(err)
	}
	jwtValid := client.CheckAuthReady(context.Background(), prov)
	if jwtValid.Status != llm.AuthStatusAvailable || jwtValid.Mode != llm.AuthModeOAuth {
		t.Fatalf("Gültiger JWT-exp Fallback unerwartet: %+v", jwtValid)
	}

	// 6. Abgelaufenes Token ohne Refresh-Token -> excluded.
	_ = cfg.SetEnv(EnvRefreshToken, "")
	_ = os.Unsetenv(EnvRefreshToken)
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(-5*time.Minute).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	expiredNoRT := client.CheckAuthReady(context.Background(), prov)
	if expiredNoRT.Status != llm.AuthStatusExcluded || expiredNoRT.Mode != llm.AuthModeOAuth {
		t.Fatalf("Abgelaufenes Token ohne Refresh-Token muss excluded liefern: %+v", expiredNoRT)
	}

	// 7. Fehlende Credentials im expliziten OAuth-Modus -> excluded.
	_ = cfg.SetEnv(EnvAccessToken, "")
	_ = os.Unsetenv(EnvAccessToken)
	explicitOAuth := prov.Clone()
	explicitOAuth.Extras = map[string]any{"auth": authModeOAuth}
	missingCreds := client.CheckAuthReady(context.Background(), explicitOAuth)
	if missingCreds.Status != llm.AuthStatusExcluded || missingCreds.Mode != llm.AuthModeOAuth {
		t.Fatalf("Fehlende OAuth-Credentials müssen excluded liefern: %+v", missingCreds)
	}

	// 8. Ungültige OAuth-URL -> excluded.
	if err := cfg.SetEnv(EnvAccessToken, secretOAuth); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, strconv.FormatInt(fakeNow.Add(1*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	for _, badURL := range []string{"https://evil.example/v1", "http://api.kimi.com/coding/v1", ""} {
		badOAuth := explicitOAuth.Clone()
		badOAuth.URL = badURL
		badRes := client.CheckAuthReady(context.Background(), badOAuth)
		if badRes.Status != llm.AuthStatusExcluded || badRes.Mode != llm.AuthModeOAuth {
			t.Fatalf("Ungültige OAuth-URL %q muss excluded liefern: %+v", badURL, badRes)
		}
	}

	// 9. *handled == true wird respektiert.
	hooks.Before("llm.auth_ready", -10, func(c *core.Call) error {
		if h, ok := c.Args[1].(*bool); ok && h != nil {
			*h = true
		}
		if out, ok := c.Args[2].(*llm.AuthReadiness); ok && out != nil {
			*out = llm.AuthReadiness{Status: llm.AuthStatusExcluded, Mode: llm.AuthModeNone, Reason: "preempted"}
		}
		return nil
	})
	preempted := client.CheckAuthReady(context.Background(), prov)
	if preempted.Status != llm.AuthStatusExcluded || preempted.Reason != "preempted" {
		t.Fatalf("*handled == true wurde nicht respektiert: %+v", preempted)
	}
}

func TestKimiRateLimitEvidenceObservedAtImmutableOnCacheHit(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"limits":[{"window":{"duration":300,"timeUnit":"TIME_UNIT_MINUTE"},"detail":{"limit":100,"used":22,"resetTime":"2026-12-17T18:00:00Z"}}],"usages":{"limit_month_total":{"used_ratio":0.51,"reset_time":"2027-01-01T00:00:00Z"}}}`)
	}))
	defer srv.Close()

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := t0

	adapter := newAdapter()
	adapter.UsagesURL = srv.URL
	adapter.HTTPClient = srv.Client()
	adapter.Now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	cfg, hooks, _, _ := setupKimiTestPlugin(t, adapter)
	if err := cfg.SetEnv(EnvAccessToken, "kimi-ev-tok"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvRefreshToken, "kimi-ev-rt"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SetEnv(EnvExpiresAt, "2999999999"); err != nil {
		t.Fatal(err)
	}

	oauthProv := preset()
	oauthProv.Extras = map[string]any{"auth": authModeOAuth}
	client := llm.NewClient(cfg, hooks, srv.Client())
	expectedHash := client.CheckAuthReady(context.Background(), oauthProv).AuthContextHash

	// Initialer Abruf stößt Hintergrund-Fetch bei t0 an.
	_, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	if err != nil {
		t.Fatal(err)
	}

	var first *llm.RateLimits
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
		if err != nil {
			t.Fatal(err)
		}
		if rl, ok := r.(*llm.RateLimits); ok && rl != nil {
			first = rl
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if first == nil || first.Evidence == nil {
		t.Fatalf("Erster Cache-Treffer muss RateLimitEvidence enthalten: %+v", first)
	}
	ev1 := first.Evidence
	if !ev1.ObservedAt.Equal(t0) || ev1.MaxAgeSeconds != 120 || ev1.Source != "kimi-usages" || ev1.Endpoint != srv.URL || ev1.Model != "kimi-k2" {
		t.Fatalf("Erste RateLimitEvidence unerwartet: %+v", ev1)
	}
	if ev1.AuthContextHash != expectedHash {
		t.Fatalf("Evidence.AuthContextHash (%q) != CheckAuthReady.AuthContextHash (%q)", ev1.AuthContextHash, expectedHash)
	}
	if ev1.RemainingPct == nil || *ev1.RemainingPct < 48.9 || *ev1.RemainingPct > 49.1 {
		t.Fatalf("RemainingPct = %v, erwartet ~49 (51%% von Monat verbraucht)", ev1.RemainingPct)
	}
	wantReset := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if !ev1.ResetAt.Equal(wantReset) {
		t.Fatalf("ResetAt = %v, erwartet %v", ev1.ResetAt, wantReset)
	}

	// Zeit um 30s voranschreiten lassen (Cache-Hit innerhalb TTL) -> ObservedAt muss exakt t0 bleiben.
	nowMu.Lock()
	curNow = t0.Add(30 * time.Second)
	nowMu.Unlock()

	r2, err := hooks.Invoke("llm.rate_limits", nil, oauthProv, "kimi-k2")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := r2.(*llm.RateLimits)
	if second == nil || second.Evidence == nil || !second.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Cache-Hit (llm.rate_limits) nicht verändert werden: %+v", second)
	}

	// Cache-Hit über llm.complete bei t0 + 45s -> ObservedAt bleibt t0.
	nowMu.Lock()
	curNow = t0.Add(45 * time.Second)
	nowMu.Unlock()

	compRes, err := hooks.Invoke("llm.complete", func(_ *core.Call) (any, error) {
		return llm.Response{Provider: PresetName, Model: "kimi-k2"}, nil
	}, llm.Response{Provider: PresetName, Model: "kimi-k2"}, llm.Request{Provider: oauthProv, Model: "kimi-k2"})
	if err != nil {
		t.Fatal(err)
	}
	compResp, ok := compRes.(llm.Response)
	if !ok || compResp.RateLimits == nil || compResp.RateLimits.Evidence == nil || !compResp.RateLimits.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Cache-Hit (llm.complete) nicht verändert werden: %+v", compResp.RateLimits)
	}

	// Auch bei stale-while-revalidate (t0 + 90s) liefert cachedRateLimits exakt ObservedAt == t0.
	nowMu.Lock()
	curNow = t0.Add(90 * time.Second)
	nowMu.Unlock()
	stale := adapter.cachedRateLimits(oauthProv, "kimi-k2", cfg)
	if stale == nil || stale.Evidence == nil || !stale.Evidence.ObservedAt.Equal(t0) {
		t.Fatalf("ObservedAt darf bei Stale-Cache-Hit nicht verändert werden: %+v", stale)
	}
	if hits.Load() != 1 {
		t.Fatalf("Erwartete genau 1 /usages-Fetch, bekam %d", hits.Load())
	}
}

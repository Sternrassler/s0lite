package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

func TestEnvTokensReadSaveAndAuthMode(t *testing.T) {
	t.Setenv("S0LITE_HOME", t.TempDir())
	cfg, err := core.NewConfigWithHooks(t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewConfigWithHooks: %v", err)
	}
	spec := EnvTokenSpec{
		AccessKey:     "TEST_AUTH_ACCESS",
		RefreshKey:    "TEST_AUTH_REFRESH",
		ExpiresAtKey:  "TEST_AUTH_EXPIRES",
		ProviderLabel: "TestOAuth",
	}

	t.Setenv("TEST_AUTH_ACCESS", "env-access")
	t.Setenv("TEST_AUTH_REFRESH", "env-refresh")
	got := ReadEnvTokens(cfg, spec)
	if got.AccessToken != "env-access" || got.RefreshToken != "env-refresh" {
		t.Fatalf("Env-Fallback unerwartet: %+v", got)
	}

	exp := time.Unix(1_750_000_000, 0)
	if err := SaveEnvTokens(cfg, spec, "cfg-access", "cfg-refresh", exp); err != nil {
		t.Fatalf("SaveEnvTokens: %v", err)
	}
	got = ReadEnvTokens(cfg, spec)
	if got.AccessToken != "cfg-access" || got.RefreshToken != "cfg-refresh" || got.ExpiresAt != "1750000000" {
		t.Fatalf("gespeicherte Tokens unerwartet: %+v", got)
	}

	if mode := EffectiveAuthMode("demo", map[string]any{"auth": " OAuth "}, cfg); mode != "oauth" {
		t.Fatalf("EffectiveAuthMode extras = %q, erwartet oauth", mode)
	}
	if err := cfg.Save(map[string]any{
		"providers": map[string]any{
			"demo": map[string]any{
				"extras": map[string]any{"auth": "api-key"},
			},
		},
	}, false); err != nil {
		t.Fatalf("cfg.Save: %v", err)
	}
	if mode := EffectiveAuthMode("demo", nil, cfg); mode != "api-key" {
		t.Fatalf("EffectiveAuthMode cfg = %q, erwartet api-key", mode)
	}
}

func TestExpiryHelpersAndScopes(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	if ts, ok := parseExpiresAt("1750000300"); !ok || ts.Unix() != 1_750_000_300 {
		t.Fatalf("ParseExpiresAt unix fehlgeschlagen: %v %v", ts, ok)
	}
	if ts, ok := parseExpiresAt(now.Add(5 * time.Minute).UTC().Format(time.RFC3339)); !ok || ts.Unix() != now.Add(5*time.Minute).Unix() {
		t.Fatalf("ParseExpiresAt rfc3339 fehlgeschlagen: %v %v", ts, ok)
	}
	if _, ok := parseExpiresAt("ungueltig"); ok {
		t.Fatal("ParseExpiresAt hätte ungültigen String ablehnen müssen")
	}

	if !TokenExpiringSoon("", now, time.Minute) {
		t.Fatal("leerer Ablaufzeitpunkt muss als bald ablaufend gelten")
	}
	if !TokenExpiringSoon("1750000030", now, time.Minute) {
		t.Fatal("Token in 30s muss innerhalb 60s Skew als bald ablaufend gelten")
	}
	if TokenExpiringSoon("1750000120", now, time.Minute) {
		t.Fatal("Token in 120s darf nicht als bald ablaufend gelten")
	}

	if !needsRefresh(EnvTokens{RefreshToken: "r"}, now, time.Minute) {
		t.Fatal("fehlendes Access-Token mit Refresh-Token muss Refresh auslösen")
	}
	if needsRefresh(EnvTokens{AccessToken: "a"}, now, time.Minute) {
		t.Fatal("ohne Refresh-Token darf NeedsRefresh nicht true liefern")
	}
	if got := ComputeExpiresAt(now, 0); got.Unix() != now.Unix()+3600 {
		t.Fatalf("ComputeExpiresAt Fallback = %d, erwartet %d", got.Unix(), now.Unix()+3600)
	}

	t.Setenv("TEST_OAUTH_SCOPES", "scope.a, scope.b\tscope.c")
	scopes := ParseScopes(nil, nil, "TEST_OAUTH_SCOPES", []string{"default"})
	if strings.Join(scopes, "|") != "scope.a|scope.b|scope.c" {
		t.Fatalf("ParseScopes env = %v", scopes)
	}
	scopes = ParseScopes([]string{" custom "}, nil, "TEST_OAUTH_SCOPES", []string{"default"})
	if strings.Join(scopes, "|") != "custom" {
		t.Fatalf("ParseScopes override = %v", scopes)
	}
}

func TestValidateTargetURLAndErrorParsing(t *testing.T) {
	allowed := func(u *url.URL) bool { return u != nil && u.Scheme == "https" && u.Host == "api.example.com" }
	okURL, _ := url.Parse("https://api.example.com/v1")
	if err := ValidateOAuthTargetURL(okURL, allowed, "Demo", "*.example.com"); err != nil {
		t.Fatalf("erlaubte URL abgelehnt: %v", err)
	}
	badURL, _ := url.Parse("http://evil.invalid/v1")
	err := ValidateOAuthTargetURL(badURL, allowed, "Demo", "*.example.com")
	if err == nil || !strings.Contains(err.Error(), "Demo-OAuth-Subscription-Token") || !strings.Contains(err.Error(), "http://evil.invalid") {
		t.Fatalf("unerwarteter URL-Fehler: %v", err)
	}

	if code := ExtractOAuthErrorCode(json.RawMessage(`{"message":"bad_grant","type":"invalid_request"}`)); code != "bad_grant" {
		t.Fatalf("ExtractOAuthErrorCode = %q", code)
	}
	longRaw := []byte("\x1b[31m" + strings.Repeat("X", DefaultOAuthErrorMaxRunes+50))
	msg := ParseOAuthErrorMessage(nil, "", longRaw)
	if strings.Contains(msg, "\x1b") || !strings.HasSuffix(msg, "…") || len([]rune(msg)) != DefaultOAuthErrorMaxRunes+1 {
		t.Fatalf("ParseOAuthErrorMessage Truncation unerwartet: len=%d msg=%q", len([]rune(msg)), msg)
	}
}

func TestExchangeFormTokenAndJWT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "ok":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-1",
				"refresh_token": "ref-1",
				"expires_in":    1800,
			})
		case "empty":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"abgelaufen"}`))
		}
	}))
	defer srv.Close()

	res, err := ExchangeFormToken(context.Background(), srv.Client(), srv.URL, url.Values{"grant_type": {"ok"}}, "Demo")
	if err != nil || res.AccessToken != "tok-1" || res.RefreshToken != "ref-1" {
		t.Fatalf("ExchangeFormToken ok fehlgeschlagen: %+v err=%v", res, err)
	}
	if _, err := ExchangeFormToken(context.Background(), srv.Client(), srv.URL, url.Values{"grant_type": {"empty"}}, "Demo"); err == nil || !strings.Contains(err.Error(), "Demo-Antwort enthält kein access_token") {
		t.Fatalf("erwarteter Fehler bei leerem access_token, bekam: %v", err)
	}
	if _, err := ExchangeFormToken(context.Background(), srv.Client(), srv.URL, url.Values{"grant_type": {"fail"}}, "Demo"); err == nil || !strings.Contains(err.Error(), "Demo-Token-Fehler (HTTP 400): abgelaufen") {
		t.Fatalf("erwarteter HTTP-400-Fehler, bekam: %v", err)
	}

	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	pay := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1750000999,"sub":"u1"}`))
	jwt := hdr + "." + pay + ".sig"
	if exp, ok := parseJWTExp(jwt); !ok || exp != 1_750_000_999 {
		t.Fatalf("ParseJWTExp = (%d, %v)", exp, ok)
	}
	if _, ok := parseJWTExp("not-a-jwt"); ok {
		t.Fatal("ParseJWTExp hätte ungültiges JWT ablehnen müssen")
	}
}

func TestPKCELoginSecurityAndExchange(t *testing.T) {
	var gotCode, gotState, gotVerifier string
	sess, err := StartPKCELogin(PKCELoginOptions{
		BaseAuthURL:        "https://auth.example.com/authorize",
		ClientID:           "cid-1",
		Scopes:             []string{"read", "write"},
		RedirectHost:       "localhost",
		ValidateHostHeader: true,
		ExtraAuthParams:    map[string]string{"prompt": "consent"},
		Exchange: func(_ context.Context, code, state, _ string, verifier string) (TokenResponse, error) {
			gotCode, gotState, gotVerifier = code, state, verifier
			return TokenResponse{AccessToken: "at-ok", RefreshToken: "rt-ok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("StartPKCELogin: %v", err)
	}
	defer sess.Close()

	// Fremder Host -> 403
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/callback?code=c1&state="+sess.State, nil)
	req.Host = "evil.invalid"
	sess.HandleCallback(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("fremder Host = %d, erwartet 403", rec.Code)
	}

	// Fremder Origin -> 403
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/callback?code=c1&state="+sess.State, nil)
	req.Host = sess.ExpectedHost
	req.Header.Set("Origin", "https://evil.invalid")
	sess.HandleCallback(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("fremder Origin = %d, erwartet 403", rec.Code)
	}

	// Falscher State -> 400
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/callback?code=c1&state=wrong", nil)
	req.Host = sess.ExpectedHost
	sess.HandleCallback(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("falscher State = %d, erwartet 400", rec.Code)
	}

	// Gültiger Callback -> 200 und Exchange-Ergebnis
	go func() {
		resp, err := http.Get(sess.RedirectURI + "?code=code-123&state=" + sess.State)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tok, err := sess.WaitAndExchange(ctx)
	if err != nil {
		t.Fatalf("WaitAndExchange: %v", err)
	}
	if tok.AccessToken != "at-ok" || gotCode != "code-123" || gotState != sess.State || gotVerifier != sess.CodeVerifier {
		t.Fatalf("Exchange-Ergebnis unerwartet: tok=%+v code=%q state=%q", tok, gotCode, gotState)
	}
}

func TestIsHTTPSHostAndDefaultHTTPClient(t *testing.T) {
	cases := []struct {
		raw     string
		domains []string
		want    bool
	}{
		{"https://api.anthropic.com/v1/messages", []string{"anthropic.com"}, true},
		{"https://anthropic.com/v1", []string{"anthropic.com"}, true},
		{"https://api.googleapis.com./v1", []string{"googleapis.com"}, true},
		{"https://api.moonshot.cn/v1", []string{"kimi.com", "moonshot.ai", "moonshot.cn"}, true},
		{"http://api.anthropic.com/v1", []string{"anthropic.com"}, false},
		{"https://evil-anthropic.com/v1", []string{"anthropic.com"}, false},
		{"https://.googleapis.com/v1", []string{"googleapis.com"}, false},
		{"https:///v1", []string{"googleapis.com"}, false},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		if got := IsHTTPSHost(u, tc.domains...); got != tc.want {
			t.Fatalf("IsHTTPSHost(%q, %v) = %v, erwartet %v", tc.raw, tc.domains, got, tc.want)
		}
	}
	if IsHTTPSHost(nil, "anthropic.com") {
		t.Fatal("IsHTTPSHost(nil) muss false liefern")
	}

	custom := &http.Client{Timeout: 5 * time.Second}
	if got := DefaultHTTPClient(30*time.Second, nil, custom); got != custom {
		t.Fatalf("DefaultHTTPClient hat nicht den ersten nicht-nil Client geliefert")
	}
	def := DefaultHTTPClient(12*time.Second, nil)
	if def == nil || def.Timeout != 12*time.Second {
		t.Fatalf("DefaultHTTPClient Fallback-Timeout = %v, erwartet 12s", def)
	}
}

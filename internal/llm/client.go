package llm

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Sternrassler/s0lite/internal/core"
)

// ErrUnavailable kennzeichnet vorübergehende Verfügbarkeitsfehler
// (Netzwerkfehler, Timeout, HTTP 408/429/5xx außer 501, Abbruch vor dem ersten Token).
var ErrUnavailable = errors.New("LLM-Dienst vorübergehend nicht verfügbar")

// ErrStreamLost kennzeichnet einen Verbindungsabbruch nach bereits empfangenen Stream-Chunks.
var ErrStreamLost = errors.New("Stream-Verbindung nach erstem Chunk unterbrochen")

// ErrCrossHostRedirect kennzeichnet eine abgelehnte HTTP-Weiterleitung auf einen anderen Host oder ein unsichereres Schema.
var ErrCrossHostRedirect = errors.New("HTTP-Weiterleitung auf anderen Host oder unsichereres Schema blockiert")

// ErrResponseTooLarge kennzeichnet eine SSE-Zeile oder Antwort oberhalb der zulässigen Größenlimits.
var ErrResponseTooLarge = errors.New("LLM-Antwort überschreitet zulässige Maximalgröße")

var (
	maxSSELineBytes        = 4 * 1024 * 1024
	maxSSEStreamBytes      = 64 * 1024 * 1024
	maxResponseBufferBytes = 32 * 1024 * 1024
	maxToolCallIndex       = 1024
)

// WaitTier beschreibt eine Zeitstufe des gestuften Retry-Plans WAITS.
type WaitTier struct {
	Until time.Duration
	Wait  time.Duration
}

// WAITS definiert die Retry-Wartezeiten bei Unavailable:
// 1. Fehler 0s, danach 60s, ab 15m alle 300s, ab 2h alle 900s.
var WAITS = []WaitTier{
	{Until: 0, Wait: 0},
	{Until: 15 * time.Minute, Wait: 60 * time.Second},
	{Until: 2 * time.Hour, Wait: 300 * time.Second},
	{Until: math.MaxInt64, Wait: 900 * time.Second},
}

// WaitForAttempt liefert die Wartezeit aus WAITS für den nullbasierten Fehlversuch attempt
// und die bisher verstrichene Gesamtzeit elapsed.
func WaitForAttempt(attempt int, elapsed time.Duration) time.Duration {
	if attempt <= 0 {
		return WAITS[0].Wait
	}
	for _, tier := range WAITS[1:] {
		if elapsed < tier.Until {
			return tier.Wait
		}
	}
	return WAITS[len(WAITS)-1].Wait
}

func maxWaitDuration() time.Duration {
	var maxWait time.Duration
	for _, tier := range WAITS {
		if tier.Wait > maxWait {
			maxWait = tier.Wait
		}
	}
	return maxWait
}

// HTTPError repräsentiert eine fehlerhafte HTTP-Antwort eines Providers.
type HTTPError struct {
	StatusCode int
	Code       string
	Body       string
	RetryAfter time.Duration
}

// SanitizedHTTPErrorCode liefert einen geheimnisfreien, strukturierten Fehlercode
// für einen HTTP-Statuscode.
func SanitizedHTTPErrorCode(statusCode int) string {
	switch {
	case statusCode == http.StatusRequestTimeout:
		return "timeout"
	case statusCode == http.StatusTooManyRequests:
		return "http_429"
	case statusCode == http.StatusUnauthorized:
		return "http_401"
	case statusCode == http.StatusForbidden:
		return "http_403"
	case statusCode == http.StatusNotFound:
		return "http_404"
	case statusCode >= 500 && statusCode <= 599:
		return "http_5xx"
	case statusCode >= 400 && statusCode <= 499:
		return fmt.Sprintf("http_%d", statusCode)
	default:
		return "http_error"
	}
}

// SanitizedCode liefert einen geheimnisfreien, strukturierten Fehlercode ohne Roh-Body.
func (e *HTTPError) SanitizedCode() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Code) != "" {
		return strings.TrimSpace(e.Code)
	}
	return SanitizedHTTPErrorCode(e.StatusCode)
}

func (e *HTTPError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	if msg == "" {
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, msg)
}

// Unwrap ordnet 408, 429 und 5xx-Statuscodes (außer 501 Not Implemented) als
// ErrUnavailable ein; 400, 401, 404, 501 und sonstige 4xx bleiben sofortige Fehler.
//
// Bewusste Spezifikationsabweichung gegenüber dem wörtlichen „HTTP 408/429/5xx → Unavailable“:
// HTTP 501 (Not Implemented) ist gemäß HTTP-Semantik ein dauerhafter Fehler (fehlende
// Server-Fähigkeit, z. B. nicht unterstützte Tools/Endpunkte), der durch Retries nicht
// behoben wird. 501 schlägt daher unabhängig vom Fehlertext sofort fehl, damit insbesondere
// der tooltext-Fallback ohne Endlos-Retry greifen kann und auch andere 501-Antworten nicht
// unnötig wiederholt werden.
func (e *HTTPError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.StatusCode == http.StatusNotImplemented {
		return nil
	}
	if e.StatusCode == http.StatusRequestTimeout || e.StatusCode == http.StatusTooManyRequests || (e.StatusCode >= 500 && e.StatusCode <= 599) {
		return ErrUnavailable
	}
	return nil
}

func isPermanentTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrCrossHostRedirect) || errors.Is(err, ErrResponseTooLarge) {
		return true
	}
	var (
		certVerifyErr *tls.CertificateVerificationError
		recordHdrErr  tls.RecordHeaderError
		unknownAuth   x509.UnknownAuthorityError
		hostErr       x509.HostnameError
		certInvalid   x509.CertificateInvalidError
		sysRootsErr   x509.SystemRootsError
		unhandledExt  x509.UnhandledCriticalExtension
		constraintErr x509.ConstraintViolationError
		insecureAlg   x509.InsecureAlgorithmError
		invalidHost   url.InvalidHostError
		escapeErr     url.EscapeError
	)
	if errors.As(err, &certVerifyErr) ||
		errors.As(err, &recordHdrErr) ||
		errors.As(err, &unknownAuth) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &sysRootsErr) ||
		errors.As(err, &unhandledExt) ||
		errors.As(err, &constraintErr) ||
		errors.As(err, &insecureAlg) ||
		errors.As(err, &invalidHost) ||
		errors.As(err, &escapeErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Op == "parse" {
			return true
		}
		if urlErr.Err != nil {
			msg := strings.ToLower(urlErr.Err.Error())
			if strings.Contains(msg, "unsupported protocol scheme") ||
				strings.Contains(msg, "missing protocol scheme") ||
				strings.Contains(msg, "no host in request url") ||
				strings.Contains(msg, "invalid url") ||
				strings.Contains(msg, "stopped after") ||
				strings.Contains(msg, "zu viele http-weiterleitungen") {
				return true
			}
		}
	}
	return false
}

// IsUnavailable prüft, ob err einen wiederholbaren Verfügbarkeitsfehler darstellt.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrStreamLost) || errors.Is(err, ErrResponseTooLarge) {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if isPermanentTransportError(err) {
		return false
	}
	if errors.Is(err, ErrUnavailable) {
		return true
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return errors.Is(httpErr.Unwrap(), ErrUnavailable)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if errors.Is(urlErr.Err, context.Canceled) || isPermanentTransportError(urlErr.Err) {
			return false
		}
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return false
}

// APIFunc implementiert einen konkreten Provider-API-Adapter (z. B. "chat").
type APIFunc func(ctx context.Context, client *Client, req Request) (Response, error)

// APIs ist die globale Registry aller unterstützten LLM-API-Adapter.
var APIs = map[string]APIFunc{
	"chat": ChatAPI,
}

// Client kapselt HTTP-Aufrufe, API-Dispatch, Retry-Strategie und Session-Fallback-Zustand.
type Client struct {
	HTTPClient *http.Client
	Hooks      *core.HookRegistry
	Config     *core.Config
	APIs       map[string]APIFunc
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error

	mu           sync.RWMutex
	withoutTools map[string]bool
}

// NewClient erzeugt einen neuen LLM-Client mit optional injizierbarem HTTP-Client,
// Hook-Registry und Konfiguration.
func NewClient(cfg *core.Config, hooks *core.HookRegistry, httpClient *http.Client) *Client {
	return &Client{
		Config:       cfg,
		Hooks:        hooks,
		HTTPClient:   httpClient,
		withoutTools: make(map[string]bool),
	}
}

// DefaultClient ist der globale Standard-LLM-Client.
var DefaultClient = NewClient(nil, nil, nil)

func (c *Client) hooks() *core.HookRegistry {
	if c != nil && c.Hooks != nil {
		return c.Hooks
	}
	return core.Hooks
}

func (c *Client) config() *core.Config {
	if c != nil && c.Config != nil {
		return c.Config
	}
	cfg, _ := core.DefaultConfig()
	return cfg
}

func checkSafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("zu viele HTTP-Weiterleitungen")
	}
	if len(via) == 0 {
		return nil
	}
	orig := via[0].URL
	next := req.URL
	if orig == nil || next == nil {
		return ErrCrossHostRedirect
	}
	if !strings.EqualFold(orig.Host, next.Host) {
		return fmt.Errorf("%w: %s -> %s", ErrCrossHostRedirect, orig.Host, next.Host)
	}
	if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(next.Scheme, "https") {
		return fmt.Errorf("%w: %s -> %s", ErrCrossHostRedirect, orig.Scheme, next.Scheme)
	}
	return nil
}

var defaultHTTPClient = &http.Client{
	CheckRedirect: checkSafeRedirect,
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		if c.HTTPClient.CheckRedirect != nil {
			return c.HTTPClient
		}
		cloned := *c.HTTPClient
		cloned.CheckRedirect = checkSafeRedirect
		return &cloned
	}
	return defaultHTTPClient
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if c != nil && c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) apiFunc(name string) (APIFunc, bool) {
	key := strings.TrimSpace(name)
	if key == "" {
		key = "chat"
	}
	if c != nil && c.APIs != nil {
		if fn, ok := c.APIs[key]; ok && fn != nil {
			return fn, true
		}
	}
	fn, ok := APIs[key]
	return fn, ok && fn != nil
}

func providerSessionKey(p Provider) string {
	if name := strings.TrimSpace(p.Name); name != "" {
		return name
	}
	return strings.TrimRight(strings.TrimSpace(p.URL), "/")
}

// WithoutTools meldet, ob für den Provider in dieser Session auf tooltext gewechselt wurde.
func (c *Client) WithoutTools(p Provider) bool {
	if c == nil {
		return false
	}
	key := providerSessionKey(p)
	if key == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.withoutTools[key]
}

// SetWithoutTools setzt den tooltext-Fallback-Status für einen Provider in der Session.
func (c *Client) SetWithoutTools(p Provider, disabled bool) {
	if c == nil {
		return
	}
	key := providerSessionKey(p)
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.withoutTools == nil {
		c.withoutTools = make(map[string]bool)
	}
	if disabled {
		c.withoutTools[key] = true
	} else {
		delete(c.withoutTools, key)
	}
}

func buildEndpointURL(baseURL, endpoint string) (string, error) {
	trimmedEndpoint := strings.TrimSpace(endpoint)
	if strings.HasPrefix(trimmedEndpoint, "http://") || strings.HasPrefix(trimmedEndpoint, "https://") {
		return trimmedEndpoint, nil
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("Provider-URL darf nicht leer sein")
	}
	if trimmedEndpoint == "" {
		return base, nil
	}
	return base + "/" + strings.TrimLeft(trimmedEndpoint, "/"), nil
}

func resolveHeaderValue(v string) string {
	if strings.HasPrefix(v, "$") {
		return core.Resolve(v)
	}
	return v
}

// Fetch führt einen HTTP-Request gegen provider aus, löst $VAR in Key und Headers
// zur Request-Zeit über core.Resolve auf und setzt Authorization: Bearer <key>
// über den Hook llm.auth.
func (c *Client) Fetch(
	ctx context.Context,
	provider Provider,
	method string,
	endpoint string,
	body any,
	extraHeaders map[string]string,
) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	targetURL, err := buildEndpointURL(provider.URL, endpoint)
	if err != nil {
		return nil, err
	}

	var bodyReader io.Reader
	if body != nil {
		switch b := body.(type) {
		case []byte:
			bodyReader = bytes.NewReader(b)
		case io.Reader:
			bodyReader = b
		default:
			encoded, err := json.Marshal(body)
			if err != nil {
				return nil, fmt.Errorf("Request-Body serialisieren: %w", err)
			}
			bodyReader = bytes.NewReader(encoded)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	for k, v := range provider.Headers {
		resolved := resolveHeaderValue(v)
		if resolved == "" && strings.HasPrefix(v, "$") {
			continue
		}
		req.Header.Set(k, resolved)
	}
	for k, v := range extraHeaders {
		resolved := resolveHeaderValue(v)
		if resolved == "" && strings.HasPrefix(v, "$") {
			continue
		}
		req.Header.Set(k, resolved)
	}

	effectiveKey := provider.EffectiveKey()
	resolvedKey := core.Resolve(effectiveKey)

	_, authErr := c.hooks().InvokeContext(ctx, "llm.auth", func(_ context.Context, _ *core.Call) (any, error) {
		if resolvedKey != "" && req.Header.Get("Authorization") == "" {
			req.Header.Set("Authorization", "Bearer "+resolvedKey)
		}
		return req, nil
	}, req, provider, resolvedKey)
	if authErr != nil {
		return nil, authErr
	}

	res, fetchErr := c.hooks().InvokeContext(ctx, "llm.fetch", func(callCtx context.Context, _ *core.Call) (any, error) {
		resp, err := c.httpClient().Do(req)
		if err != nil {
			if callCtx.Err() != nil {
				return nil, callCtx.Err()
			}
			if isPermanentTransportError(err) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		return resp, nil
	}, req, provider, c)
	if fetchErr != nil {
		return nil, fetchErr
	}
	resp, _ := res.(*http.Response)
	if resp == nil {
		return nil, fmt.Errorf("%w: leere HTTP-Antwort aus llm.fetch", ErrUnavailable)
	}
	return resp, nil
}

// Fetch verwendet DefaultClient.Fetch.
func Fetch(
	ctx context.Context,
	provider Provider,
	method string,
	endpoint string,
	body any,
	extraHeaders map[string]string,
) (*http.Response, error) {
	return DefaultClient.Fetch(ctx, provider, method, endpoint, body, extraHeaders)
}

func resolveConfigExpr(cfg *core.Config, expr string) string {
	if !strings.HasPrefix(expr, "$") {
		return expr
	}
	if v := core.Resolve(expr); strings.TrimSpace(v) != "" {
		return v
	}
	if cfg != nil && len(expr) > 1 {
		if v := cfg.Env()[expr[1:]]; strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ResolveProviderAuthHeader sucht case-insensitiv nach einem der angegebenen
// Auth-Header und löst optionale "$VAR"-Referenzen auf.
func ResolveProviderAuthHeader(cfg *core.Config, headers map[string]string, names ...string) (headerName, resolvedVal string, ok bool) {
	if len(headers) == 0 || len(names) == 0 {
		return "", "", false
	}
	for _, target := range names {
		for k, rawVal := range headers {
			if !strings.EqualFold(strings.TrimSpace(k), target) {
				continue
			}
			resolved := strings.TrimSpace(resolveConfigExpr(cfg, rawVal))
			if resolved != "" {
				return strings.ToLower(target), resolved, true
			}
		}
	}
	return "", "", false
}

// ResolveProviderKey ermittelt Key-Quelle und aufgelösten Wert aus prov.EffectiveKey().
func ResolveProviderKey(cfg *core.Config, prov Provider) (keySource, resolvedKey string) {
	effectiveKey := strings.TrimSpace(prov.EffectiveKey())
	if effectiveKey == "" {
		if prov.HasKey && prov.Key == "" {
			return AuthModeNone, ""
		}
		return "missing", ""
	}
	if strings.HasPrefix(effectiveKey, "$") {
		envName := strings.TrimSpace(strings.TrimPrefix(effectiveKey, "$"))
		return "env:" + envName, strings.TrimSpace(resolveConfigExpr(cfg, effectiveKey))
	}
	return "inline", effectiveKey
}

// OAuthTokenState beschreibt den lokal bekannten Zustand von OAuth-Credentials ohne Netzwerkaufruf.
type OAuthTokenState struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	HasExpiresAt bool
	Now          time.Time
	RefreshSkew  time.Duration
	URLValid     bool
	URLReason    string
}

// EvaluateOAuthReadiness bewertet den OAuth-Zustand nicht-interaktiv anhand lokaler Token-Metadaten.
func EvaluateOAuthReadiness(state OAuthTokenState, authContextHash string) AuthReadiness {
	if !state.URLValid {
		reason := strings.TrimSpace(state.URLReason)
		if reason == "" {
			reason = "ungültige OAuth-Ziel-URL"
		}
		return AuthReadiness{
			Status:          AuthStatusExcluded,
			Mode:            AuthModeOAuth,
			Reason:          reason,
			AuthContextHash: authContextHash,
		}
	}
	access := strings.TrimSpace(state.AccessToken)
	refresh := strings.TrimSpace(state.RefreshToken)
	if access == "" && refresh == "" {
		return AuthReadiness{
			Status:          AuthStatusExcluded,
			Mode:            AuthModeOAuth,
			Reason:          "keine OAuth-Credentials vorhanden",
			AuthContextHash: authContextHash,
		}
	}
	if access == "" {
		return AuthReadiness{
			Status:          AuthStatusUnknown,
			Mode:            AuthModeOAuth,
			Reason:          "Access-Token fehlt bei lokalem Refresh-Token",
			AuthContextHash: authContextHash,
		}
	}
	if !state.HasExpiresAt || state.ExpiresAt.IsZero() {
		return AuthReadiness{
			Status:          AuthStatusUnknown,
			Mode:            AuthModeOAuth,
			Reason:          "OAuth-Ablaufzeit unbekannt",
			AuthContextHash: authContextHash,
		}
	}
	now := state.Now
	if now.IsZero() {
		now = time.Now()
	}
	if state.ExpiresAt.After(now.Add(state.RefreshSkew)) {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeOAuth,
			Reason:          "gültiges OAuth-Access-Token",
			AuthContextHash: authContextHash,
		}
	}
	if refresh != "" {
		return AuthReadiness{
			Status:          AuthStatusUnknown,
			Mode:            AuthModeOAuth,
			Reason:          "OAuth-Token abgelaufen oder läuft bald ab (Refresh-Token vorhanden)",
			AuthContextHash: authContextHash,
		}
	}
	if !state.ExpiresAt.After(now) {
		return AuthReadiness{
			Status:          AuthStatusExcluded,
			Mode:            AuthModeOAuth,
			Reason:          "OAuth-Access-Token abgelaufen ohne Refresh-Token",
			AuthContextHash: authContextHash,
		}
	}
	return AuthReadiness{
		Status:          AuthStatusUnknown,
		Mode:            AuthModeOAuth,
		Reason:          "OAuth-Access-Token läuft bald ab ohne Refresh-Token",
		AuthContextHash: authContextHash,
	}
}

// EvaluateAPIKeyReadiness prüft explizite Auth-Header sowie EffectiveKey() für den Modus "api-key".
func EvaluateAPIKeyReadiness(cfg *core.Config, prov Provider, headerNames ...string) AuthReadiness {
	if len(headerNames) == 0 {
		headerNames = []string{"authorization", "x-api-key", "x-goog-api-key", "api-key"}
	}
	if hdrName, hdrVal, ok := ResolveProviderAuthHeader(cfg, prov.Headers, headerNames...); ok {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeAPIKey,
			Reason:          "expliziter Auth-Header konfiguriert",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeAPIKey, "header:"+hdrName, hdrVal),
		}
	}
	keySource, resolvedKey := ResolveProviderKey(cfg, prov)
	if resolvedKey != "" {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeAPIKey,
			Reason:          "API-Key verfügbar",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeAPIKey, keySource, resolvedKey),
		}
	}
	reason := "API-Key fehlt oder ist leer"
	if eff := strings.TrimSpace(prov.EffectiveKey()); eff != "" {
		reason = fmt.Sprintf("API-Key %s fehlt oder ist leer", eff)
	}
	return AuthReadiness{
		Status:          AuthStatusExcluded,
		Mode:            AuthModeAPIKey,
		Reason:          reason,
		AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeAPIKey, keySource, ""),
	}
}

func (c *Client) defaultCheckAuthReady(prov Provider) AuthReadiness {
	var cfg *core.Config
	if c != nil {
		cfg = c.Config
	}
	if hdrName, hdrVal, ok := ResolveProviderAuthHeader(cfg, prov.Headers, "authorization", "x-api-key", "x-goog-api-key", "api-key"); ok {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeAPIKey,
			Reason:          "expliziter Auth-Header konfiguriert",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeAPIKey, "header:"+hdrName, hdrVal),
		}
	}
	if prov.HasKey && prov.Key == "" {
		return AuthReadiness{
			Status:          AuthStatusAvailable,
			Mode:            AuthModeNone,
			Reason:          "kein API-Key erforderlich",
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeNone, AuthModeNone, ""),
		}
	}
	return EvaluateAPIKeyReadiness(cfg, prov, "authorization", "x-api-key", "x-goog-api-key", "api-key")
}

// CheckAuthReady prüft nicht-interaktiv und ohne Netzwerkaufrufe über den Hook
// "llm.auth_ready" (mit Default-Fallback), ob provider einsatzbereit ist.
func (c *Client) CheckAuthReady(ctx context.Context, provider Provider) AuthReadiness {
	if c == nil {
		c = DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	prov := provider.Clone()
	prov.Normalize()

	handled := false
	var out AuthReadiness
	res, err := c.hooks().InvokeContext(ctx, "llm.auth_ready", func(_ context.Context, _ *core.Call) (any, error) {
		if handled {
			return out, nil
		}
		return c.defaultCheckAuthReady(prov), nil
	}, prov, &handled, &out, c)
	if err != nil {
		return AuthReadiness{
			Status:          AuthStatusExcluded,
			Mode:            AuthModeNone,
			Reason:          core.SanitizeTerminalText(err.Error()),
			AuthContextHash: BuildAuthContextHash(prov.Name, prov.EffectiveAPI(), prov.URL, AuthModeNone, "error", ""),
		}
	}
	if ar, ok := res.(AuthReadiness); ok && ar.Status != "" {
		return ar
	}
	if arp, ok := res.(*AuthReadiness); ok && arp != nil && arp.Status != "" {
		return *arp
	}
	if handled {
		return out
	}
	return c.defaultCheckAuthReady(prov)
}

// CheckAuthReady verwendet DefaultClient.CheckAuthReady.
func CheckAuthReady(ctx context.Context, provider Provider) AuthReadiness {
	return DefaultClient.CheckAuthReady(ctx, provider)
}

type isolatedContextKey struct{}

// WithIsolatedContext markiert ctx für einen isolierten LLM-Aufruf, sodass
// nachgelagerte Adapter-Aufrufe wie (*Client).Calling den Hook llm.calling überspringen.
func WithIsolatedContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsIsolatedContext(ctx) {
		return ctx
	}
	return context.WithValue(ctx, isolatedContextKey{}, true)
}

// IsIsolatedContext meldet, ob ctx als isolierter LLM-Aufruf markiert ist.
func IsIsolatedContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(isolatedContextKey{}).(bool)
	return v
}

// Calling meldet eingehende Tool-Call-Deltas während des Streamings über den Hook llm.calling.
// Bei isolierten Aufrufen (IsIsolatedContext) wird der Hook vollständig übersprungen.
func (c *Client) Calling(ctx context.Context, args ...any) {
	if IsIsolatedContext(ctx) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, _ = c.hooks().InvokeContext(ctx, "llm.calling", nil, args...)
}

// Calling verwendet DefaultClient.Calling.
func Calling(ctx context.Context, args ...any) {
	DefaultClient.Calling(ctx, args...)
}

// ReadHTTPError liest den begrenzten Fehler-Body und Retry-After-Header einer HTTP-Fehlerantwort.
func ReadHTTPError(resp *http.Response) error {
	return readHTTPError(resp)
}

// CheckBufferLimit prüft, ob bufferedBytes das zulässige Antwortpufferlimit überschreitet.
func CheckBufferLimit(bufferedBytes int) error {
	if maxResponseBufferBytes > 0 && bufferedBytes > maxResponseBufferBytes {
		return fmt.Errorf("%w: Antwortpuffer überschreitet %d Bytes", ErrResponseTooLarge, maxResponseBufferBytes)
	}
	return nil
}

// GenerateToolCallID erzeugt eine eindeutige Tool-Call-ID ("call_<n>").
func GenerateToolCallID() string {
	return generateToolCallID()
}

// ParseBase64DataURI parst eine Base64-Data-URI (data:<mime>;base64,<data>).
func ParseBase64DataURI(uri string) (mediaType, data string, ok bool) {
	trimmed := strings.TrimSpace(uri)
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "data:") {
		return "", "", false
	}
	rest := trimmed[5:]
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", false
	}
	meta := rest[:comma]
	payload := strings.TrimSpace(rest[comma+1:])
	if payload == "" {
		return "", "", false
	}
	semi := strings.IndexByte(meta, ';')
	if semi < 0 {
		return "", "", false
	}
	mime := strings.TrimSpace(meta[:semi])
	encoding := strings.TrimSpace(meta[semi+1:])
	if mime == "" || !strings.EqualFold(encoding, "base64") {
		return "", "", false
	}
	return mime, payload, true
}

func readHTTPError(resp *http.Response) error {
	limited := io.LimitReader(resp.Body, 64*1024)
	raw, _ := io.ReadAll(limited)
	var retryAfter time.Duration
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
		if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs > 0 {
			maxSecs := int64(math.MaxInt64 / time.Second)
			if maxWait := maxWaitDuration(); maxWait > 0 {
				if capSecs := int64(maxWait / time.Second); capSecs > 0 && capSecs < maxSecs {
					maxSecs = capSecs
				}
			}
			if secs > maxSecs {
				secs = maxSecs
			}
			retryAfter = time.Duration(secs) * time.Second
		}
	}
	return &HTTPError{
		StatusCode: resp.StatusCode,
		Code:       SanitizedHTTPErrorCode(resp.StatusCode),
		Body:       string(raw),
		RetryAfter: retryAfter,
	}
}

// Models ruft über den Hook llm.models (Standard: GET <url>/models) sortierte Modell-IDs ab.
func (c *Client) Models(ctx context.Context, provider Provider) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := c.hooks().InvokeContext(ctx, "llm.models", func(callCtx context.Context, _ *core.Call) (any, error) {
		return c.defaultModels(callCtx, provider)
	}, provider, c)
	if err != nil {
		return nil, err
	}
	if ids, ok := res.([]string); ok {
		return ids, nil
	}
	return nil, nil
}

func (c *Client) defaultModels(ctx context.Context, provider Provider) ([]string, error) {
	resp, err := c.Fetch(ctx, provider, http.MethodGet, "models", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, readHTTPError(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}

	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Modellantwort parsen: %w", err)
	}

	seen := make(map[string]struct{})
	var ids []string
	collect := func(items []struct {
		ID string `json:"id"`
	}) {
		for _, item := range items {
			id := strings.TrimSpace(item.ID)
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	collect(parsed.Data)
	if len(ids) == 0 {
		collect(parsed.Models)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Compare(a, b)
	})
	return ids, nil
}

// Models verwendet DefaultClient.Models.
func Models(ctx context.Context, provider Provider) ([]string, error) {
	return DefaultClient.Models(ctx, provider)
}

// Patient umschließt einen LLM-Aufruf mit der gestuften Retry-Schleife WAITS
// bei ErrUnavailable, abbrechbar über ctx sowie die Hooks llm.pace und llm.waiting.
func (c *Client) Patient(ctx context.Context, fn func(context.Context) (Response, error)) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	start := c.now()
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}

		res, err := fn(ctx)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		if errors.Is(err, ErrStreamLost) || !IsUnavailable(err) {
			return Response{}, err
		}

		elapsed := c.now().Sub(start)
		wait := WaitForAttempt(attempt, elapsed)
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.RetryAfter > wait && attempt >= 1 {
			retryAfter := httpErr.RetryAfter
			if maxWait := maxWaitDuration(); maxWait > 0 && retryAfter > maxWait {
				retryAfter = maxWait
			}
			if retryAfter > wait {
				wait = retryAfter
			}
		}

		paceRes, paceErr := c.hooks().InvokeContext(ctx, "llm.pace", func(_ context.Context, _ *core.Call) (any, error) {
			return true, nil
		}, attempt+1, wait, err)
		if paceErr != nil {
			return Response{}, paceErr
		}
		if cont, ok := paceRes.(bool); ok && !cont {
			return Response{}, err
		}
		if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
			wait = customWait
		}

		if attempt >= 1 {
			_, waitErr := c.hooks().InvokeContext(ctx, "llm.waiting", func(_ context.Context, _ *core.Call) (any, error) {
				return nil, nil
			}, wait, err, attempt+1)
			if waitErr != nil {
				return Response{}, waitErr
			}
		}

		if wait > 0 {
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				return Response{}, sleepErr
			}
		}
	}
}

// Patient verwendet DefaultClient.Patient.
func Patient(ctx context.Context, fn func(context.Context) (Response, error)) (Response, error) {
	return DefaultClient.Patient(ctx, fn)
}

func buildChatPayload(req Request) map[string]any {
	payload := make(map[string]any)
	for k, v := range req.Body {
		payload[k] = cloneAnyValue(v)
	}
	if req.Model != "" {
		payload["model"] = req.Model
	}
	payload["messages"] = Plain(req.Messages)
	if len(req.Tools) > 0 {
		payload["tools"] = req.Tools
	} else {
		delete(payload, "tools")
	}
	payload["stream"] = true

	streamOpts := map[string]any{"include_usage": true}
	if existing, ok := payload["stream_options"].(map[string]any); ok {
		merged := maps.Clone(existing)
		merged["include_usage"] = true
		streamOpts = merged
	}
	payload["stream_options"] = streamOpts
	return payload
}

// SSEErrorPayload beschreibt ein strukturiertes Fehlerobjekt innerhalb eines SSE-Streams.
type SSEErrorPayload struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
	Status  int    `json:"status"`
}

type sseErrorPayload = SSEErrorPayload

// ErrStopSSE signalisiert StreamSSE, das Lesen des Streams regulär ohne Fehler zu beenden.
var ErrStopSSE = errors.New("SSE-Stream regulär beendet")

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func classifySSEMeta(s string) int {
	meta := strings.ToLower(strings.TrimSpace(s))
	if meta == "" {
		return 0
	}
	switch {
	case containsAny(meta, "rate_limit", "too_many_requests"):
		return http.StatusTooManyRequests
	case containsAny(meta, "timeout", "timed_out"):
		return http.StatusRequestTimeout
	case containsAny(meta, "overloaded", "service_unavailable", "server_error", "internal_error", "bad_gateway", "upstream"):
		return http.StatusServiceUnavailable
	case containsAny(meta, "authentication", "invalid_api_key", "unauthorized"):
		return http.StatusUnauthorized
	case containsAny(meta, "permission", "forbidden"):
		return http.StatusForbidden
	case containsAny(meta, "not_found", "model_not_found"):
		return http.StatusNotFound
	case containsAny(meta, "invalid", "context_length", "bad_request", "unsupported", "quota", "billing", "content_filter"):
		return http.StatusBadRequest
	default:
		return 0
	}
}

// SSEErrorToHTTPError bildet einen SSE-Fehler auf ein klassifiziertes HTTPError ab.
func SSEErrorToHTTPError(e *SSEErrorPayload) *HTTPError {
	return sseErrorToHTTPError(e)
}

func sseErrorToHTTPError(e *sseErrorPayload) *HTTPError {
	body := strings.TrimSpace(e.Message)
	var codeStr string
	status := 0

	switch v := e.Code.(type) {
	case float64:
		if v == math.Trunc(v) && v >= 400 && v <= 599 {
			status = int(v)
		}
	case string:
		codeStr = strings.TrimSpace(v)
		if parsed, err := strconv.Atoi(codeStr); err == nil && parsed >= 400 && parsed <= 599 {
			status = parsed
		}
	}
	if status == 0 && e.Status >= 400 && e.Status <= 599 {
		status = e.Status
	}

	// Spezifischer Fehlercode hat Vorrang vor dem allgemeineren Typ (z. B. type="server_error", code="invalid_...").
	if status == 0 {
		status = classifySSEMeta(codeStr)
	}
	if status == 0 {
		status = classifySSEMeta(e.Type)
	}

	if status == 0 {
		lowerBody := strings.ToLower(body)
		switch {
		case containsAny(lowerBody, "rate limit", "too many requests"):
			status = http.StatusTooManyRequests
		case containsAny(lowerBody, "timeout", "timed out"):
			status = http.StatusRequestTimeout
		case containsAny(lowerBody, "overloaded", "temporarily unavailable", "service unavailable", "internal server error", "bad gateway", "upstream", "connection reset", "disconnected", "try again"):
			status = http.StatusServiceUnavailable
		case containsAny(lowerBody, "unauthorized", "invalid api key", "authentication"):
			status = http.StatusUnauthorized
		case containsAny(lowerBody, "forbidden", "permission denied"):
			status = http.StatusForbidden
		case containsAny(lowerBody, "not found", "unknown model", "does not exist"):
			status = http.StatusNotFound
		case containsAny(lowerBody, "invalid", "bad request", "context length", "context_length", "maximum context", "unsupported", "not supported", "does not support", "quota", "billing", "content filter", "content_filter"):
			status = http.StatusBadRequest
		default:
			// Unbekannte SSE-Fehler ohne eindeutiges dauerhaftes Muster als vorübergehend behandeln.
			status = http.StatusServiceUnavailable
		}
	}

	if body == "" {
		parts := make([]string, 0, 2)
		if e.Type != "" {
			parts = append(parts, e.Type)
		}
		if codeStr != "" {
			parts = append(parts, codeStr)
		} else if e.Code != nil {
			parts = append(parts, fmt.Sprint(e.Code))
		}
		body = strings.Join(parts, ": ")
	}

	return &HTTPError{
		StatusCode: status,
		Code:       SanitizedHTTPErrorCode(status),
		Body:       body,
	}
}

type limitedStreamReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if l.remaining <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w: SSE-Stream überschreitet Limit", ErrResponseTooLarge)
		}
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if maxBytes > 0 && len(buf)+len(frag) > maxBytes {
			return "", fmt.Errorf("%w: SSE-Zeile größer als %d Bytes", ErrResponseTooLarge, maxBytes)
		}
		if err == nil {
			if len(buf) == 0 {
				return string(frag), nil
			}
			buf = append(buf, frag...)
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		if errors.Is(err, ErrResponseTooLarge) {
			return "", err
		}
		if len(buf) == 0 {
			return string(frag), err
		}
		buf = append(buf, frag...)
		return string(buf), err
	}
}

type sseToolCallDelta struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type sseDelta struct {
	Role             string             `json:"role"`
	Content          string             `json:"content"`
	ReasoningContent string             `json:"reasoning_content"`
	Reasoning        string             `json:"reasoning"`
	ToolCalls        []sseToolCallDelta `json:"tool_calls"`
}

type sseChoice struct {
	Index        int       `json:"index"`
	Delta        sseDelta  `json:"delta"`
	Message      *sseDelta `json:"message"`
	FinishReason *string   `json:"finish_reason"`
}

type sseUsage struct {
	PromptTokens             int      `json:"prompt_tokens"`
	CompletionTokens         int      `json:"completion_tokens"`
	TotalTokens              int      `json:"total_tokens"`
	PromptCacheHitTokens     int      `json:"prompt_cache_hit_tokens"`
	CacheCreationInputTokens int      `json:"cache_creation_input_tokens"`
	Cost                     *float64 `json:"cost"`
	PromptTokensDetails      *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

type sseChunk struct {
	ID      string           `json:"id"`
	Model   string           `json:"model"`
	Choices []sseChoice      `json:"choices"`
	Usage   *sseUsage        `json:"usage"`
	Error   *sseErrorPayload `json:"error"`
}

func hasNonSpaceRune(s string) bool {
	for _, r := range s {
		if !unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// StreamSSE liest einen Server-Sent-Events-Stream unter Einhaltung der Zeilen- und
// Stream-Größenlimits und ruft onEvent für jedes abgeschlossene Event auf.
func StreamSSE(ctx context.Context, body io.Reader, onEvent func(event, data string) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var bodyReader io.Reader = body
	if maxSSEStreamBytes > 0 {
		bodyReader = &limitedStreamReader{
			r:         body,
			remaining: int64(maxSSEStreamBytes),
		}
	}
	reader := bufio.NewReaderSize(bodyReader, 64*1024)
	var (
		eventName      string
		eventData      []string
		eventDataBytes int
	)

	flushEvent := func() error {
		if len(eventData) == 0 {
			eventName = ""
			return nil
		}
		joined := strings.Join(eventData, "\n")
		ev := eventName
		eventName = ""
		eventData = eventData[:0]
		eventDataBytes = 0
		if onEvent == nil {
			return nil
		}
		return onEvent(ev, joined)
	}

	for {
		line, readErr := readBoundedLine(reader, maxSSELineBytes)
		if len(line) > 0 {
			trimmedLine := strings.TrimRight(line, "\r\n")
			switch {
			case trimmedLine == "":
				if err := flushEvent(); err != nil {
					if errors.Is(err, ErrStopSSE) {
						return nil
					}
					return err
				}
			case strings.HasPrefix(trimmedLine, ":"):
				// SSE-Kommentar/Keep-Alive ignorieren
			case strings.HasPrefix(trimmedLine, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(trimmedLine, "event:"))
			case strings.HasPrefix(trimmedLine, "data:"):
				dataPart := strings.TrimPrefix(trimmedLine, "data:")
				dataPart = strings.TrimPrefix(dataPart, " ")
				if strings.TrimSpace(dataPart) == "[DONE]" && len(eventData) == 0 {
					if onEvent != nil {
						if err := onEvent(eventName, "[DONE]"); err != nil && !errors.Is(err, ErrStopSSE) {
							return err
						}
					}
					return nil
				}
				eventDataBytes += len(dataPart)
				if maxSSELineBytes > 0 && eventDataBytes > maxSSELineBytes {
					return fmt.Errorf("%w: SSE-Event überschreitet %d Bytes", ErrResponseTooLarge, maxSSELineBytes)
				}
				eventData = append(eventData, dataPart)
			}
		}

		if readErr != nil {
			if errors.Is(readErr, ErrResponseTooLarge) {
				return readErr
			}
			if err := flushEvent(); err != nil {
				if errors.Is(err, ErrStopSSE) {
					return nil
				}
				return err
			}
			if readErr == io.EOF {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return readErr
		}
	}
}

// ChatAPI implementiert die Standard-API "chat" (POST <url>/chat/completions mit SSE-Streaming).
func ChatAPI(ctx context.Context, client *Client, req Request) (Response, error) {
	if client == nil {
		client = DefaultClient
	}
	payload := buildChatPayload(req)
	resp, err := client.Fetch(ctx, req.Provider, http.MethodPost, "chat/completions", payload, req.Headers)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return Response{}, readHTTPError(resp)
	}

	var (
		role                  string
		model                 = req.Model
		contentBuf            strings.Builder
		reasoningBuf          strings.Builder
		pendingLeadingSpace   strings.Builder
		leadingWhitespaceDone bool
		toolCalls             []ToolCall
		hasToolCall           []bool
		usage                 Usage
		receivedToken         bool
		sawFinish             bool
		sawDone               bool
		bufferedBytes         int
	)
	addBuffered := func(n int) error {
		bufferedBytes += n
		return CheckBufferLimit(bufferedBytes)
	}

	flushText := func(s string) {
		if s == "" {
			return
		}
		contentBuf.WriteString(s)
		if req.OnText != nil {
			req.OnText(s)
		}
	}

	processPayload := func(rawPayload string) error {
		trimmed := strings.TrimSpace(rawPayload)
		if trimmed == "" {
			return nil
		}
		if trimmed == "[DONE]" {
			sawDone = true
			return ErrStopSSE
		}

		var chunk sseChunk
		if err := json.Unmarshal([]byte(trimmed), &chunk); err != nil {
			return fmt.Errorf("ungültiger SSE-Chunk: %w", err)
		}
		if chunk.Error != nil && (chunk.Error.Message != "" || chunk.Error.Type != "" || chunk.Error.Code != nil || chunk.Error.Status != 0) {
			httpErr := sseErrorToHTTPError(chunk.Error)
			if receivedToken {
				return fmt.Errorf("%w: %w", ErrStreamLost, httpErr)
			}
			return httpErr
		}

		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage != nil {
			usage.PromptTokens = chunk.Usage.PromptTokens
			usage.CompletionTokens = chunk.Usage.CompletionTokens
			usage.TotalTokens = chunk.Usage.TotalTokens
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CachedTokens > 0 {
				usage.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			} else if chunk.Usage.PromptCacheHitTokens > 0 {
				usage.CachedTokens = chunk.Usage.PromptCacheHitTokens
			}
			if chunk.Usage.PromptTokensDetails != nil && chunk.Usage.PromptTokensDetails.CacheWriteTokens > 0 {
				usage.CacheWriteTokens = chunk.Usage.PromptTokensDetails.CacheWriteTokens
			} else if chunk.Usage.CacheCreationInputTokens > 0 {
				usage.CacheWriteTokens = chunk.Usage.CacheCreationInputTokens
			}
			if chunk.Usage.Cost != nil {
				v := *chunk.Usage.Cost
				usage.ReportedCostUSD = &v
			}
		}

		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				sawFinish = true
			}
			delta := choice.Delta
			if choice.Message != nil && delta.Content == "" && len(delta.ToolCalls) == 0 && delta.ReasoningContent == "" && delta.Reasoning == "" && delta.Role == "" {
				delta = *choice.Message
			}
			if delta.Role != "" {
				role = delta.Role
			}

			reasoning := delta.ReasoningContent
			if reasoning == "" {
				reasoning = delta.Reasoning
			}
			if reasoning != "" {
				if err := addBuffered(len(reasoning)); err != nil {
					return err
				}
				receivedToken = true
				reasoningBuf.WriteString(reasoning)
				if req.OnThink != nil {
					req.OnThink(reasoning)
				}
			}

			if len(delta.ToolCalls) > 0 {
				receivedToken = true
				if !leadingWhitespaceDone {
					pendingLeadingSpace.Reset()
					leadingWhitespaceDone = true
				}
				for _, tcDelta := range delta.ToolCalls {
					client.Calling(ctx, tcDelta.Function.Name)
					idx := 0
					if tcDelta.Index != nil && *tcDelta.Index >= 0 {
						idx = *tcDelta.Index
					} else if len(toolCalls) > 0 {
						idx = len(toolCalls) - 1
					}
					if maxToolCallIndex > 0 && idx >= maxToolCallIndex {
						return fmt.Errorf("%w: Tool-Call-Index %d überschreitet Limit", ErrResponseTooLarge, idx)
					}
					if err := addBuffered(len(tcDelta.ID) + len(tcDelta.Type) + len(tcDelta.Function.Name) + len(tcDelta.Function.Arguments)); err != nil {
						return err
					}
					for len(toolCalls) <= idx {
						toolCalls = append(toolCalls, ToolCall{})
						hasToolCall = append(hasToolCall, false)
					}
					hasToolCall[idx] = true
					if tcDelta.ID != "" {
						toolCalls[idx].ID = tcDelta.ID
					}
					if tcDelta.Type != "" {
						toolCalls[idx].Type = tcDelta.Type
					}
					if tcDelta.Function.Name != "" {
						toolCalls[idx].Function.Name += tcDelta.Function.Name
					}
					if tcDelta.Function.Arguments != "" {
						toolCalls[idx].Function.Arguments += tcDelta.Function.Arguments
					}
				}
			}

			if delta.Content != "" {
				if err := addBuffered(len(delta.Content)); err != nil {
					return err
				}
				if leadingWhitespaceDone {
					receivedToken = true
					flushText(delta.Content)
				} else {
					combined := pendingLeadingSpace.String() + delta.Content
					if hasNonSpaceRune(combined) {
						pendingLeadingSpace.Reset()
						leadingWhitespaceDone = true
						receivedToken = true
						flushText(combined)
					} else {
						pendingLeadingSpace.WriteString(delta.Content)
					}
				}
			}
		}
		return nil
	}

	if err := StreamSSE(ctx, resp.Body, func(_, data string) error {
		return processPayload(data)
	}); err != nil {
		if errors.Is(err, ErrResponseTooLarge) || errors.Is(err, ErrStreamLost) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return Response{}, err
		}
		var httpErr *HTTPError
		if errors.As(err, &httpErr) {
			return Response{}, err
		}
		if receivedToken {
			return Response{}, fmt.Errorf("%w: %v", ErrStreamLost, err)
		}
		return Response{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}

	if !sawDone {
		if !receivedToken && !sawFinish {
			return Response{}, fmt.Errorf("%w: leerer SSE-Stream ohne Antwort", ErrUnavailable)
		}
		if !sawFinish {
			return Response{}, fmt.Errorf("%w: Stream ohne [DONE] beendet", ErrStreamLost)
		}
	}
	if role == "" {
		role = "assistant"
	}

	finalCalls := make([]ToolCall, 0, len(toolCalls))
	for i, tc := range toolCalls {
		if !hasToolCall[i] {
			continue
		}
		if tc.ID == "" {
			tc.ID = generateToolCallID()
		}
		if tc.Type == "" {
			tc.Type = "function"
		}
		finalCalls = append(finalCalls, tc)
	}

	if !leadingWhitespaceDone && pendingLeadingSpace.Len() > 0 && len(finalCalls) == 0 {
		flushText(pendingLeadingSpace.String())
		pendingLeadingSpace.Reset()
	}

	content := contentBuf.String()
	if len(finalCalls) > 0 {
		content = strings.TrimLeftFunc(content, unicode.IsSpace)
	}

	msg := Message{
		Role:      role,
		Content:   content,
		ToolCalls: finalCalls,
	}
	if reasoningBuf.Len() > 0 {
		msg.Extras = map[string]any{
			"llm.reasoning": reasoningBuf.String(),
		}
	}

	if req.OnCall != nil {
		for _, tc := range finalCalls {
			req.OnCall(tc)
		}
	}

	return Response{
		Message:  msg,
		Usage:    usage,
		Model:    model,
		Provider: req.Provider.Name,
	}, nil
}

func isToolUnsupportedError(err error) bool {
	if errors.Is(err, ErrStreamLost) {
		return false
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode != http.StatusBadRequest &&
		httpErr.StatusCode != http.StatusNotFound &&
		httpErr.StatusCode != http.StatusUnprocessableEntity &&
		httpErr.StatusCode != http.StatusNotImplemented {
		return false
	}
	lower := strings.ToLower(httpErr.Body)
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "tool") || strings.Contains(lower, "function_call") || strings.Contains(lower, "function calling") || strings.Contains(lower, "functions") {
		return true
	}
	return false
}

func (c *Client) usesTextTools(req Request) bool {
	if !req.Isolated && c != nil && c.WithoutTools(req.Provider) {
		return true
	}
	if cfg := c.config(); cfg != nil {
		if val, ok := cfg.Get("tools"); ok {
			if s, ok := val.(string); ok && strings.EqualFold(strings.TrimSpace(s), "text") {
				return true
			}
		}
	}
	return false
}

func (c *Client) applyCurrentHook(ctx context.Context, req Request) (Request, error) {
	initial := Current{
		Provider: req.Provider,
		Model:    req.Model,
		Body:     req.Body,
	}
	res, err := c.hooks().InvokeContext(ctx, "llm.current", func(_ context.Context, _ *core.Call) (any, error) {
		return initial, nil
	}, initial)
	if err != nil {
		return req, err
	}
	switch cur := res.(type) {
	case Current:
		if req.Provider.URL == "" && cur.Provider.URL != "" {
			req.Provider = cur.Provider
		} else if req.Provider.Name == "" && cur.Provider.Name != "" {
			req.Provider = cur.Provider
		}
		if req.Model == "" && cur.Model != "" {
			req.Model = cur.Model
		}
		if len(cur.Body) > 0 {
			if len(req.Body) == 0 {
				req.Body = cloneAnyValue(cur.Body).(map[string]any)
			} else {
				req.Body = core.DeepMerge(cloneAnyValue(cur.Body).(map[string]any), req.Body)
			}
		}
	case *Current:
		if cur != nil {
			if req.Provider.URL == "" && cur.Provider.URL != "" {
				req.Provider = cur.Provider
			} else if req.Provider.Name == "" && cur.Provider.Name != "" {
				req.Provider = cur.Provider
			}
			if req.Model == "" && cur.Model != "" {
				req.Model = cur.Model
			}
			if len(cur.Body) > 0 {
				if len(req.Body) == 0 {
					req.Body = cloneAnyValue(cur.Body).(map[string]any)
				} else {
					req.Body = core.DeepMerge(cloneAnyValue(cur.Body).(map[string]any), req.Body)
				}
			}
		}
	}
	return req, nil
}

func effectiveMaxRetries(maxRetries int) int {
	if maxRetries < 0 {
		return 0
	}
	if maxRetries == 0 {
		return 1
	}
	return maxRetries
}

func isTooManyRequestsError(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode == http.StatusTooManyRequests
}

func cloneHTTPErrorWithCode(httpErr *HTTPError) *HTTPError {
	if httpErr == nil {
		return nil
	}
	cp := *httpErr
	cp.Code = cp.SanitizedCode()
	return &cp
}

func isolatedRetryWait(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}
	shift := attempt - 1
	if shift > 6 {
		shift = 6
	}
	wait := 100 * time.Millisecond << uint(shift)
	if wait > 5*time.Second {
		return 5 * time.Second
	}
	return wait
}

func resolveIsolatedContextError(ctxErr, callErr error, lastHTTPError *HTTPError) (error, bool) {
	if errors.Is(ctxErr, context.Canceled) || errors.Is(callErr, context.Canceled) {
		return context.Canceled, true
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(callErr, context.DeadlineExceeded) {
		if lastHTTPError != nil {
			return lastHTTPError, true
		}
		if ctxErr != nil {
			return ctxErr, true
		}
		return callErr, true
	}
	return nil, false
}

func (c *Client) isolatedRetry(ctx context.Context, req Request, fn func(context.Context) (Response, error)) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	maxRetries := effectiveMaxRetries(req.MaxRetries)
	var lastHTTPError *HTTPError

	for attempt := 0; ; attempt++ {
		if resolved, done := resolveIsolatedContextError(ctx.Err(), nil, lastHTTPError); done {
			return Response{}, resolved
		}

		res, err := fn(ctx)
		if err == nil {
			return res, nil
		}

		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr != nil {
			sanitized := cloneHTTPErrorWithCode(httpErr)
			lastHTTPError = sanitized
			if directHTTP, ok := err.(*HTTPError); ok && directHTTP != nil {
				err = sanitized
			}
		}

		if resolved, done := resolveIsolatedContextError(ctx.Err(), err, lastHTTPError); done {
			return Response{}, resolved
		}
		if isTooManyRequestsError(err) || errors.Is(err, ErrStreamLost) || !IsUnavailable(err) {
			return Response{}, err
		}
		if attempt >= maxRetries {
			return Response{}, err
		}

		wait := isolatedRetryWait(attempt)
		paceRes, paceErr := c.hooks().InvokeContext(ctx, "llm.pace", func(_ context.Context, _ *core.Call) (any, error) {
			return true, nil
		}, attempt+1, wait, err)
		if paceErr != nil {
			if resolved, done := resolveIsolatedContextError(ctx.Err(), paceErr, lastHTTPError); done {
				return Response{}, resolved
			}
			return Response{}, paceErr
		}
		if cont, ok := paceRes.(bool); ok && !cont {
			return Response{}, err
		}
		if customWait, ok := paceRes.(time.Duration); ok && customWait >= 0 {
			wait = customWait
		}

		_, waitErr := c.hooks().InvokeContext(ctx, "llm.waiting", func(_ context.Context, _ *core.Call) (any, error) {
			return nil, nil
		}, wait, err, attempt+1)
		if waitErr != nil {
			if resolved, done := resolveIsolatedContextError(ctx.Err(), waitErr, lastHTTPError); done {
				return Response{}, resolved
			}
			return Response{}, waitErr
		}

		if wait > 0 {
			if sleepErr := c.sleep(ctx, wait); sleepErr != nil {
				if resolved, done := resolveIsolatedContextError(ctx.Err(), sleepErr, lastHTTPError); done {
					return Response{}, resolved
				}
				return Response{}, sleepErr
			}
		}
	}
}

func (c *Client) invokeAPI(ctx context.Context, apiFn APIFunc, req Request) (Response, error) {
	if req.Isolated {
		return c.isolatedRetry(ctx, req, func(callCtx context.Context) (Response, error) {
			return apiFn(callCtx, c, req)
		})
	}
	return c.Patient(ctx, func(callCtx context.Context) (Response, error) {
		if _, err := c.hooks().InvokeContext(callCtx, "llm.calling", nil, req); err != nil {
			return Response{}, err
		}
		return apiFn(callCtx, c, req)
	})
}

func (c *Client) invokeToolText(ctx context.Context, apiFn APIFunc, req Request) (Response, error) {
	textReq := req
	textReq.Messages = WriteWithConfig(c.config(), req.Messages, req.Tools)
	textReq.Tools = nil

	var streamFilter *StreamFilter
	origOnText := req.OnText
	origOnCall := req.OnCall
	if origOnText != nil || origOnCall != nil {
		streamFilter = VisibleStream(origOnText, origOnCall)
		textReq.OnText = streamFilter.Write
		textReq.OnCall = nil
	}

	resp, err := c.invokeAPI(ctx, apiFn, textReq)
	if err != nil {
		return Response{}, err
	}

	var calls []ToolCall
	if streamFilter != nil {
		streamFilter.Flush()
		calls = streamFilter.Calls()
	}

	visible, parsedCalls := Read(resp.Message.Text())
	resp.Message.Content = visible
	if len(calls) == 0 && len(parsedCalls) > 0 {
		calls = parsedCalls
		if origOnCall != nil {
			for _, tc := range calls {
				origOnCall(tc)
			}
		}
	}
	if len(calls) > 0 {
		resp.Message.ToolCalls = calls
	}
	return resp, nil
}

// Complete führt eine LLM-Anfrage über den passenden API-Adapter inklusive
// llm.current-Merge, Patient-Retry, automatischem tooltext-Fallback und
// llm.complete-Hook aus.
//
// Hinweis für Plugin-Autoren: Der Hook "llm.complete" wird auch bei
// fehlgeschlagenen API-Aufrufen ausgelöst (mit leerer Response{} und gesetztem
// call.Err != nil sowie Request als zweitem Argument). After-Hooks auf
// "llm.complete" müssen daher stets call.Err prüfen, bevor sie call.Result
// bzw. Response auswerten.
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	if c == nil {
		c = DefaultClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var (
		prepared Request
		err      error
	)
	if req.Isolated {
		if strings.TrimSpace(req.Provider.Name) == "" {
			return Response{}, errors.New("isolierter LLM-Aufruf erfordert einen Provider-Namen")
		}
		if strings.TrimSpace(req.Model) == "" {
			return Response{}, errors.New("isolierter LLM-Aufruf erfordert ein Modell")
		}
		prepared = req
		ctx = WithIsolatedContext(ctx)
	} else {
		prepared, err = c.applyCurrentHook(ctx, req)
		if err != nil {
			return Response{}, err
		}
	}
	prepared.Provider.Normalize()

	apiName := prepared.Provider.EffectiveAPI()
	apiRes, err := c.hooks().InvokeContext(ctx, "llm.api", func(_ context.Context, _ *core.Call) (any, error) {
		fn, ok := c.apiFunc(apiName)
		if !ok {
			return nil, fmt.Errorf("unbekannte Provider-API %q", apiName)
		}
		return fn, nil
	}, apiName, prepared)
	if err != nil {
		return Response{}, err
	}

	var apiFn APIFunc
	var directResp *Response
	switch v := apiRes.(type) {
	case APIFunc:
		apiFn = v
	case func(context.Context, *Client, Request) (Response, error):
		apiFn = APIFunc(v)
	case Response:
		directResp = &v
	case *Response:
		directResp = v
	}
	if apiFn == nil && directResp == nil {
		return Response{}, fmt.Errorf("unbekannte Provider-API %q", apiName)
	}

	var resp Response
	if directResp != nil {
		resp = *directResp
	} else if c.usesTextTools(prepared) {
		resp, err = c.invokeToolText(ctx, apiFn, prepared)
	} else {
		resp, err = c.invokeAPI(ctx, apiFn, prepared)
		if err != nil && !errors.Is(err, ErrStreamLost) && len(prepared.Tools) > 0 && isToolUnsupportedError(err) {
			if !prepared.Isolated {
				c.SetWithoutTools(prepared.Provider, true)
			}
			resp, err = c.invokeToolText(ctx, apiFn, prepared)
		}
	}
	if prepared.Isolated {
		if err != nil {
			return Response{}, err
		}
		return resp, nil
	}
	completeErr := err
	hookRes, hookErr := c.hooks().InvokeContext(ctx, "llm.complete", func(_ context.Context, _ *core.Call) (any, error) {
		if completeErr != nil {
			return Response{}, completeErr
		}
		return resp, nil
	}, resp, prepared, c)
	if hookErr != nil {
		return Response{}, hookErr
	}
	if r, ok := hookRes.(Response); ok {
		resp = r
	}
	return resp, nil
}

// Complete verwendet DefaultClient.Complete.
func Complete(ctx context.Context, req Request) (Response, error) {
	return DefaultClient.Complete(ctx, req)
}

// CompleteIsolated führt eine isolierte, deterministische LLM-Anfrage ohne
// llm.current-, llm.calling- und llm.complete-Hooks sowie ohne Mutation des
// Session-Zustands (withoutTools) und mit begrenzter Retry-Logik aus.
func (c *Client) CompleteIsolated(ctx context.Context, req Request) (Response, error) {
	req.Isolated = true
	return c.Complete(ctx, req)
}

// CompleteIsolated verwendet DefaultClient.CompleteIsolated.
func CompleteIsolated(ctx context.Context, req Request) (Response, error) {
	return DefaultClient.CompleteIsolated(ctx, req)
}

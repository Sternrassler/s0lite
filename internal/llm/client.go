package llm

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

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

// ErrRetryBudgetExceeded signalisiert, dass die maximale Anzahl oder Gesamtdauer von Retries erreicht wurde.
var ErrRetryBudgetExceeded = errors.New("LLM-Retry-Budget erschöpft")

// ErrLocalTimeout kennzeichnet ein lokales Client-Timeout vor dem ersten Stream-Event
// (z. B. ResponseHeaderTimeout oder SSE-Idle-Timeout vor dem ersten Chunk).
var ErrLocalTimeout = errors.New("lokales Timeout vor Antwort des LLM-Dienstes")

var (
	maxSSELineBytes        = 4 * 1024 * 1024
	maxSSEStreamBytes      = 64 * 1024 * 1024
	maxResponseBufferBytes = 32 * 1024 * 1024
	maxToolCallIndex       = 1024

	// DefaultMaxRetryAttempts begrenzt Patient()-Wiederholungen standardmäßig (NFR-B3).
	DefaultMaxRetryAttempts = 8
	// DefaultMaxRetryDuration begrenzt die Gesamtdauer von Patient()-Wiederholungen standardmäßig (NFR-B3).
	DefaultMaxRetryDuration = 15 * time.Minute
	// DefaultResponseHeaderTimeout verhindert endloses Hängen vor den HTTP-Antwort-Headern (NFR-B3).
	DefaultResponseHeaderTimeout = 300 * time.Second
	// DefaultSSEIdleTimeout begrenzt Pausen zwischen zwei SSE-Zeilen ohne Keep-Alive (NFR-B3).
	DefaultSSEIdleTimeout = 300 * time.Second
	// DefaultMaxLocalTimeoutRetries begrenzt Retries bei lokalen Pre-First-Token-Timeouts.
	DefaultMaxLocalTimeoutRetries = 2
	// DefaultLocalTimeoutRetryWait definiert die kurze Wartezeit vor einem wiederholten lokalen Timeout-Versuch.
	DefaultLocalTimeoutRetryWait = 5 * time.Second
	// DefaultRetryJitter streut Retry-Wartezeiten um ±20 % gegen Thundering-Herd-Effekte (NFR-B3).
	DefaultRetryJitter = 0.2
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
	StatusCode    int
	Code          string
	Body          string
	RetryAfter    time.Duration
	RawRetryAfter time.Duration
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
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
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
	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		return errors.Is(httpErr.Unwrap(), ErrUnavailable)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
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
	HTTPClient            *http.Client
	Hooks                 *core.HookRegistry
	Config                *core.Config
	APIs                  map[string]APIFunc
	Now                   func() time.Time
	Sleep                 func(context.Context, time.Duration) error
	MaxRetryAttempts      int           // 0 = DefaultMaxRetryAttempts / Config, <0 = unbegrenzt
	MaxRetryDuration      time.Duration // 0 = DefaultMaxRetryDuration / Config, <0 = unbegrenzt
	ResponseHeaderTimeout time.Duration // 0 = DefaultResponseHeaderTimeout / Config, <0 = deaktiviert
	SSEIdleTimeout        time.Duration // 0 = DefaultSSEIdleTimeout / Config, <0 = deaktiviert
	RetryJitter           float64       // 0 = DefaultRetryJitter / Config, <0 = deaktiviert
	jitterRand            func() float64

	mu                  sync.RWMutex
	withoutTools        map[string]bool
	cachedHTTPClient    *http.Client
	cachedHeaderTimeout time.Duration
	hasCachedHTTPClient bool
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

// EffectiveConfig liefert c.Config oder nil bei nil-Client.
func (c *Client) EffectiveConfig() *core.Config {
	if c == nil {
		return nil
	}
	return c.Config
}

func (c *Client) hooks() *core.HookRegistry {
	if c != nil && c.Hooks != nil {
		return c.Hooks
	}
	return nil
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

func newHTTPTransportWithHeaderTimeout(timeout time.Duration) *http.Transport {
	if timeout < 0 {
		timeout = 0
	}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		cloned := base.Clone()
		cloned.ResponseHeaderTimeout = timeout
		if cloned.TLSHandshakeTimeout == 0 || cloned.TLSHandshakeTimeout > 15*time.Second {
			cloned.TLSHandshakeTimeout = 15 * time.Second
		}
		return cloned
	}
	return &http.Transport{
		ResponseHeaderTimeout: timeout,
		TLSHandshakeTimeout:   15 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
}

func newDefaultHTTPTransport() *http.Transport {
	return newHTTPTransportWithHeaderTimeout(DefaultResponseHeaderTimeout)
}

var defaultHTTPClient = &http.Client{
	Transport:     newDefaultHTTPTransport(),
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
	timeout := c.responseHeaderTimeout()
	if tr, ok := defaultHTTPClient.Transport.(*http.Transport); ok && tr != nil && tr.ResponseHeaderTimeout == timeout {
		return defaultHTTPClient
	}
	if c == nil {
		return &http.Client{
			Transport:     newHTTPTransportWithHeaderTimeout(timeout),
			CheckRedirect: checkSafeRedirect,
		}
	}
	c.mu.RLock()
	if c.hasCachedHTTPClient && c.cachedHTTPClient != nil && c.cachedHeaderTimeout == timeout {
		client := c.cachedHTTPClient
		c.mu.RUnlock()
		return client
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasCachedHTTPClient && c.cachedHTTPClient != nil && c.cachedHeaderTimeout == timeout {
		return c.cachedHTTPClient
	}
	hc := &http.Client{
		Transport:     newHTTPTransportWithHeaderTimeout(timeout),
		CheckRedirect: checkSafeRedirect,
	}
	c.cachedHTTPClient = hc
	c.cachedHeaderTimeout = timeout
	c.hasCachedHTTPClient = true
	return hc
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

	_, authErr := c.hooks().InvokeContext(ctx, core.HookLLMAuth, func(_ context.Context, _ *core.Call) (any, error) {
		if resolvedKey != "" && req.Header.Get("Authorization") == "" {
			req.Header.Set("Authorization", "Bearer "+resolvedKey)
		}
		return req, nil
	}, req, provider, resolvedKey)
	if authErr != nil {
		return nil, authErr
	}

	res, fetchErr := c.hooks().InvokeContext(ctx, core.HookLLMFetch, func(callCtx context.Context, _ *core.Call) (any, error) {
		resp, err := c.httpClient().Do(req) //nolint:bodyclose // caller of Fetch owns and closes the returned response body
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
	if after, ok := strings.CutPrefix(effectiveKey, "$"); ok {
		envName := strings.TrimSpace(after)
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

// BuildProviderEnvOAuthContextHash erzeugt den deterministischen OAuth-Kontext-Hash aus Provider und Env-Tokens.
func BuildProviderEnvOAuthContextHash(prov Provider, accessToken, refreshToken string) string {
	return BuildAuthContextHash(
		prov.Name,
		prov.EffectiveAPI(),
		prov.URL,
		AuthModeOAuth,
		"oauth:env",
		accessToken+"\x00"+refreshToken,
	)
}

// EvaluateProviderEnvOAuthReadiness erstellt den OAuth-Context-Hash aus Provider + Env-Tokens
// und wertet die OAuth-Readiness einheitlich aus.
func EvaluateProviderEnvOAuthReadiness(
	prov Provider,
	accessToken, refreshToken string,
	expiresAt time.Time,
	hasExpiresAt bool,
	now time.Time,
	refreshSkew time.Duration,
	urlErr error,
) AuthReadiness {
	urlReason := ""
	if urlErr != nil {
		urlReason = urlErr.Error()
	}
	hash := BuildProviderEnvOAuthContextHash(prov, accessToken, refreshToken)
	return EvaluateOAuthReadiness(OAuthTokenState{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		HasExpiresAt: hasExpiresAt,
		Now:          now,
		RefreshSkew:  refreshSkew,
		URLValid:     urlErr == nil,
		URLReason:    urlReason,
	}, hash)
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

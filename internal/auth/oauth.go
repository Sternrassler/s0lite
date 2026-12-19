package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// RefreshSkew ist das Restlaufzeit-Fenster vor Ablauf, ab dem ein Token erneuert wird.
	RefreshSkew = 60 * time.Second
	// DefaultHTTPTimeout begrenzt Token-Endpoint-Aufrufe.
	DefaultHTTPTimeout = 20 * time.Second
	// DefaultLoginTimeout begrenzt interaktive Loopback-Logins.
	DefaultLoginTimeout = 10 * time.Minute
	maxTokenBodyBytes   = 1 << 20
)

// ErrNotAuthenticated wird zurückgegeben, wenn weder ein gültiges Access- noch ein Refresh-Token vorliegt.
var ErrNotAuthenticated = errors.New("nicht angemeldet: kein gültiges OAuth-Token vorhanden")

// TokenSet kapselt die gespeicherten OAuth-Tokens eines Providers/Servers.
type TokenSet struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
}

// Valid prüft, ob ein nicht-leeres Access-Token vorliegt und noch außerhalb des Refresh-Fensters liegt.
func (t TokenSet) Valid(now time.Time) bool {
	if strings.TrimSpace(t.AccessToken) == "" {
		return false
	}
	if t.ExpiresAt.IsZero() {
		return true
	}
	return now.Add(RefreshSkew).Before(t.ExpiresAt)
}

// TokenStore abstrahiert das persistente Speichern und Laden von OAuth-Tokens.
type TokenStore interface {
	Load(ctx context.Context, providerID string) (TokenSet, bool, error)
	Save(ctx context.Context, providerID string, tokens TokenSet) error
	Delete(ctx context.Context, providerID string) error
}

// FileTokenStore speichert Tokens pro Provider als JSON-Datei (0600) unterhalb eines Basisverzeichnisses.
type FileTokenStore struct {
	BaseDir string
}

// NewFileTokenStore erstellt einen FileTokenStore unter <baseDir>.
func NewFileTokenStore(baseDir string) *FileTokenStore {
	return &FileTokenStore{BaseDir: baseDir}
}

func sanitizeProviderID(id string) (string, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "", errors.New("auth: leere providerID")
	}
	var b strings.Builder
	for _, r := range trimmed {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	clean := b.String()
	if clean == "" || strings.Trim(clean, "_") == "" {
		return "", fmt.Errorf("auth: ungültige providerID %q", id)
	}
	return clean, nil
}

func (s *FileTokenStore) tokenPath(providerID string) (string, error) {
	if s == nil || strings.TrimSpace(s.BaseDir) == "" {
		return "", errors.New("auth: FileTokenStore.BaseDir ist leer")
	}
	safeID, err := sanitizeProviderID(providerID)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.BaseDir, "auth", safeID+".json"), nil
}

// Load lädt das gespeicherte TokenSet für providerID.
func (s *FileTokenStore) Load(ctx context.Context, providerID string) (TokenSet, bool, error) {
	if err := ctx.Err(); err != nil {
		return TokenSet{}, false, err
	}
	path, err := s.tokenPath(providerID)
	if err != nil {
		return TokenSet{}, false, err
	}
	var out TokenSet
	var found bool
	lockErr := core.Locked(path+".lock", func() error {
		data, readErr := os.ReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
		if unmarshalErr := json.Unmarshal(data, &out); unmarshalErr != nil {
			return fmt.Errorf("auth: Token-Datei %s ungültig: %w", path, unmarshalErr)
		}
		found = true
		return nil
	})
	return out, found, lockErr
}

// Save speichert das TokenSet atomar mit Dateirechten 0600 (Verzeichnis 0700).
func (s *FileTokenStore) Save(ctx context.Context, providerID string, tokens TokenSet) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := s.tokenPath(providerID)
	if err != nil {
		return err
	}
	return core.Locked(path+".lock", func() error {
		dir := filepath.Dir(path)
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return mkErr
		}
		data, marshalErr := json.MarshalIndent(tokens, "", "  ")
		if marshalErr != nil {
			return marshalErr
		}
		tmp, tmpErr := os.CreateTemp(dir, ".token-*.tmp")
		if tmpErr != nil {
			return tmpErr
		}
		tmpName := tmp.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.Remove(tmpName)
			}
		}()
		if chmodErr := tmp.Chmod(0o600); chmodErr != nil {
			_ = tmp.Close()
			return chmodErr
		}
		if _, writeErr := tmp.Write(append(data, '\n')); writeErr != nil {
			_ = tmp.Close()
			return writeErr
		}
		if closeErr := tmp.Close(); closeErr != nil {
			return closeErr
		}
		if renameErr := os.Rename(tmpName, path); renameErr != nil {
			return renameErr
		}
		cleanup = false
		return nil
	})
}

// Delete entfernt gespeicherte Tokens für providerID.
func (s *FileTokenStore) Delete(ctx context.Context, providerID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := s.tokenPath(providerID)
	if err != nil {
		return err
	}
	return core.Locked(path+".lock", func() error {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// OAuthConfig beschreibt einen OAuth2-Authorization-Code+PKCE-Provider.
type OAuthConfig struct {
	ProviderID      string
	AuthURL         string
	TokenURL        string
	ClientID        string
	ClientSecret    string
	Scopes          []string
	RedirectPath    string
	ExtraAuthParams map[string]string
}

func (c OAuthConfig) validateForRefresh() error {
	if strings.TrimSpace(c.ProviderID) == "" {
		return errors.New("auth: ProviderID fehlt")
	}
	if strings.TrimSpace(c.TokenURL) == "" {
		return errors.New("auth: TokenURL fehlt")
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return errors.New("auth: ClientID fehlt")
	}
	return nil
}

func (c OAuthConfig) validateForLogin() error {
	if err := c.validateForRefresh(); err != nil {
		return err
	}
	if strings.TrimSpace(c.AuthURL) == "" {
		return errors.New("auth: AuthURL fehlt")
	}
	return nil
}

// Manager verwaltet OAuth-Logins und automatischen Token-Refresh pro Provider.
type Manager struct {
	Store      TokenStore
	HTTPClient *http.Client
	Now        func() time.Time

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewManager erstellt einen OAuth-Manager mit dem gegebenen TokenStore.
func NewManager(store TokenStore) *Manager {
	return &Manager{
		Store: store,
		locks: make(map[string]*sync.Mutex),
	}
}

func (m *Manager) providerLock(providerID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.Mutex)
	}
	l, ok := m.locks[providerID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[providerID] = l
	}
	return l
}

func (m *Manager) now() time.Time {
	if m != nil && m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) httpClient() *http.Client {
	if m != nil && m.HTTPClient != nil {
		return m.HTTPClient
	}
	return &http.Client{Timeout: DefaultHTTPTimeout}
}

// GetToken liefert ein gültiges Access-Token oder erneuert es automatisch über das Refresh-Token.
func (m *Manager) GetToken(ctx context.Context, cfg OAuthConfig) (TokenSet, error) {
	if m == nil || m.Store == nil {
		return TokenSet{}, errors.New("auth: Manager/TokenStore ist nil")
	}
	if strings.TrimSpace(cfg.ProviderID) == "" {
		return TokenSet{}, errors.New("auth: ProviderID fehlt")
	}

	lock := m.providerLock(cfg.ProviderID)
	lock.Lock()
	defer lock.Unlock()

	tokens, ok, err := m.Store.Load(ctx, cfg.ProviderID)
	if err != nil {
		return TokenSet{}, err
	}
	if !ok {
		return TokenSet{}, ErrNotAuthenticated
	}
	if tokens.Valid(m.now()) {
		return tokens, nil
	}
	if strings.TrimSpace(tokens.RefreshToken) == "" {
		return TokenSet{}, ErrNotAuthenticated
	}
	if err := cfg.validateForRefresh(); err != nil {
		return TokenSet{}, err
	}
	return m.refreshLocked(ctx, cfg, tokens.RefreshToken)
}

// Refresh erneuert ein Token explizit mit dem gegebenen Refresh-Token und speichert das Ergebnis.
func (m *Manager) Refresh(ctx context.Context, cfg OAuthConfig, refreshToken string) (TokenSet, error) {
	if m == nil || m.Store == nil {
		return TokenSet{}, errors.New("auth: Manager/TokenStore ist nil")
	}
	if err := cfg.validateForRefresh(); err != nil {
		return TokenSet{}, err
	}
	if strings.TrimSpace(refreshToken) == "" {
		return TokenSet{}, errors.New("auth: refreshToken ist leer")
	}
	lock := m.providerLock(cfg.ProviderID)
	lock.Lock()
	defer lock.Unlock()
	return m.refreshLocked(ctx, cfg, refreshToken)
}

func (m *Manager) refreshLocked(ctx context.Context, cfg OAuthConfig, refreshToken string) (TokenSet, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", cfg.ClientID)
	if strings.TrimSpace(cfg.ClientSecret) != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}

	next, err := m.exchangeTokenForm(ctx, cfg.TokenURL, form)
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: Token-Refresh für %s fehlgeschlagen: %w", cfg.ProviderID, err)
	}
	if strings.TrimSpace(next.RefreshToken) == "" {
		next.RefreshToken = refreshToken
	}
	if len(next.Scopes) == 0 && len(cfg.Scopes) > 0 {
		next.Scopes = append([]string(nil), cfg.Scopes...)
	}
	if err := m.Store.Save(ctx, cfg.ProviderID, next); err != nil {
		return TokenSet{}, err
	}
	return next, nil
}

// StartLoopbackLogin führt einen OAuth2 Authorization-Code + PKCE-Flow über einen lokalen Loopback-Port durch.
func (m *Manager) StartLoopbackLogin(ctx context.Context, cfg OAuthConfig, openBrowser func(authURL string) error) (TokenSet, error) {
	if m == nil || m.Store == nil {
		return TokenSet{}, errors.New("auth: Manager/TokenStore ist nil")
	}
	if err := cfg.validateForLogin(); err != nil {
		return TokenSet{}, err
	}
	if openBrowser == nil {
		return TokenSet{}, errors.New("auth: openBrowser-Callback fehlt")
	}

	verifier, challenge, err := generatePKCE()
	if err != nil {
		return TokenSet{}, err
	}
	state, err := randomURLSafe(24)
	if err != nil {
		return TokenSet{}, err
	}

	redirectPath := cfg.RedirectPath
	if strings.TrimSpace(redirectPath) == "" {
		redirectPath = "/oauth/callback"
	}
	if !strings.HasPrefix(redirectPath, "/") {
		redirectPath = "/" + redirectPath
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: Loopback-Listener fehlgeschlagen: %w", err)
	}
	defer func() { _ = ln.Close() }()

	redirectURI := fmt.Sprintf("http://%s%s", ln.Addr().String(), redirectPath)

	type callbackResult struct {
		code string
		err  error
	}
	resCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc(redirectPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errParam := strings.TrimSpace(q.Get("error")); errParam != "" {
			desc := strings.TrimSpace(q.Get("error_description"))
			http.Error(w, "OAuth-Anmeldung abgelehnt.", http.StatusBadRequest)
			select {
			case resCh <- callbackResult{err: fmt.Errorf("auth: OAuth-Fehler %s (%s)", errParam, desc)}:
			default:
			}
			return
		}
		gotState := q.Get("state")
		if len(gotState) != len(state) || subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			http.Error(w, "Ungültiger OAuth-State.", http.StatusBadRequest)
			select {
			case resCh <- callbackResult{err: errors.New("auth: ungültiger OAuth-State im Callback")}:
			default:
			}
			return
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			http.Error(w, "OAuth-Code fehlt.", http.StatusBadRequest)
			select {
			case resCh <- callbackResult{err: errors.New("auth: Authorization-Code fehlt im Callback")}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body><h3>Anmeldung erfolgreich.</h3><p>Dieses Fenster kann geschlossen werden.</p></body></html>")
		select {
		case resCh <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	u, err := url.Parse(cfg.AuthURL)
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: ungültige AuthURL: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if len(cfg.Scopes) > 0 {
		q.Set("scope", strings.Join(cfg.Scopes, " "))
	}
	for k, v := range cfg.ExtraAuthParams {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()

	if err := openBrowser(u.String()); err != nil {
		return TokenSet{}, fmt.Errorf("auth: Browser-Aufruf fehlgeschlagen: %w", err)
	}

	loginCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		loginCtx, cancel = context.WithTimeout(ctx, DefaultLoginTimeout)
		defer cancel()
	}

	var code string
	select {
	case <-loginCtx.Done():
		return TokenSet{}, fmt.Errorf("auth: Anmeldung abgebrochen: %w", loginCtx.Err())
	case res := <-resCh:
		if res.err != nil {
			return TokenSet{}, res.err
		}
		code = res.code
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", cfg.ClientID)
	form.Set("code_verifier", verifier)
	if strings.TrimSpace(cfg.ClientSecret) != "" {
		form.Set("client_secret", cfg.ClientSecret)
	}

	tokens, err := m.exchangeTokenForm(loginCtx, cfg.TokenURL, form)
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: Token-Tausch für %s fehlgeschlagen: %w", cfg.ProviderID, err)
	}
	if len(tokens.Scopes) == 0 && len(cfg.Scopes) > 0 {
		tokens.Scopes = append([]string(nil), cfg.Scopes...)
	}

	lock := m.providerLock(cfg.ProviderID)
	lock.Lock()
	defer lock.Unlock()
	if err := m.Store.Save(loginCtx, cfg.ProviderID, tokens); err != nil {
		return TokenSet{}, err
	}
	return tokens, nil
}

type tokenEndpointPayload struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func (m *Manager) exchangeTokenForm(ctx context.Context, tokenURL string, form url.Values) (TokenSet, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenSet{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := m.httpClient().Do(req)
	if err != nil {
		return TokenSet{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBodyBytes))
	if err != nil {
		return TokenSet{}, err
	}

	var payload tokenEndpointPayload
	if len(body) > 0 {
		_ = json.Unmarshal(body, &payload)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if payload.Error != "" {
			return TokenSet{}, fmt.Errorf("HTTP %d (%s: %s)", resp.StatusCode, payload.Error, payload.ErrorDesc)
		}
		return TokenSet{}, fmt.Errorf("HTTP %d vom Token-Endpoint", resp.StatusCode)
	}
	if payload.Error != "" {
		return TokenSet{}, fmt.Errorf("%s: %s", payload.Error, payload.ErrorDesc)
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		return TokenSet{}, errors.New("Token-Endpoint lieferte kein access_token")
	}

	var expiresAt time.Time
	if payload.ExpiresIn > 0 {
		expiresAt = m.now().Add(time.Duration(payload.ExpiresIn) * time.Second)
	}
	var scopes []string
	if strings.TrimSpace(payload.Scope) != "" {
		scopes = strings.Fields(payload.Scope)
	}

	return TokenSet{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		TokenType:    payload.TokenType,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
	}, nil
}

func generatePKCE() (verifier string, challenge string, err error) {
	verifier, err = randomURLSafe(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomURLSafe(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

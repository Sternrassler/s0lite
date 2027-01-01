package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Sternrassler/s0lite/internal/core"
)

const (
	// DefaultDPoPMaxRetries begrenzt automatische DPoP-Retries bei use_dpop_nonce und invalid_dpop_proof.
	DefaultDPoPMaxRetries = 3

	dpopJWKCoordinateBytes = 32
	dpopSignatureBytes     = 64
)

// DPoPPublicJWK repräsentiert einen kanonischen öffentlichen EC-P-256-JWK ohne privates d-Feld.
type DPoPPublicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type dpopJWTHeader struct {
	Typ string        `json:"typ"`
	Alg string        `json:"alg"`
	JWK DPoPPublicJWK `json:"jwk"`
}

type dpopJWTClaims struct {
	JTI   string `json:"jti"`
	HTM   string `json:"htm"`
	HTU   string `json:"htu"`
	IAT   int64  `json:"iat"`
	Nonce string `json:"nonce,omitempty"`
	ATH   string `json:"ath,omitempty"`
}

// dpopProofOptions konfiguriert die Erzeugung eines DPoP-Proofs (RFC 9449).
type dpopProofOptions struct {
	Method      string
	URL         string
	JTI         string
	Nonce       string
	AccessToken string
	IssuedAt    time.Time
}

// DPoPTokenExchangeOptions konfiguriert einen DPoP-gesicherten OAuth-Token-Request mit Retry.
type DPoPTokenExchangeOptions struct {
	HTTPClient   *http.Client
	Endpoint     string
	Form         url.Values
	Key          *ecdsa.PrivateKey
	InitialNonce string
	JTI          string
	Now          func() time.Time
	MaxRetries   int
	ErrorPrefix  string
}

// DPoPTokenExchangeResult bündelt die Token-Antwort, den zuletzt vom Server gelieferten DPoP-Nonce
// sowie einen ggf. über den Server-Date-Header ermittelten Clock-Skew.
type DPoPTokenExchangeResult struct {
	Token     TokenResponse
	Nonce     string
	ClockSkew time.Duration
}

// OIDCIDTokenClaims enthält validierte Basis-Claims eines Google-OIDC-ID-Tokens.
type OIDCIDTokenClaims struct {
	Issuer    string
	Subject   string
	Email     string
	Audiences []string
	AZP       string
	Nonce     string
	ExpiresAt time.Time
}

// GenerateDPoPKey erzeugt ein neues ECDSA-P-256-Schlüsselpaar für DPoP (RFC 9449).
func GenerateDPoPKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("dpop: ECDSA-P-256-Schlüssel konnte nicht erzeugt werden: %w", err)
	}
	return key, nil
}

// GenerateOIDCNonce erzeugt ein kryptografisch zufälliges URL-sicheres Nonce für OIDC-Logins.
func GenerateOIDCNonce() (string, error) {
	nonce, err := generateRandomURLSafe(24)
	if err != nil {
		return "", fmt.Errorf("oidc: Nonce konnte nicht erzeugt werden: %w", err)
	}
	return nonce, nil
}

func p256PublicKeyBytes(key *ecdsa.PrivateKey) ([]byte, error) {
	if key == nil {
		return nil, errors.New("dpop: Privatschlüssel ist nil")
	}
	if key.Curve != elliptic.P256() {
		return nil, errors.New("dpop: nur ECDSA P-256 wird unterstützt")
	}
	if _, err := key.ECDH(); err != nil {
		return nil, fmt.Errorf("dpop: ungültiger P-256-Schlüssel: %w", err)
	}
	pubBytes, err := key.PublicKey.Bytes()
	if err != nil || len(pubBytes) != 1+2*dpopJWKCoordinateBytes || pubBytes[0] != 0x04 {
		return nil, errors.New("dpop: Public-Key-Koordinaten außerhalb P-256")
	}
	return pubBytes, nil
}

func validateP256PrivateKey(key *ecdsa.PrivateKey) error {
	_, err := p256PublicKeyBytes(key)
	return err
}

// PublicJWKFromDPoPKey erzeugt den kanonischen öffentlichen JWK (kty=EC, crv=P-256, 32-Byte x/y) ohne d-Feld.
func PublicJWKFromDPoPKey(key *ecdsa.PrivateKey) (DPoPPublicJWK, error) {
	pubBytes, err := p256PublicKeyBytes(key)
	if err != nil {
		return DPoPPublicJWK{}, err
	}
	xBuf := pubBytes[1 : 1+dpopJWKCoordinateBytes]
	yBuf := pubBytes[1+dpopJWKCoordinateBytes:]
	return DPoPPublicJWK{
		Kty: "EC",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(xBuf),
		Y:   base64.RawURLEncoding.EncodeToString(yBuf),
	}, nil
}

// MarshalDPoPKey serialisiert einen ECDSA-P-256-Schlüssel verlustfrei (PKCS#8 Base64URL) für die Persistenz.
func MarshalDPoPKey(key *ecdsa.PrivateKey) (string, error) {
	if err := validateP256PrivateKey(key); err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", fmt.Errorf("dpop: Schlüsselserialisierung fehlgeschlagen: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(der), nil
}

// ParseDPoPKey deserialisiert und validiert einen persistierten ECDSA-P-256-Schlüssel.
func ParseDPoPKey(raw string) (*ecdsa.PrivateKey, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("dpop: persistierter Schlüssel ist leer")
	}
	der, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		der, err = base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("dpop: ungültige Schlüsselkodierung: %w", err)
		}
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("dpop: PKCS#8-Schlüssel ungültig: %w", err)
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("dpop: erwarteter ECDSA-Schlüssel")
	}
	if err := validateP256PrivateKey(ecKey); err != nil {
		return nil, err
	}
	return ecKey, nil
}

// normalizeDPoPHTU entfernt Query- und Fragmentbestandteile aus rawURL gemäß RFC 9449 Abschnitt 4.2.
func normalizeDPoPHTU(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("dpop: htu-URL darf nicht leer sein")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("dpop: ungültige htu-URL: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", errors.New("dpop: htu-URL erfordert http/https und Host")
	}
	clean := url.URL{
		Scheme:  scheme,
		Host:    u.Host,
		Path:    u.Path,
		RawPath: u.RawPath,
	}
	return clean.String(), nil
}

// DPoPJTIForCode berechnet ein deterministisches jti als Base64URL-kodierten SHA-256-Digest des Authorization-Codes.
func DPoPJTIForCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// createDPoPProof erzeugt einen ES256-signierten dpop+jwt-Proof gemäß RFC 9449.
func createDPoPProof(key *ecdsa.PrivateKey, opts dpopProofOptions) (string, error) {
	jwk, err := PublicJWKFromDPoPKey(key)
	if err != nil {
		return "", err
	}
	method := strings.ToUpper(strings.TrimSpace(opts.Method))
	if method == "" {
		return "", errors.New("dpop: HTTP-Methode (htm) darf nicht leer sein")
	}
	htu, err := normalizeDPoPHTU(opts.URL)
	if err != nil {
		return "", err
	}
	jti := strings.TrimSpace(opts.JTI)
	if jti == "" {
		jti, err = generateRandomURLSafe(18)
		if err != nil {
			return "", fmt.Errorf("dpop: jti konnte nicht erzeugt werden: %w", err)
		}
	}
	iat := opts.IssuedAt
	if iat.IsZero() {
		iat = time.Now()
	}
	var ath string
	if opts.AccessToken != "" {
		sum := sha256.Sum256([]byte(opts.AccessToken))
		ath = base64.RawURLEncoding.EncodeToString(sum[:])
	}

	hdrBytes, err := json.Marshal(dpopJWTHeader{
		Typ: "dpop+jwt",
		Alg: "ES256",
		JWK: jwk,
	})
	if err != nil {
		return "", err
	}
	claimsBytes, err := json.Marshal(dpopJWTClaims{
		JTI:   jti,
		HTM:   method,
		HTU:   htu,
		IAT:   iat.Unix(),
		Nonce: strings.TrimSpace(opts.Nonce),
		ATH:   ath,
	})
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", fmt.Errorf("dpop: ES256-Signatur fehlgeschlagen: %w", err)
	}
	sigBytes, err := encodeES256Signature(r, s)
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sigBytes), nil
}

func encodeES256Signature(r, s *big.Int) ([]byte, error) {
	if r == nil || s == nil || r.Sign() < 0 || s.Sign() < 0 || r.BitLen() > 256 || s.BitLen() > 256 {
		return nil, errors.New("dpop: ungültige ES256-Signaturkomponenten")
	}
	var sig [dpopSignatureBytes]byte
	r.FillBytes(sig[:dpopJWKCoordinateBytes])
	s.FillBytes(sig[dpopJWKCoordinateBytes:])
	return sig[:], nil
}

type dpopAttemptResponse struct {
	statusCode int
	parsed     TokenResponse
	raw        []byte
	dpopNonce  string
	dateHeader string
	wwwAuth    string
}

func doDPoPTokenAttempt(
	ctx context.Context,
	httpClient *http.Client,
	endpoint string,
	encodedForm string,
	proof string,
) (dpopAttemptResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encodedForm))
	if err != nil {
		return dpopAttemptResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("DPoP", proof)

	resp, err := httpClient.Do(req)
	if err != nil {
		return dpopAttemptResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBodyBytes))
	if err != nil {
		return dpopAttemptResponse{}, err
	}
	var parsed TokenResponse
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return dpopAttemptResponse{
		statusCode: resp.StatusCode,
		parsed:     parsed,
		raw:        raw,
		dpopNonce:  strings.TrimSpace(resp.Header.Get("DPoP-Nonce")),
		dateHeader: strings.TrimSpace(resp.Header.Get("Date")),
		wwwAuth:    strings.TrimSpace(resp.Header.Get("WWW-Authenticate")),
	}, nil
}

func extractDPoPErrorCode(res dpopAttemptResponse) string {
	if code := strings.ToLower(strings.TrimSpace(ExtractOAuthErrorCode(res.parsed.Error))); code != "" {
		return code
	}
	lowerAuth := strings.ToLower(res.wwwAuth)
	if strings.Contains(lowerAuth, "use_dpop_nonce") {
		return "use_dpop_nonce"
	}
	if strings.Contains(lowerAuth, "invalid_dpop_proof") {
		return "invalid_dpop_proof"
	}
	return ""
}

// ExchangeDPoPToken führt einen DPoP-gesicherten OAuth-Token-Request mit begrenztem Retry
// für use_dpop_nonce (DPoP-Nonce-Header) und invalid_dpop_proof (Clock-Skew via Server-Date) aus.
func ExchangeDPoPToken(ctx context.Context, opts DPoPTokenExchangeOptions) (DPoPTokenExchangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	httpClient := DefaultHTTPClient(30*time.Second, opts.HTTPClient)
	prefix := strings.TrimSpace(opts.ErrorPrefix)
	if prefix == "" {
		prefix = "OAuth"
	}
	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = DefaultDPoPMaxRetries
	}
	encodedForm := opts.Form.Encode()
	currentNonce := strings.TrimSpace(opts.InitialNonce)
	var clockSkew time.Duration

	for attempt := 0; ; attempt++ {
		now := core.Now(opts.Now)
		proof, err := createDPoPProof(opts.Key, dpopProofOptions{
			Method:   http.MethodPost,
			URL:      opts.Endpoint,
			JTI:      opts.JTI,
			Nonce:    currentNonce,
			IssuedAt: now.Add(clockSkew),
		})
		if err != nil {
			return DPoPTokenExchangeResult{}, err
		}

		res, err := doDPoPTokenAttempt(ctx, httpClient, opts.Endpoint, encodedForm, proof)
		if err != nil {
			return DPoPTokenExchangeResult{}, err
		}
		if res.dpopNonce != "" {
			currentNonce = res.dpopNonce
		}
		if res.statusCode < 400 {
			if strings.TrimSpace(res.parsed.AccessToken) == "" {
				return DPoPTokenExchangeResult{}, fmt.Errorf("%s-Antwort enthält kein access_token", prefix)
			}
			return DPoPTokenExchangeResult{Token: res.parsed, Nonce: currentNonce, ClockSkew: clockSkew}, nil
		}

		errCode := extractDPoPErrorCode(res)
		switch errCode {
		case "use_dpop_nonce":
			if res.dpopNonce == "" {
				return DPoPTokenExchangeResult{}, fmt.Errorf("%s-DPoP-Fehler (HTTP %d): DPoP-Nonce-Header fehlt bei use_dpop_nonce", prefix, res.statusCode)
			}
			if attempt >= maxRetries {
				return DPoPTokenExchangeResult{}, fmt.Errorf("%s-DPoP-Retry-Budget erschöpft nach use_dpop_nonce (HTTP %d)", prefix, res.statusCode)
			}
		case "invalid_dpop_proof":
			serverTime, parseErr := http.ParseTime(res.dateHeader)
			if res.dateHeader == "" || parseErr != nil {
				return DPoPTokenExchangeResult{}, fmt.Errorf("%s-DPoP-Fehler (HTTP %d): invalid_dpop_proof ohne gültigen Server-Date-Header", prefix, res.statusCode)
			}
			if attempt >= maxRetries {
				return DPoPTokenExchangeResult{}, fmt.Errorf("%s-DPoP-Retry-Budget erschöpft nach invalid_dpop_proof (HTTP %d)", prefix, res.statusCode)
			}
			clockSkew = serverTime.Sub(core.Now(opts.Now))
		default:
			msg := ParseOAuthErrorMessage(res.parsed.Error, res.parsed.ErrorDesc, res.raw)
			return DPoPTokenExchangeResult{}, fmt.Errorf("%s-Token-Fehler (HTTP %d): %s", prefix, res.statusCode, msg)
		}
	}
}

type rawGoogleIDTokenClaims struct {
	Iss   string          `json:"iss"`
	Sub   string          `json:"sub"`
	Email string          `json:"email"`
	Aud   json.RawMessage `json:"aud"`
	AZP   json.RawMessage `json:"azp"`
	Nonce json.RawMessage `json:"nonce"`
	Exp   json.RawMessage `json:"exp"`
}

// ValidateGoogleIDToken prüft ein OIDC-ID-Token auf gültige 3-teilige JWT-Struktur,
// Google-Issuer (accounts.google.com), Audience == clientID (inkl. azp), Session-Nonce und exp > now.
func ValidateGoogleIDToken(idToken, expectedClientID, expectedNonce string, now time.Time) (OIDCIDTokenClaims, error) {
	trimmed := strings.TrimSpace(idToken)
	if trimmed == "" {
		return OIDCIDTokenClaims{}, errors.New("oidc: id_token fehlt")
	}
	clientID := strings.TrimSpace(expectedClientID)
	if clientID == "" {
		return OIDCIDTokenClaims{}, errors.New("oidc: erwartete client_id fehlt")
	}
	sessionNonce := strings.TrimSpace(expectedNonce)
	if sessionNonce == "" {
		return OIDCIDTokenClaims{}, errors.New("oidc: erwartete Session-Nonce fehlt")
	}

	claims, err := parseStrictJWTClaims(trimmed)
	if err != nil {
		return OIDCIDTokenClaims{}, err
	}

	if claims.Iss != "https://accounts.google.com" && claims.Iss != "accounts.google.com" {
		return OIDCIDTokenClaims{}, fmt.Errorf("oidc: unerwarteter id_token-Issuer %q", claims.Iss)
	}

	auds, azp, err := validateIDTokenAudience(claims, clientID)
	if err != nil {
		return OIDCIDTokenClaims{}, err
	}

	var gotNonce string
	if len(claims.Nonce) == 0 || json.Unmarshal(claims.Nonce, &gotNonce) != nil ||
		gotNonce == "" || len(gotNonce) != len(sessionNonce) ||
		subtle.ConstantTimeCompare([]byte(gotNonce), []byte(sessionNonce)) != 1 {
		return OIDCIDTokenClaims{}, errors.New("oidc: id_token-nonce stimmt nicht mit Session-Nonce überein")
	}

	expUnix, ok := parseIDTokenExp(claims.Exp)
	if !ok {
		return OIDCIDTokenClaims{}, errors.New("oidc: id_token enthält keinen gültigen exp-Claim")
	}
	if now.IsZero() {
		now = time.Now()
	}
	expTime := time.Unix(expUnix, 0)
	if !expTime.After(now) {
		return OIDCIDTokenClaims{}, errors.New("oidc: id_token ist abgelaufen")
	}

	return OIDCIDTokenClaims{
		Issuer:    claims.Iss,
		Subject:   claims.Sub,
		Email:     claims.Email,
		Audiences: auds,
		AZP:       azp,
		Nonce:     gotNonce,
		ExpiresAt: expTime,
	}, nil
}

func parseStrictJWTClaims(token string) (rawGoogleIDTokenClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return rawGoogleIDTokenClaims{}, errors.New("oidc: id_token hat keine gültige 3-teilige JWT-Struktur")
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return rawGoogleIDTokenClaims{}, fmt.Errorf("oidc: id_token-Header ungültig: %w", err)
	}
	var hdr map[string]json.RawMessage
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil || hdr == nil {
		return rawGoogleIDTokenClaims{}, errors.New("oidc: id_token-Header ist kein JSON-Objekt")
	}
	payRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return rawGoogleIDTokenClaims{}, fmt.Errorf("oidc: id_token-Payload ungültig: %w", err)
	}
	var payObj map[string]json.RawMessage
	if err := json.Unmarshal(payRaw, &payObj); err != nil || payObj == nil {
		return rawGoogleIDTokenClaims{}, errors.New("oidc: id_token-Payload ist kein JSON-Objekt")
	}
	var claims rawGoogleIDTokenClaims
	if err := json.Unmarshal(payRaw, &claims); err != nil {
		return rawGoogleIDTokenClaims{}, fmt.Errorf("oidc: id_token-Claims ungültig: %w", err)
	}
	if sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2]); err != nil || len(sigRaw) == 0 {
		return rawGoogleIDTokenClaims{}, errors.New("oidc: id_token-Signaturteil ungültig")
	}
	return claims, nil
}

func parseIDTokenExp(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
		return n, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && f > 0 {
		return int64(f), true
	}
	return 0, false
}

func validateIDTokenAudience(claims rawGoogleIDTokenClaims, clientID string) ([]string, string, error) {
	var auds []string
	var singleAud string
	if len(claims.Aud) == 0 {
		return nil, "", errors.New("oidc: id_token-aud fehlt")
	}
	if err := json.Unmarshal(claims.Aud, &singleAud); err == nil {
		if strings.TrimSpace(singleAud) != "" {
			auds = []string{singleAud}
		}
	} else {
		var listAud []string
		if err := json.Unmarshal(claims.Aud, &listAud); err != nil {
			return nil, "", errors.New("oidc: id_token-aud fehlt oder hat ungültigen Typ")
		}
		for _, item := range listAud {
			if strings.TrimSpace(item) == "" {
				return nil, "", errors.New("oidc: id_token-aud-Array enthält leeren Eintrag")
			}
			auds = append(auds, item)
		}
	}
	if !slices.Contains(auds, clientID) {
		return nil, "", errors.New("oidc: id_token-aud stimmt nicht mit client_id überein")
	}
	var azp string
	if len(claims.AZP) > 0 && string(claims.AZP) != "null" {
		if err := json.Unmarshal(claims.AZP, &azp); err != nil || strings.TrimSpace(azp) != clientID {
			return nil, "", errors.New("oidc: id_token-azp stimmt nicht mit client_id überein")
		}
	} else if len(auds) > 1 {
		return nil, "", errors.New("oidc: id_token-azp fehlt bei mehreren aud-Einträgen")
	}
	return auds, azp, nil
}

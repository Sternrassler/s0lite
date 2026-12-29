package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func decodeDPoPProofParts(t *testing.T, token string) (hdr map[string]any, claims map[string]any, sig []byte, signingInput string) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("DPoP Proof hat %d Teile, erwartet 3", len(parts))
	}
	hdrRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("Header Base64URL Decode: %v", err)
	}
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		t.Fatalf("Header JSON Unmarshal: %v", err)
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("Claims Base64URL Decode: %v", err)
	}
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatalf("Claims JSON Unmarshal: %v", err)
	}
	sig, err = base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("Signature Base64URL Decode: %v", err)
	}
	return hdr, claims, sig, parts[0] + "." + parts[1]
}

func verifyDPoPProofSignature(t *testing.T, token string) (map[string]any, map[string]any) {
	t.Helper()
	hdr, claims, sig, signingInput := decodeDPoPProofParts(t, token)
	if hdr["typ"] != "dpop+jwt" || hdr["alg"] != "ES256" {
		t.Fatalf("unerwarteter DPoP Header: %#v", hdr)
	}
	jwkMap, ok := hdr["jwk"].(map[string]any)
	if !ok {
		t.Fatalf("jwk fehlt im Header: %#v", hdr)
	}
	if _, hasD := jwkMap["d"]; hasD {
		t.Fatalf("Public-JWK darf kein privates d-Feld enthalten: %#v", jwkMap)
	}
	if jwkMap["kty"] != "EC" || jwkMap["crv"] != "P-256" {
		t.Fatalf("unerwarteter jwk kty/crv: %#v", jwkMap)
	}
	xRaw, err := base64.RawURLEncoding.DecodeString(jwkMap["x"].(string))
	if err != nil || len(xRaw) != 32 {
		t.Fatalf("jwk.x muss 32 Bytes dekodieren, len=%d err=%v", len(xRaw), err)
	}
	yRaw, err := base64.RawURLEncoding.DecodeString(jwkMap["y"].(string))
	if err != nil || len(yRaw) != 32 {
		t.Fatalf("jwk.y muss 32 Bytes dekodieren, len=%d err=%v", len(yRaw), err)
	}
	if len(sig) != 64 {
		t.Fatalf("ES256 IEEE P1363 Signatur muss 64 Bytes lang sein, bekam %d", len(sig))
	}
	uncompressed := make([]byte, 1+len(xRaw)+len(yRaw))
	uncompressed[0] = 0x04
	copy(uncompressed[1:], xRaw)
	copy(uncompressed[1+len(xRaw):], yRaw)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
	if err != nil {
		t.Fatalf("ParseUncompressedPublicKey fehlgeschlagen: %v", err)
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	digest := sha256.Sum256([]byte(signingInput))
	if !ecdsa.Verify(pub, digest[:], r, s) {
		t.Fatal("ecdsa.Verify für dpop+jwt fehlgeschlagen")
	}
	return hdr, claims
}

func makeSignedTestJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdrRaw, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	payRaw, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdrRaw) + "." +
		base64.RawURLEncoding.EncodeToString(payRaw) + "." +
		base64.RawURLEncoding.EncodeToString([]byte("test-sig"))
}

func TestDPoPKeygenPublicJWKPaddedAndRoundtrip(t *testing.T) {
	t.Parallel()

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey: %v", err)
	}
	if key.Curve != elliptic.P256() {
		t.Fatalf("unerwartete Kurve: %v", key.Curve)
	}

	jwk, err := PublicJWKFromDPoPKey(key)
	if err != nil {
		t.Fatalf("PublicJWKFromDPoPKey: %v", err)
	}
	jwkJSON, err := json.Marshal(jwk)
	if err != nil {
		t.Fatal(err)
	}
	var jwkMap map[string]any
	if err := json.Unmarshal(jwkJSON, &jwkMap); err != nil {
		t.Fatal(err)
	}
	if _, hasD := jwkMap["d"]; hasD {
		t.Fatalf("Public JWK enthält privates d-Feld: %s", string(jwkJSON))
	}
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		t.Fatalf("unerwarteter JWK: %+v", jwk)
	}

	// Zero-Padding auf exakt 32 Bytes testen (auch bei führendem 0x00-Byte).
	for {
		cand, genErr := GenerateDPoPKey()
		if genErr != nil {
			t.Fatal(genErr)
		}
		pubBytes, pubErr := cand.PublicKey.Bytes()
		if pubErr != nil {
			t.Fatal(pubErr)
		}
		if pubBytes[1] == 0 || pubBytes[1+dpopJWKCoordinateBytes] == 0 {
			paddedJWK, jwkErr := PublicJWKFromDPoPKey(cand)
			if jwkErr != nil {
				t.Fatal(jwkErr)
			}
			xb, _ := base64.RawURLEncoding.DecodeString(paddedJWK.X)
			yb, _ := base64.RawURLEncoding.DecodeString(paddedJWK.Y)
			if len(xb) != 32 || len(yb) != 32 {
				t.Fatalf("Zero-Padding fehlgeschlagen: len(x)=%d len(y)=%d", len(xb), len(yb))
			}
			if xb[0] != pubBytes[1] || yb[0] != pubBytes[1+dpopJWKCoordinateBytes] {
				t.Fatal("führendes Null-Byte beim Zero-Padding nicht erhalten")
			}
			break
		}
	}

	// Verlustfreier Serialisierungs-Roundtrip.
	encoded, err := MarshalDPoPKey(key)
	if err != nil {
		t.Fatalf("MarshalDPoPKey: %v", err)
	}
	decoded, err := ParseDPoPKey(encoded)
	if err != nil {
		t.Fatalf("ParseDPoPKey: %v", err)
	}
	if !decoded.Equal(key) {
		t.Fatal("Schlüssel-Roundtrip ist nicht verlustfrei")
	}

	// Ungültige Eingaben bei ParseDPoPKey ablehnen.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaDER, _ := x509.MarshalPKCS8PrivateKey(rsaKey)
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384DER, _ := x509.MarshalPKCS8PrivateKey(p384Key)

	for _, bad := range []string{
		"",
		"not-base64!!!",
		base64.RawURLEncoding.EncodeToString([]byte("invalid-der")),
		base64.RawURLEncoding.EncodeToString(rsaDER),
		base64.RawURLEncoding.EncodeToString(p384DER),
	} {
		if _, err := ParseDPoPKey(bad); err == nil {
			t.Fatalf("ParseDPoPKey hätte ungültigen Schlüssel %q ablehnen müssen", bad)
		}
	}
}

func TestDPoPProofCreationAndVerification(t *testing.T) {
	t.Parallel()

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_750_000_000, 0)

	// 1. Deterministisches JTI + htu ohne Query/Fragment + optionales nonce/ath.
	proof1, err := createDPoPProof(key, dpopProofOptions{
		Method:      "post",
		URL:         "https://oauth2.googleapis.com/token?foo=bar#frag",
		JTI:         DPoPJTIForCode("auth-code-123"),
		Nonce:       "srv-nonce-1",
		AccessToken: "ya29.access-token",
		IssuedAt:    now,
	})
	if err != nil {
		t.Fatalf("CreateDPoPProof #1: %v", err)
	}
	_, claims1 := verifyDPoPProofSignature(t, proof1)
	if claims1["htm"] != "POST" {
		t.Fatalf("htm = %v, erwartet POST", claims1["htm"])
	}
	if claims1["htu"] != "https://oauth2.googleapis.com/token" {
		t.Fatalf("htu = %v, Query/Fragment nicht entfernt", claims1["htu"])
	}
	if claims1["nonce"] != "srv-nonce-1" {
		t.Fatalf("nonce = %v, erwartet srv-nonce-1", claims1["nonce"])
	}
	expectedATH := sha256.Sum256([]byte("ya29.access-token"))
	if claims1["ath"] != base64.RawURLEncoding.EncodeToString(expectedATH[:]) {
		t.Fatalf("ath unerwartet: %v", claims1["ath"])
	}
	if int64(claims1["iat"].(float64)) != now.Unix() {
		t.Fatalf("iat = %v, erwartet %d", claims1["iat"], now.Unix())
	}

	// Deterministisches JTI bleibt bei identischem Code identisch.
	proof1b, err := createDPoPProof(key, dpopProofOptions{
		Method:   "POST",
		URL:      "https://oauth2.googleapis.com/token",
		JTI:      DPoPJTIForCode("auth-code-123"),
		IssuedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, claims1b := verifyDPoPProofSignature(t, proof1b)
	if claims1["jti"] != claims1b["jti"] {
		t.Fatalf("deterministisches jti weicht ab: %v vs %v", claims1["jti"], claims1b["jti"])
	}

	// 2. Zufälliges JTI bei leerem JTI-Feld.
	pRandA, err := createDPoPProof(key, dpopProofOptions{Method: "POST", URL: "https://oauth2.googleapis.com/token", IssuedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	pRandB, err := createDPoPProof(key, dpopProofOptions{Method: "POST", URL: "https://oauth2.googleapis.com/token", IssuedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	_, cRandA := verifyDPoPProofSignature(t, pRandA)
	_, cRandB := verifyDPoPProofSignature(t, pRandB)
	if cRandA["jti"] == "" || cRandB["jti"] == "" || cRandA["jti"] == cRandB["jti"] {
		t.Fatalf("zufällige jti müssen eindeutig sein: %v vs %v", cRandA["jti"], cRandB["jti"])
	}
	if _, hasATH := cRandA["ath"]; hasATH {
		t.Fatalf("ath darf ohne AccessToken nicht gesetzt sein: %#v", cRandA)
	}
}

func TestDPoPTokenExchangeRetriesAndBudget(t *testing.T) {
	t.Parallel()

	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	localNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	serverNow := localNow.Add(2 * time.Hour)

	t.Run("combined invalid_dpop_proof and use_dpop_nonce succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			proof := r.Header.Get("DPoP")
			_, claims := verifyDPoPProofSignature(t, proof)

			switch n {
			case 1:
				w.Header().Set("Date", serverNow.Format(http.TimeFormat))
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
			case 2:
				gotIAT := int64(claims["iat"].(float64))
				if gotIAT != serverNow.Unix() {
					t.Fatalf("Clock-Skew nicht korrigiert: got iat=%d want=%d", gotIAT, serverNow.Unix())
				}
				w.Header().Set("DPoP-Nonce", "nonce-step-2")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
			case 3:
				if claims["nonce"] != "nonce-step-2" {
					t.Fatalf("DPoP-Nonce nicht übernommen: %v", claims["nonce"])
				}
				w.Header().Set("DPoP-Nonce", "nonce-final")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "at-ok",
					"refresh_token": "rt-ok",
					"id_token":      "id-tok-123",
					"expires_in":    3600,
				})
			default:
				t.Fatalf("unerwarteter Versuch %d", n)
			}
		}))
		defer srv.Close()

		res, err := ExchangeDPoPToken(context.Background(), DPoPTokenExchangeOptions{
			HTTPClient:  srv.Client(),
			Endpoint:    srv.URL + "/token",
			Form:        url.Values{"grant_type": {"authorization_code"}, "code": {"c1"}},
			Key:         key,
			JTI:         DPoPJTIForCode("c1"),
			Now:         func() time.Time { return localNow },
			ErrorPrefix: "Ultra",
		})
		if err != nil {
			t.Fatalf("ExchangeDPoPToken fehlgeschlagen: %v", err)
		}
		if res.Token.AccessToken != "at-ok" || res.Token.IDToken != "id-tok-123" || res.Nonce != "nonce-final" || res.ClockSkew != 2*time.Hour {
			t.Fatalf("unerwartetes Exchange-Ergebnis: %+v", res)
		}
	})

	t.Run("negative clock skew (fast local clock) returns negative ClockSkew", func(t *testing.T) {
		var attempts atomic.Int32
		behindServerNow := localNow.Add(-2 * time.Hour)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			_, claims := verifyDPoPProofSignature(t, r.Header.Get("DPoP"))
			if n == 1 {
				w.Header().Set("Date", behindServerNow.Format(http.TimeFormat))
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
				return
			}
			if int64(claims["iat"].(float64)) != behindServerNow.Unix() {
				t.Fatalf("negativer Clock-Skew nicht korrigiert: got iat=%v want=%d", claims["iat"], behindServerNow.Unix())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "at-fast-clock",
				"expires_in":   3600,
			})
		}))
		defer srv.Close()

		res, err := ExchangeDPoPToken(context.Background(), DPoPTokenExchangeOptions{
			HTTPClient: srv.Client(),
			Endpoint:   srv.URL + "/token",
			Form:       url.Values{"grant_type": {"authorization_code"}, "code": {"c-fast"}},
			Key:        key,
			Now:        func() time.Time { return localNow },
		})
		if err != nil {
			t.Fatalf("ExchangeDPoPToken bei vorgehender Uhr fehlgeschlagen: %v", err)
		}
		if res.ClockSkew != -2*time.Hour {
			t.Fatalf("ClockSkew = %v, erwartet -2h", res.ClockSkew)
		}
	})

	t.Run("use_dpop_nonce without header fails immediately", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
		}))
		defer srv.Close()

		_, err := ExchangeDPoPToken(context.Background(), DPoPTokenExchangeOptions{
			HTTPClient: srv.Client(),
			Endpoint:   srv.URL,
			Form:       url.Values{"grant_type": {"refresh_token"}},
			Key:        key,
		})
		if err == nil || !strings.Contains(err.Error(), "DPoP-Nonce-Header fehlt") {
			t.Fatalf("erwarteter Fehler bei fehlendem DPoP-Nonce-Header, bekam: %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("erwartete genau 1 Versuch ohne Retry, bekam %d", attempts.Load())
		}
	})

	t.Run("invalid_dpop_proof with invalid Date header fails immediately", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("Date", "not-a-valid-http-date")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_dpop_proof"})
		}))
		defer srv.Close()

		_, err := ExchangeDPoPToken(context.Background(), DPoPTokenExchangeOptions{
			HTTPClient: srv.Client(),
			Endpoint:   srv.URL,
			Form:       url.Values{"grant_type": {"refresh_token"}},
			Key:        key,
		})
		if err == nil || !strings.Contains(err.Error(), "Server-Date-Header") {
			t.Fatalf("erwarteter Fehler bei ungültigem Date-Header, bekam: %v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("erwartete genau 1 Versuch ohne Retry, bekam %d", attempts.Load())
		}
	})

	t.Run("retry budget exhausted aborts cleanly", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.Header().Set("DPoP-Nonce", "always-new")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "use_dpop_nonce"})
		}))
		defer srv.Close()

		_, err := ExchangeDPoPToken(context.Background(), DPoPTokenExchangeOptions{
			HTTPClient: srv.Client(),
			Endpoint:   srv.URL,
			Form:       url.Values{"grant_type": {"refresh_token"}},
			Key:        key,
			MaxRetries: 2,
		})
		if err == nil || !strings.Contains(err.Error(), "Retry-Budget erschöpft") {
			t.Fatalf("erwarteter Retry-Budget-Fehler, bekam: %v", err)
		}
		if attempts.Load() != 3 {
			t.Fatalf("erwartete 3 Versuche (1 initial + 2 Retries), bekam %d", attempts.Load())
		}
	})
}

func TestFileTokenStorePersistsDPoPFieldsAndOIDCIDTokenValidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store := NewFileTokenStore(dir)
	key, err := GenerateDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	marshaledKey, err := MarshalDPoPKey(key)
	if err != nil {
		t.Fatal(err)
	}
	want := TokenSet{
		AccessToken:  "ya29.ultra",
		RefreshToken: "1//ultra-rt",
		TokenType:    "DPoP",
		ExpiresAt:    time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC),
		Scopes:       []string{"openid", "email"},
		DPoPKey:      marshaledKey,
		DPoPNonce:    "nonce-abc",
	}
	if err := store.Save(context.Background(), "google-ai-ultra", want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "auth", "google-ai-ultra.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("Dateirechte = %o, erwartet 0600", info.Mode().Perm())
	}
	got, ok, err := store.Load(context.Background(), "google-ai-ultra")
	if err != nil || !ok {
		t.Fatalf("Load: ok=%v err=%v", ok, err)
	}
	if got.DPoPKey != want.DPoPKey || got.DPoPNonce != want.DPoPNonce {
		t.Fatalf("DPoP-Felder nicht erhalten: got=%+v want=%+v", got, want)
	}

	now := time.Unix(1_750_000_000, 0)
	validTok := makeSignedTestJWT(t, map[string]any{
		"iss":   "https://accounts.google.com",
		"aud":   "cid-1",
		"azp":   "cid-1",
		"nonce": "n-1",
		"exp":   now.Add(10 * time.Minute).Unix(),
		"sub":   "sub-1",
	})
	claims, err := ValidateGoogleIDToken(validTok, "cid-1", "n-1", now)
	if err != nil {
		t.Fatalf("ValidateGoogleIDToken gültig fehlgeschlagen: %v", err)
	}
	if claims.Subject != "sub-1" || claims.AZP != "cid-1" {
		t.Fatalf("unerwartete Claims: %+v", claims)
	}

	// Multi-Aud mit passendem azp sowie accounts.google.com ohne https.
	multiAudTok := makeSignedTestJWT(t, map[string]any{
		"iss":   "accounts.google.com",
		"aud":   []string{"other", "cid-1"},
		"azp":   "cid-1",
		"nonce": "n-1",
		"exp":   now.Add(5 * time.Minute).Unix(),
	})
	if _, err := ValidateGoogleIDToken(multiAudTok, "cid-1", "n-1", now); err != nil {
		t.Fatalf("Multi-Aud mit azp fehlgeschlagen: %v", err)
	}

	badCases := []struct {
		name  string
		token string
	}{
		{"leer", ""},
		{"zwei Teile", "abc.def"},
		{"vier Teile", "a.b.c.d"},
		{"falscher iss", makeSignedTestJWT(t, map[string]any{"iss": "https://evil.example", "aud": "cid-1", "nonce": "n-1", "exp": now.Add(time.Minute).Unix()})},
		{"falsches aud", makeSignedTestJWT(t, map[string]any{"iss": "https://accounts.google.com", "aud": "wrong-cid", "nonce": "n-1", "exp": now.Add(time.Minute).Unix()})},
		{"falsches azp", makeSignedTestJWT(t, map[string]any{"iss": "https://accounts.google.com", "aud": "cid-1", "azp": "evil-azp", "nonce": "n-1", "exp": now.Add(time.Minute).Unix()})},
		{"multi-aud ohne azp", makeSignedTestJWT(t, map[string]any{"iss": "https://accounts.google.com", "aud": []string{"other", "cid-1"}, "nonce": "n-1", "exp": now.Add(time.Minute).Unix()})},
		{"falsches nonce", makeSignedTestJWT(t, map[string]any{"iss": "https://accounts.google.com", "aud": "cid-1", "nonce": "wrong", "exp": now.Add(time.Minute).Unix()})},
		{"abgelaufen", makeSignedTestJWT(t, map[string]any{"iss": "https://accounts.google.com", "aud": "cid-1", "nonce": "n-1", "exp": now.Unix()})},
	}
	for _, tc := range badCases {
		if _, err := ValidateGoogleIDToken(tc.token, "cid-1", "n-1", now); err == nil {
			t.Fatalf("Fall %q hätte fehlschlagen müssen", tc.name)
		}
	}
}

# Plan: Google-Freischaltung für `google-ai-ultra` (`s0lite`)

## Ausgangslage
- `s0lite` implementiert den vollständigen `google-ai-ultra`-Flow (OAuth 2.0 PKCE, DPoP RFC 9449, OIDC-ID-Token-Prüfung, `POST /v1beta/interactions:createPerUserQuota`).
- Der Login gegen `https://accounts.google.com/o/oauth2/v2/auth` und der DPoP-Token-Exchange gegen `https://oauth2.googleapis.com/token` funktionieren.
- `interactions:createPerUserQuota` liefert `HTTP 404: Method not found.`, weil Google den Scope `https://www.googleapis.com/auth/generative-language.peruserquota` und den Endpunkt `interactions:createPerUserQuota` nur für explizit freigeschaltete OAuth-Clients (Allowlist) aktiviert.

## Schritte zur Freischaltung

### 1. Google Cloud Projekt & OAuth Consent Screen vorbereiten
1. In der Google Cloud Console das Zielprojekt (z. B. `thegrind` oder ein dediziertes `s0lite`-Projekt) öffnen.
2. Unter **APIs & Services → Enabled APIs** sicherstellen, dass die **Generative Language API** (`generativelanguage.googleapis.com`) aktiviert ist.
3. Unter **APIs & Services → OAuth consent screen**:
   - User Type: **External**.
   - App-Informationen (App-Name, Support-E-Mail, Developer-Kontakt) vollständig ausfüllen.
   - Scopes hinterlegen: `openid`, `email`, `profile`, `https://www.googleapis.com/auth/generative-language.peruserquota`.
   - Solange die App im Status **Testing** ist, eigenes Google-Konto (mit aktivem Google-AI-Ultra-Abo) unter **Test users** eintragen.

### 2. OAuth-Client (`Desktop app`) prüfen
1. Unter **APIs & Services → Credentials** einen OAuth-2.0-Client vom Typ **Desktop app** verwenden (nicht *Web application*).
2. `client_id` und `client_secret` in `~/.s0lite/config/.s0lite/.env` als `GOOGLE_OAUTH_CLIENT_ID` und `GOOGLE_OAUTH_CLIENT_SECRET` (oder `GOOGLE_AI_ULTRA_CLIENT_ID` / `GOOGLE_AI_ULTRA_CLIENT_SECRET`) hinterlegen.

### 3. Allowlist-Freischaltung bei Google beantragen
Da `generative-language.peruserquota` und `interactions:createPerUserQuota` nicht öffentlich per Self-Service freigeschaltet werden:
1. Über Googles Developer-Programm für Gemini-Integrationen (`https://ai.dev/connect` bzw. Google AI / Gemini API Developer Relations) die Freischaltung der `client_id` für den **Google AI Ultra plan (`peruserquota` + `interactions:createPerUserQuota`)** anfragen.
2. Folgende bereits erfüllte Sicherheits- und Compliance-Anforderungen von `s0lite` im Antrag mitangeben:
   - **Client-Typ:** Desktop app mit Loopback-Redirect (`http://127.0.0.1:<port>/callback`) und PKCE (`S256`).
   - **Token-Bindung:** DPoP (RFC 9449, ES256) am Token-Endpoint inkl. `jti = base64url(sha256(code))` beim Code-Exchange sowie `use_dpop_nonce`- und `invalid_dpop_proof`-Retry-Handling.
   - **ID-Token-Validierung:** Prüfung von `iss`, `aud`, `nonce` und `exp`.
   - **Session-Lebensdauer:** Re-Login-Aufforderung bei `invalid_grant` / `unauthorized_client` (7-Tage-Limit).
3. Falls Google für den Produktivbetrieb eine OAuth-App-Verifizierung verlangt: Consent Screen von **Testing** auf **In production** umstellen und Verification inkl. Datenschutzerklärung/Homepage abschließen.

### 4. Verifikation nach Freischaltung
1. `s0lite` starten.
2. `/provider` → `google-ai-ultra` wählen und neuen Browser-Login durchführen.
3. `/model` → `gemini-4-hydrogen` (oder `gemini-helium`, `gemini-4-neon`, `gemini-4-carbon`, `gemini-3.5-flash-lite`) wählen.
4. Test-Prompt senden und prüfen, dass `POST /v1beta/interactions:createPerUserQuota` ohne `HTTP 404` antwortet.

## Alternativen bis zur Freischaltung
- **Gemini Developer API:** `gemini`-Preset mit `GEMINI_API_KEY` nutzen.
- **Andere konfigurierte Provider:** `anthropic`, `codex` oder `kimi`.

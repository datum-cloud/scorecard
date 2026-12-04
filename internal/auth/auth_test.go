package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const testClientID = "scorecard-test"

type fakeProvider struct {
	t      *testing.T
	server *httptest.Server
	key    *rsa.PrivateKey

	mu        sync.Mutex
	nonce     string
	challenge string
	email     string
	verified  bool
	nonceOut  string
	// omitEmailClaims leaves email and email_verified out of the ID token so
	// the callback must read them from UserInfo.
	omitEmailClaims bool
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{t: t, key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                                p.server.URL,
			"authorization_endpoint":                p.server.URL + "/authorize",
			"token_endpoint":                        p.server.URL + "/token",
			"jwks_uri":                              p.server.URL + "/keys",
			"userinfo_endpoint":                     p.server.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &key.PublicKey, KeyID: "test", Algorithm: "RS256", Use: "sig",
		}}})
	})
	mux.HandleFunc("/token", p.token)
	mux.HandleFunc("/userinfo", p.userinfo)
	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

// expect primes the provider with the login parameters the next token
// exchange must satisfy and the claims it will issue.
func (p *fakeProvider) expect(nonce, challenge, email string, verified bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonce, p.challenge, p.email, p.verified = nonce, challenge, email, verified
	p.nonceOut = nonce
}

func (p *fakeProvider) setIssuedNonce(n string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonceOut = n
}

func (p *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge {
		http.Error(w, "pkce verification failed", http.StatusBadRequest)
		return
	}
	now := time.Now()
	claims := map[string]any{
		"iss":            p.server.URL,
		"aud":            testClientID,
		"sub":            "user-1",
		"iat":            now.Unix(),
		"exp":            now.Add(time.Hour).Unix(),
		"nonce":          p.nonceOut,
		"email":          p.email,
		"email_verified": p.verified,
	}
	if p.omitEmailClaims {
		delete(claims, "email")
		delete(claims, "email_verified")
	}
	payload, _ := json.Marshal(claims)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key},
		(&jose.SignerOptions{}).WithHeader("kid", "test"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	idToken, err := obj.CompactSerialize()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"access_token": "access",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (p *fakeProvider) userinfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer access" {
		http.Error(w, "bad access token", http.StatusUnauthorized)
		return
	}
	writeJSON(w, map[string]any{
		"sub":            "user-1",
		"email":          p.email,
		"email_verified": p.verified,
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

var testKey = []byte(strings.Repeat("k", 32))

func newTestAuth(t *testing.T, p *fakeProvider) *Authenticator {
	t.Helper()
	a, err := New(context.Background(), Config{
		IssuerURL:          p.server.URL,
		ClientID:           testClientID,
		ClientSecret:       "secret",
		RedirectURL:        "https://scorecard.example/callback",
		AllowedEmailDomain: "Datum.net",
		SessionKey:         testKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func appHandler(a *Authenticator) http.Handler {
	mux := http.NewServeMux()
	a.Mount(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("home")) })
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /static/x.css", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("css")) })
	return a.Middleware(mux)
}

func do(h http.Handler, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// startLogin runs /login and returns the state cookie plus the authorize
// parameters the identity provider would see.
func startLogin(t *testing.T, h http.Handler) (*http.Cookie, url.Values) {
	t.Helper()
	rec := do(h, http.MethodGet, "/login")
	if rec.Code != http.StatusFound {
		t.Fatalf("/login status = %d, want 302", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := cookieNamed(rec, stateCookie)
	if state == nil {
		t.Fatal("/login did not set the state cookie")
	}
	return state, loc.Query()
}

func completeLogin(t *testing.T, p *fakeProvider, h http.Handler, state *http.Cookie, params url.Values) *httptest.ResponseRecorder {
	t.Helper()
	p.expect(params.Get("nonce"), params.Get("code_challenge"), p.email, p.verified)
	return do(h, http.MethodGet, "/callback?code=abc&state="+url.QueryEscape(params.Get("state")), state)
}

func TestDomainCheck(t *testing.T) {
	a := &Authenticator{domain: "datum.net"}
	cases := map[string]bool{
		"a@datum.net":          true,
		"A.B@DATUM.NET":        true,
		"a@evil.com":           false,
		"a@datum.net.evil.com": false,
		"a@sub.datum.net":      false,
		"a@datum.net@evil.com": false,
		"a@evildatum.net":      false,
		"@datum.net":           false,
		"no-at-sign.datum.net": false,
		"":                     false,
	}
	for email, want := range cases {
		if got := a.allowed(email); got != want {
			t.Errorf("allowed(%q) = %v, want %v", email, got, want)
		}
	}
}

func TestLoginFlowAllowsDomainMember(t *testing.T) {
	p := newFakeProvider(t)
	p.email, p.verified = "drew@datum.net", true
	a := newTestAuth(t, p)
	h := appHandler(a)

	state, params := startLogin(t, h)
	if params.Get("code_challenge_method") != "S256" || params.Get("nonce") == "" || params.Get("state") == "" {
		t.Fatalf("authorize params missing PKCE, nonce or state: %v", params)
	}
	rec := completeLogin(t, p, h, state, params)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("callback = %d %q, want 302 to /", rec.Code, rec.Body.String())
	}
	session := cookieNamed(rec, sessionCookie)
	if session == nil {
		t.Fatal("callback did not set the session cookie")
	}
	if !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode || session.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("session cookie attributes wrong: %+v", session)
	}
	if got := do(h, http.MethodGet, "/", session); got.Code != http.StatusOK || got.Body.String() != "home" {
		t.Fatalf("authenticated / = %d %q", got.Code, got.Body.String())
	}
}

func TestCallbackRejections(t *testing.T) {
	cases := []struct {
		name     string
		email    string
		verified bool
		nonce    string
		state    string
		want     int
	}{
		{name: "wrong domain", email: "a@evil.com", verified: true, want: http.StatusForbidden},
		{name: "unverified email", email: "a@datum.net", verified: false, want: http.StatusForbidden},
		{name: "nonce mismatch", email: "a@datum.net", verified: true, nonce: "other", want: http.StatusUnauthorized},
		{name: "state mismatch", email: "a@datum.net", verified: true, state: "forged", want: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newFakeProvider(t)
			p.email, p.verified = tc.email, tc.verified
			a := newTestAuth(t, p)
			h := appHandler(a)
			state, params := startLogin(t, h)
			nonce := params.Get("nonce")
			if tc.nonce != "" {
				nonce = tc.nonce
			}
			if tc.state != "" {
				params.Set("state", tc.state)
			}
			p.expect(nonce, params.Get("code_challenge"), tc.email, tc.verified)
			rec := do(h, http.MethodGet, "/callback?code=abc&state="+url.QueryEscape(params.Get("state")), state)
			if rec.Code != tc.want {
				t.Fatalf("callback = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if cookieNamed(rec, sessionCookie) != nil && rec.Code != http.StatusFound {
				t.Fatal("rejected callback still issued a session")
			}
		})
	}
}

func TestCallbackWithoutStateCookieFails(t *testing.T) {
	p := newFakeProvider(t)
	a := newTestAuth(t, p)
	h := appHandler(a)
	if rec := do(h, http.MethodGet, "/callback?code=abc&state=x"); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback without state cookie = %d, want 400", rec.Code)
	}
}

func TestTamperedSessionIsRejected(t *testing.T) {
	p := newFakeProvider(t)
	p.email, p.verified = "drew@datum.net", true
	a := newTestAuth(t, p)
	h := appHandler(a)
	state, params := startLogin(t, h)
	session := cookieNamed(completeLogin(t, p, h, state, params), sessionCookie)
	if session == nil {
		t.Fatal("no session cookie")
	}

	body, sig, _ := strings.Cut(session.Value, ".")
	payload, _ := base64.RawURLEncoding.DecodeString(body)
	forged := bytes.Replace(payload, []byte("drew@datum.net"), []byte("ceo@datum.net"), 1)
	cases := map[string]string{
		"payload edited":   base64.RawURLEncoding.EncodeToString(forged) + "." + sig,
		"signature edited": body + "." + base64.RawURLEncoding.EncodeToString([]byte("nope")),
		"no separator":     body,
		"empty":            "",
	}
	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			rec := do(h, http.MethodGet, "/", &http.Cookie{Name: sessionCookie, Value: v})
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
				t.Fatalf("tampered session got %d %q, want redirect to /login", rec.Code, rec.Header().Get("Location"))
			}
		})
	}

	a.now = func() time.Time { return time.Now().Add(sessionTTL + time.Minute) }
	if rec := do(h, http.MethodGet, "/", session); rec.Code != http.StatusFound {
		t.Fatalf("expired session got %d, want redirect", rec.Code)
	}
}

func TestMiddlewareExemptions(t *testing.T) {
	p := newFakeProvider(t)
	a := newTestAuth(t, p)
	h := appHandler(a)

	for _, path := range []string{"/healthz", "/static/x.css"} {
		if rec := do(h, http.MethodGet, path); rec.Code != http.StatusOK {
			t.Errorf("%s without session = %d, want 200", path, rec.Code)
		}
	}
	if rec := do(h, http.MethodGet, "/login"); rec.Code != http.StatusFound || rec.Header().Get("Location") == "/login" {
		t.Errorf("/login = %d %q, want redirect to the provider", rec.Code, rec.Header().Get("Location"))
	}
	if rec := do(h, http.MethodGet, "/"); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Errorf("/ without session = %d %q, want redirect to /login", rec.Code, rec.Header().Get("Location"))
	}
	if rec := do(h, http.MethodPost, "/refresh?week=2026-01-05"); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST without session = %d, want 401", rec.Code)
	}
}

func TestFromEnv(t *testing.T) {
	env := map[string]string{
		"SCORECARD_AUTH_DISABLED": "1",
	}
	get := func(k string) string { return env[k] }

	a, err := FromEnv(context.Background(), get, "127.0.0.1:8080")
	if err != nil || a != nil {
		t.Fatalf("disabled on loopback = %v, %v; want nil, nil", a, err)
	}
	if _, err := FromEnv(context.Background(), get, "localhost:8080"); err != nil {
		t.Fatalf("disabled on localhost: %v", err)
	}
	if _, err := FromEnv(context.Background(), get, "0.0.0.0:8080"); err == nil {
		t.Fatal("disabled on 0.0.0.0 must fail")
	}
	if _, err := FromEnv(context.Background(), get, ":8080"); err == nil {
		t.Fatal("disabled on all interfaces must fail")
	}

	delete(env, "SCORECARD_AUTH_DISABLED")
	if _, err := FromEnv(context.Background(), get, "127.0.0.1:8080"); err == nil {
		t.Fatal("missing session key must fail")
	}
	env["SCORECARD_SESSION_KEY"] = base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := FromEnv(context.Background(), get, "127.0.0.1:8080"); err == nil {
		t.Fatal("short session key must fail")
	}
}

func TestDecodeKey(t *testing.T) {
	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	for _, enc := range []string{base64.StdEncoding.EncodeToString(raw), base64.RawStdEncoding.EncodeToString(raw)} {
		got, err := decodeKey(enc)
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("decodeKey(%q) = %x, %v", enc, got, err)
		}
	}
	if _, err := decodeKey("!!!"); err == nil {
		t.Fatal("non-base64 key must fail")
	}
}

func TestLogoutClearsSession(t *testing.T) {
	p := newFakeProvider(t)
	a := newTestAuth(t, p)
	h := appHandler(a)
	state, params := startLogin(t, h)
	p.email, p.verified = "drew@datum.net", true
	session := cookieNamed(completeLogin(t, p, h, state, params), sessionCookie)
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(session)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	c := cookieNamed(rec, sessionCookie)
	if c == nil || c.MaxAge >= 0 {
		t.Fatalf("logout did not clear the session cookie: %v", c)
	}
}

func TestLogoutRequiresPOST(t *testing.T) {
	p := newFakeProvider(t)
	a := newTestAuth(t, p)
	h := appHandler(a)
	state, params := startLogin(t, h)
	p.email, p.verified = "drew@datum.net", true
	session := cookieNamed(completeLogin(t, p, h, state, params), sessionCookie)
	rec := do(h, http.MethodGet, "/logout", session)
	if rec.Code == http.StatusFound || rec.Code == http.StatusOK {
		t.Fatalf("GET /logout = %d, want refusal", rec.Code)
	}
	if c := cookieNamed(rec, sessionCookie); c != nil && c.MaxAge < 0 {
		t.Fatal("GET /logout cleared the session cookie")
	}
}

func TestLogoutRefusesCrossSite(t *testing.T) {
	p := newFakeProvider(t)
	a := newTestAuth(t, p)
	h := appHandler(a)
	state, params := startLogin(t, h)
	p.email, p.verified = "drew@datum.net", true
	session := cookieNamed(completeLogin(t, p, h, state, params), sessionCookie)

	cases := []struct {
		name   string
		header map[string]string
		want   int
	}{
		{name: "same-origin fetch metadata", header: map[string]string{"Sec-Fetch-Site": "same-origin"}, want: http.StatusFound},
		{name: "cross-site fetch metadata", header: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		{name: "same-site fetch metadata", header: map[string]string{"Sec-Fetch-Site": "same-site"}, want: http.StatusForbidden},
		{name: "none fetch metadata", header: map[string]string{"Sec-Fetch-Site": "none"}, want: http.StatusForbidden},
		{name: "no metadata, matching origin", header: map[string]string{"Origin": "https://scorecard.example"}, want: http.StatusFound},
		{name: "no metadata, foreign origin", header: map[string]string{"Origin": "https://evil.example"}, want: http.StatusForbidden},
		{name: "no metadata, no origin", header: map[string]string{}, want: http.StatusForbidden},
		{name: "no metadata, null origin", header: map[string]string{"Origin": "null"}, want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://scorecard.example/logout", nil)
			req.AddCookie(session)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("POST /logout = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestCallbackReadsEmailFromUserInfoWhenTokenOmitsIt(t *testing.T) {
	cases := []struct {
		name     string
		email    string
		verified bool
		want     int
	}{
		{name: "domain member", email: "a@datum.net", verified: true, want: http.StatusFound},
		{name: "wrong domain", email: "a@evil.com", verified: true, want: http.StatusForbidden},
		{name: "unverified email", email: "a@datum.net", verified: false, want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newFakeProvider(t)
			p.email, p.verified, p.omitEmailClaims = tc.email, tc.verified, true
			a := newTestAuth(t, p)
			h := appHandler(a)
			state, params := startLogin(t, h)
			rec := completeLogin(t, p, h, state, params)
			if rec.Code != tc.want {
				t.Fatalf("callback = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusFound && cookieNamed(rec, sessionCookie) == nil {
				t.Fatal("allowed callback did not set the session cookie")
			}
		})
	}
}

func TestCallbackRejectsUserInfoWithoutEmail(t *testing.T) {
	p := newFakeProvider(t)
	p.email, p.verified, p.omitEmailClaims = "", false, true
	a := newTestAuth(t, p)
	h := appHandler(a)
	state, params := startLogin(t, h)
	if rec := completeLogin(t, p, h, state, params); rec.Code != http.StatusForbidden {
		t.Fatalf("callback = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
}

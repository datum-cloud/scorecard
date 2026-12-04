package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	sessionCookie = "scorecard_session"
	stateCookie   = "scorecard_oidc"
	sessionTTL    = 12 * time.Hour
	stateTTL      = 10 * time.Minute
	minKeyBytes   = 32

	purposeSession = "session"
	purposeState   = "state"
)

var errBadCookie = errors.New("cookie is missing, tampered with or expired")

type Config struct {
	IssuerURL          string
	ClientID           string
	ClientSecret       string
	RedirectURL        string
	AllowedEmailDomain string
	SessionKey         []byte
}

type Authenticator struct {
	oauth    oauth2.Config
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	domain   string
	key      []byte
	now      func() time.Time
}

type session struct {
	Email   string `json:"e"`
	Expires int64  `json:"x"`
}

type emailClaims struct {
	Email         string `json:"email"`
	EmailVerified *bool  `json:"email_verified"`
}

type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"x"`
}

func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	domain := strings.ToLower(strings.TrimSpace(cfg.AllowedEmailDomain))
	switch {
	case cfg.IssuerURL == "", cfg.ClientID == "", cfg.ClientSecret == "", cfg.RedirectURL == "":
		return nil, errors.New("auth: issuer URL, client ID, client secret and redirect URL are required")
	case domain == "" || strings.Contains(domain, "@"):
		return nil, errors.New("auth: allowed email domain must be a bare domain such as datum.net")
	case len(cfg.SessionKey) < minKeyBytes:
		return nil, fmt.Errorf("auth: session key must be at least %d bytes", minKeyBytes)
	}

	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("auth: discover OIDC provider: %w", err)
	}

	return &Authenticator{
		oauth: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			RedirectURL:  cfg.RedirectURL,
			Endpoint:     provider.Endpoint(),
			Scopes:       []string{oidc.ScopeOpenID, "email"},
		},
		provider: provider,
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		domain:   domain,
		key:      cfg.SessionKey,
		now:      time.Now,
	}, nil
}

// FromEnv builds an Authenticator from SCORECARD_* environment variables.
// It returns (nil, nil) only when SCORECARD_AUTH_DISABLED=1 and listenAddr is
// a loopback address; disabling auth anywhere else is an error.
func FromEnv(ctx context.Context, getenv func(string) string, listenAddr string) (*Authenticator, error) {
	if getenv("SCORECARD_AUTH_DISABLED") == "1" {
		if !isLoopback(listenAddr) {
			return nil, fmt.Errorf("auth: SCORECARD_AUTH_DISABLED=1 is only allowed on a loopback listen address, got %q", listenAddr)
		}
		return nil, nil
	}

	key, err := decodeKey(getenv("SCORECARD_SESSION_KEY"))
	if err != nil {
		return nil, err
	}
	return New(ctx, Config{
		IssuerURL:          getenv("OIDC_ISSUER_URL"),
		ClientID:           getenv("OIDC_CLIENT_ID"),
		ClientSecret:       getenv("OIDC_CLIENT_SECRET"),
		RedirectURL:        getenv("OIDC_REDIRECT_URL"),
		AllowedEmailDomain: getenv("SCORECARD_ALLOWED_EMAIL_DOMAIN"),
		SessionKey:         key,
	})
}

func decodeKey(encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, errors.New("auth: SCORECARD_SESSION_KEY is required")
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, errors.New("auth: SCORECARD_SESSION_KEY must be base64")
	}
	if len(key) < minKeyBytes {
		return nil, fmt.Errorf("auth: SCORECARD_SESSION_KEY must decode to at least %d bytes", minKeyBytes)
	}
	return key, nil
}

func isLoopback(listenAddr string) bool {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Mount registers the sign-in, callback and sign-out routes on mux.
func (a *Authenticator) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /callback", a.callback)
	mux.HandleFunc("POST /logout", a.logout)
}

// Middleware requires a valid session for every path except /healthz,
// /static/, /login and /callback.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if exempt(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if _, err := a.SessionEmail(r); err != nil {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func exempt(path string) bool {
	switch path {
	case "/healthz", "/login", "/callback":
		return true
	}
	return strings.HasPrefix(path, "/static/")
}

// SessionEmail returns the signed-in email for a request with a valid session.
func (a *Authenticator) SessionEmail(r *http.Request) (string, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return "", errBadCookie
	}
	var s session
	if err := a.open(purposeSession, c.Value, &s); err != nil {
		return "", err
	}
	if s.Expires <= a.now().Unix() || !a.allowed(s.Email) {
		return "", errBadCookie
	}
	return s.Email, nil
}

func (a *Authenticator) login(w http.ResponseWriter, r *http.Request) {
	state, err := randomToken()
	if err != nil {
		http.Error(w, "sign-in unavailable", http.StatusInternalServerError)
		return
	}
	nonce, err := randomToken()
	if err != nil {
		http.Error(w, "sign-in unavailable", http.StatusInternalServerError)
		return
	}
	verifier := oauth2.GenerateVerifier()

	value, err := a.seal(purposeState, loginState{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		Expires:  a.now().Add(stateTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "sign-in unavailable", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(stateCookie, value, int(stateTTL.Seconds())))
	http.Redirect(w, r, a.oauth.AuthCodeURL(state,
		oidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
	), http.StatusFound)
}

func (a *Authenticator) callback(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, a.clearCookie(stateCookie))

	st, err := a.readState(r)
	if err != nil {
		http.Error(w, "sign-in expired; start again from /login", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 {
		http.Error(w, "sign-in state mismatch; start again from /login", http.StatusBadRequest)
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		http.Error(w, "sign-in was not completed", http.StatusBadRequest)
		return
	}

	token, err := a.oauth.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		log.Printf("auth: token exchange failed: %v", err)
		http.Error(w, "sign-in failed", http.StatusBadGateway)
		return
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		http.Error(w, "sign-in failed", http.StatusBadGateway)
		return
	}
	idToken, err := a.verifier.Verify(r.Context(), rawIDToken)
	if err != nil {
		log.Printf("auth: id token rejected: %v", err)
		http.Error(w, "sign-in failed", http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(st.Nonce)) != 1 {
		http.Error(w, "sign-in nonce mismatch", http.StatusUnauthorized)
		return
	}

	var claims emailClaims
	if err := idToken.Claims(&claims); err != nil {
		http.Error(w, "sign-in failed", http.StatusUnauthorized)
		return
	}
	if claims.Email == "" || claims.EmailVerified == nil {
		claims, err = a.userInfoClaims(r.Context(), token, idToken.Subject)
		if err != nil {
			log.Printf("auth: userinfo lookup failed: %v", err)
			http.Error(w, "sign-in failed", http.StatusBadGateway)
			return
		}
	}
	if claims.EmailVerified == nil || !*claims.EmailVerified {
		http.Error(w, "email address is not verified", http.StatusForbidden)
		return
	}
	if !a.allowed(claims.Email) {
		http.Error(w, "this account is not allowed to use the scorecard", http.StatusForbidden)
		return
	}

	value, err := a.seal(purposeSession, session{
		Email:   claims.Email,
		Expires: a.now().Add(sessionTTL).Unix(),
	})
	if err != nil {
		http.Error(w, "sign-in unavailable", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(sessionCookie, value, int(sessionTTL.Seconds())))
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *Authenticator) userInfoClaims(ctx context.Context, token *oauth2.Token, subject string) (emailClaims, error) {
	var claims emailClaims
	info, err := a.provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		return claims, err
	}
	if info.Subject != subject {
		return claims, errors.New("userinfo subject does not match the id token")
	}
	if err := info.Claims(&claims); err != nil {
		return claims, err
	}
	return claims, nil
}

func (a *Authenticator) logout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "sign-out must come from this site", http.StatusForbidden)
		return
	}
	http.SetCookie(w, a.clearCookie(sessionCookie))
	http.Redirect(w, r, "/", http.StatusFound)
}

// sameOrigin accepts a request the browser marks same-origin, or one without
// Sec-Fetch-Site whose Origin header names this host.
func sameOrigin(r *http.Request) bool {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "same-origin":
		return true
	case "":
		origin, err := url.Parse(r.Header.Get("Origin"))
		return err == nil && origin.Host != "" && origin.Host == r.Host
	default:
		return false
	}
}

func (a *Authenticator) readState(r *http.Request) (loginState, error) {
	var st loginState
	c, err := r.Cookie(stateCookie)
	if err != nil {
		return st, errBadCookie
	}
	if err := a.open(purposeState, c.Value, &st); err != nil {
		return st, err
	}
	if st.Expires <= a.now().Unix() || st.State == "" || st.Nonce == "" || st.Verifier == "" {
		return st, errBadCookie
	}
	return st, nil
}

// allowed reports whether email's domain, the text after its last '@', equals
// the configured domain, ignoring case.
func (a *Authenticator) allowed(email string) bool {
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		return false
	}
	return strings.ToLower(email[at+1:]) == a.domain
}

func (a *Authenticator) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func (a *Authenticator) clearCookie(name string) *http.Cookie {
	return a.cookie(name, "", -1)
}

func (a *Authenticator) seal(purpose string, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return body + "." + base64.RawURLEncoding.EncodeToString(a.mac(purpose, body)), nil
}

func (a *Authenticator) open(purpose, value string, v any) error {
	body, sig, ok := strings.Cut(value, ".")
	if !ok {
		return errBadCookie
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, a.mac(purpose, body)) {
		return errBadCookie
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return errBadCookie
	}
	return json.Unmarshal(payload, v)
}

func (a *Authenticator) mac(purpose, body string) []byte {
	h := hmac.New(sha256.New, a.key)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write([]byte(body))
	return h.Sum(nil)
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

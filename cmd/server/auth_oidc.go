package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/users"
)

// Sign-in through an OpenID Connect provider (userManagement.oidc).
//
// The browser goes to /api/auth/oidc/start, on to the provider, and back to
// /api/auth/oidc/callback. The state is held here and bound to the browser
// by a cookie, with a PKCE verifier. The code is traded at the provider's
// token endpoint with the client secret, and the person is read from its
// userinfo endpoint over TLS with the token it just gave us, so no ID token
// signature has to be checked here. An account is found by the provider's
// subject; a first visit links an existing account with the same confirmed
// address, or makes one.

const (
	oidcStateCookie = "cs_oidc"
	oidcStateTTL    = 10 * time.Minute
	oidcHTTPTimeout = 10 * time.Second
)

type oidcPending struct {
	verifier string
	returnTo string
	expires  time.Time
}

type oidcEndpoints struct {
	Issuer   string `json:"issuer"`
	Auth     string `json:"authorization_endpoint"`
	Token    string `json:"token_endpoint"`
	UserInfo string `json:"userinfo_endpoint"`
}

type oidcService struct {
	set     *oidcSettings
	baseURL string // this site, no trailing slash
	client  *http.Client

	mu      sync.Mutex
	pending map[string]oidcPending // sha256(state) -> pending
	ep      *oidcEndpoints
	epAt    time.Time
}

func newOIDCService(set *oidcSettings, baseURL string) *oidcService {
	return &oidcService{set: set, baseURL: strings.TrimRight(baseURL, "/"), client: &http.Client{Timeout: oidcHTTPTimeout},
		pending: map[string]oidcPending{}}
}

func (o *oidcService) redirectURI() string { return o.baseURL + "/api/auth/oidc/callback" }

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func s256(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// endpoints reads the provider's discovery document, cached for an hour.
// Every endpoint must be https on the issuer's own host.
func (o *oidcService) endpoints() (*oidcEndpoints, error) {
	o.mu.Lock()
	if o.ep != nil && time.Since(o.epAt) < time.Hour {
		ep := o.ep
		o.mu.Unlock()
		return ep, nil
	}
	o.mu.Unlock()
	resp, err := o.client.Get(o.set.issuer + "/.well-known/openid-configuration")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery: HTTP %d", resp.StatusCode)
	}
	var ep oidcEndpoints
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&ep); err != nil {
		return nil, err
	}
	if strings.TrimRight(ep.Issuer, "/") != o.set.issuer {
		return nil, errors.New("discovery: issuer does not match")
	}
	iss, _ := url.Parse(o.set.issuer)
	for _, raw := range []string{ep.Auth, ep.Token, ep.UserInfo} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != iss.Host {
			return nil, errors.New("discovery: endpoints must be https on the issuer's host")
		}
	}
	o.mu.Lock()
	o.ep, o.epAt = &ep, time.Now()
	o.mu.Unlock()
	return &ep, nil
}

// safeReturn keeps the return path on this site: a path or hash route, never
// another origin ("//x", "/\x" and schemes are refused).
func safeReturn(v string) string {
	if v == "" || len(v) > 300 || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.HasPrefix(v, "/\\") || strings.ContainsAny(v, "\r\n") {
		return "/#/account"
	}
	return v
}

func (o *oidcService) begin(returnTo string) (state, verifier string, err error) {
	state, verifier = randomToken(24), randomToken(32)
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	for k, p := range o.pending {
		if now.After(p.expires) {
			delete(o.pending, k)
		}
	}
	if len(o.pending) > 10000 {
		return "", "", errors.New("too many sign-ins in progress")
	}
	o.pending[s256(state)] = oidcPending{verifier: verifier, returnTo: safeReturn(returnTo), expires: now.Add(oidcStateTTL)}
	return state, verifier, nil
}

// take returns and forgets the pending sign-in for state: once only.
func (o *oidcService) take(state string) (oidcPending, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := s256(state)
	p, ok := o.pending[k]
	delete(o.pending, k)
	if !ok || time.Now().After(p.expires) {
		return oidcPending{}, false
	}
	return p, true
}

type oidcPerson struct {
	Sub           string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
	Username      string `json:"preferred_username"`
}

// exchange trades the code for a token and reads the person behind it.
func (o *oidcService) exchange(code string, p oidcPending) (*oidcPerson, error) {
	ep, err := o.endpoints()
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {o.redirectURI()}, "code_verifier": {p.verifier}}
	req, _ := http.NewRequest(http.MethodPost, ep.Token, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(o.set.clientID), url.QueryEscape(o.set.clientSecret))
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token: HTTP %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&tok); err != nil || tok.AccessToken == "" {
		return nil, errors.New("token: no access token")
	}
	req, _ = http.NewRequest(http.MethodGet, ep.UserInfo, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	resp2, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo: HTTP %d", resp2.StatusCode)
	}
	var who oidcPerson
	if err := json.NewDecoder(io.LimitReader(resp2.Body, 64<<10)).Decode(&who); err != nil || who.Sub == "" || len(who.Sub) > 255 {
		return nil, errors.New("userinfo: no subject")
	}
	return &who, nil
}

// oidcOnly wraps the routes that make or use a CoreScope password: with
// userManagement.oidc.only they are refused, so accounts come only from the provider.
func (s *Server) oidcOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.auth != nil && s.auth.oidc != nil && s.auth.oidc.set.only {
			writeError(w, http.StatusForbidden, "sign in with "+s.auth.oidc.set.name+" instead")
			return
		}
		h(w, r)
	}
}

func (s *Server) registerOIDCRoutes(r *mux.Router) {
	if s.auth == nil || s.auth.oidc == nil {
		return
	}
	r.HandleFunc("/api/auth/oidc/start", s.handleOIDCStart).Methods("GET")
	r.HandleFunc("/api/auth/oidc/callback", s.handleOIDCCallback).Methods("GET")
}

func (a *authService) oidcCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: value, Path: "/api/auth/oidc/", MaxAge: maxAge,
		HttpOnly: true, Secure: a.set.secureCookie, SameSite: http.SameSiteLaxMode})
}

func (s *Server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	if !a.allow(w, r, a.login) {
		return
	}
	ep, err := a.oidc.endpoints()
	if err != nil {
		log.Printf("[oidc] discovery: %v", err)
		writeError(w, http.StatusBadGateway, "sign-in is unavailable right now")
		return
	}
	state, verifier, err := a.oidc.begin(r.URL.Query().Get("return"))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "try again in a minute")
		return
	}
	q := url.Values{"client_id": {a.oidc.set.clientID}, "redirect_uri": {a.oidc.redirectURI()}, "response_type": {"code"},
		"scope": {"openid profile email"}, "state": {state}, "code_challenge": {s256(verifier)}, "code_challenge_method": {"S256"}}
	a.oidcCookie(w, state, int(oidcStateTTL.Seconds()))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, ep.Auth+"?"+q.Encode(), http.StatusSeeOther)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	a := s.auth
	fail := func(why string) {
		a.oidcCookie(w, "", -1)
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/#/account/login?signin="+url.QueryEscape(why), http.StatusSeeOther)
	}
	if !a.allow(w, r, a.login) {
		return
	}
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	c, err := r.Cookie(oidcStateCookie)
	if q.Get("error") != "" {
		if state != "" {
			a.oidc.take(state)
		}
		fail("cancelled")
		return
	}
	if state == "" || code == "" || err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		fail("expired")
		return
	}
	p, ok := a.oidc.take(state)
	if !ok {
		fail("expired")
		return
	}
	who, err := a.oidc.exchange(code, p)
	if err != nil {
		log.Printf("[oidc] exchange: %v", err)
		fail("failed")
		return
	}
	u, why := a.oidcAccount(who)
	if u == nil {
		fail(why)
		return
	}
	raw, sess, err := a.st.CreateSession(u.ID, a.set.sessionTTL, r.UserAgent())
	if err != nil {
		fail("failed")
		return
	}
	_ = a.st.TouchLogin(u.ID)
	a.setSessionCookie(w, raw, sess.ExpiresAt)
	a.oidcCookie(w, "", -1)
	a.auditAsync(nil, "user.login", idPtr(u.ID), map[string]string{"via": "oidc"})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, p.returnTo, http.StatusSeeOther)
}

// oidcAccount finds or makes the account for the provider's person.
// It returns nil and a short reason the page can show when it can't.
func (a *authService) oidcAccount(who *oidcPerson) (*users.User, string) {
	iss := a.oidc.set.issuer
	u, err := a.st.UserByExternal(iss, who.Sub)
	if err != nil && !errors.Is(err, users.ErrNotFound) {
		return nil, "failed"
	}
	if u == nil {
		if !who.EmailVerified {
			return nil, "email"
		}
		email, err := users.NormalizeEmail(who.Email)
		if err != nil {
			return nil, "email"
		}
		if existing, _ := a.st.GetByEmail(email); existing != nil {
			// Same confirmed address: the same person. Link it once; an
			// account already linked to someone else at this provider stays theirs.
			if linked, err := a.st.HasExternal(iss, existing.ID); err != nil || linked {
				return nil, "taken"
			}
			if existing.Status == users.StatusPending {
				// Registered but never confirmed: the confirmed owner takes
				// it, without the password whoever registered it chose.
				if err := a.st.ClaimPendingExternal(existing.ID); err != nil {
					return nil, "failed"
				}
			}
			if err := a.st.LinkExternal(iss, who.Sub, existing.ID); err != nil {
				return nil, "failed"
			}
			a.auditAsync(nil, "user.oidc.linked", idPtr(existing.ID), nil)
			u, _ = a.st.GetByID(existing.ID)
		} else {
			role := users.RoleUser
			if a.isConfigAdmin(email) {
				role = users.RoleAdmin
			}
			name, err := users.ValidateDisplayName(oidcDisplayName(who))
			if err != nil {
				name = "Member"
			}
			if u, err = a.st.CreateExternal(iss, who.Sub, email, name, role); err != nil {
				log.Printf("[oidc] create: %v", err)
				return nil, "failed"
			}
			a.auditAsync(nil, "user.oidc.created", idPtr(u.ID), nil)
		}
	}
	if u == nil || u.Status != users.StatusActive {
		return nil, "disabled"
	}
	if a.isConfigAdmin(u.Email) && u.Role != users.RoleAdmin {
		if err := a.st.SetRole(u.ID, users.RoleAdmin); err == nil {
			u.Role = users.RoleAdmin
		}
	}
	return u, ""
}

func oidcDisplayName(who *oidcPerson) string {
	n := strings.TrimSpace(who.Name)
	if n == "" {
		n = strings.TrimSpace(who.Username)
	}
	if r := []rune(n); len(r) > 32 {
		n = string(r[:32])
	}
	return n
}

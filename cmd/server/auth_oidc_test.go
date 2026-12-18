package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/users"
)

// fakeProvider is a stand-in OpenID Connect provider over TLS. person is
// what its userinfo answers; codes are single use.
type fakeProvider struct {
	srv    *httptest.Server
	person map[string]any
	codes  map[string]string // code -> PKCE challenge
}

func newFakeProvider(t *testing.T) *fakeProvider {
	p := &fakeProvider{codes: map[string]string{}}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := p.srv.URL
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": base, "authorization_endpoint": base + "/auth", "token_endpoint": base + "/token", "userinfo_endpoint": base + "/me"})
		case "/token":
			id, secret, ok := r.BasicAuth()
			r.ParseForm()
			ch, known := p.codes[r.Form.Get("code")]
			delete(p.codes, r.Form.Get("code"))
			if !ok || id != "corescope" || secret != "shh" || !known || s256(r.Form.Get("code_verifier")) != ch || r.Form.Get("redirect_uri") != "https://cs.example/api/auth/oidc/callback" {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"access_token": "at", "token_type": "Bearer"})
		case "/me":
			if r.Header.Get("Authorization") != "Bearer at" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(p.person)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func oidcFixture(t *testing.T, only bool, admins ...string) (*authFixture, *fakeProvider) {
	f := newAuthFixture(t, admins...)
	p := newFakeProvider(t)
	if err := f.st.EnsureExternalLogins(); err != nil {
		t.Fatal(err)
	}
	f.srv.auth.oidc = newOIDCService(&oidcSettings{issuer: p.srv.URL, clientID: "corescope", clientSecret: "shh", name: "ScotMesh", only: only}, "https://cs.example")
	f.srv.auth.oidc.client = p.srv.Client()
	f.router = mux.NewRouter()
	f.srv.registerAuthRoutes(f.router)
	return f, p
}

// signIn walks start -> provider -> callback and returns the callback answer.
func (p *fakeProvider) signIn(t *testing.T, f *authFixture, ret string, tamper func(state string) (string, string)) *httptest.ResponseRecorder {
	t.Helper()
	w := f.do("GET", "/api/auth/oidc/start?return="+url.QueryEscape(ret), nil)
	expectStatus(t, w, http.StatusSeeOther)
	loc, _ := url.Parse(w.Header().Get("Location"))
	q := loc.Query()
	if !strings.HasPrefix(loc.String(), p.srv.URL+"/auth?") || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "corescope" {
		t.Fatalf("start went to %s", loc)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == oidcStateCookie {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly {
		t.Fatal("no HttpOnly state cookie")
	}
	p.codes["good"] = q.Get("code_challenge")
	state, cookieVal := q.Get("state"), cookie.Value
	if tamper != nil {
		state, cookieVal = tamper(state)
	}
	return f.do("GET", "/api/auth/oidc/callback?code=good&state="+url.QueryEscape(state), nil, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: cookieVal})
	})
}

func sessionOf(w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge > 0 {
			return c.Value
		}
	}
	return ""
}

func TestOIDCSignInCreatesAndFindsAccount(t *testing.T) {
	f, p := oidcFixture(t, false, "boss@example.com")
	p.person = map[string]any{"sub": "SM-AAAAAAAAAA", "email": "Boss@Example.com", "email_verified": true, "name": "The Boss"}
	w := p.signIn(t, f, "/#/channels", nil)
	expectStatus(t, w, http.StatusSeeOther)
	if w.Header().Get("Location") != "/#/channels" || sessionOf(w) == "" {
		t.Fatalf("callback: %s, session %q", w.Header().Get("Location"), sessionOf(w))
	}
	u, err := f.st.GetByEmail("boss@example.com")
	if err != nil || u.Status != users.StatusActive || u.Role != users.RoleAdmin || u.DisplayName != "The Boss" || u.PasswordHash != "" {
		t.Fatalf("account: %+v %v", u, err)
	}
	// The address changes at the provider: still the same account, by subject.
	p.person["email"] = "new@example.com"
	w = p.signIn(t, f, "", nil)
	if w.Header().Get("Location") != "/#/account" || sessionOf(w) == "" {
		t.Fatalf("second sign-in: %s", w.Header().Get("Location"))
	}
	if _, err := f.st.GetByEmail("new@example.com"); err == nil {
		t.Fatal("a second account was made for the new address")
	}
}

func TestOIDCLinksExistingAccountOnlyByConfirmedAddress(t *testing.T) {
	f, p := oidcFixture(t, false)
	hash, _ := users.HashPassword("a long password here")
	existing, _ := f.st.CreatePending("kirsty@example.com", "Kirsty", hash)
	f.st.Activate(existing.ID, users.RoleUser, nil)

	p.person = map[string]any{"sub": "SM-BBBBBBBBBB", "email": "kirsty@example.com", "email_verified": false}
	if w := p.signIn(t, f, "", nil); !strings.Contains(w.Header().Get("Location"), "signin=email") || sessionOf(w) != "" {
		t.Fatalf("unconfirmed address signed in: %s", w.Header().Get("Location"))
	}
	p.person["email_verified"] = true
	if w := p.signIn(t, f, "", nil); sessionOf(w) == "" {
		t.Fatal("confirmed address did not link")
	}
	// A second provider subject with the same address can't take the linked account.
	p.person["sub"] = "SM-CCCCCCCCCC"
	if w := p.signIn(t, f, "", nil); !strings.Contains(w.Header().Get("Location"), "signin=taken") {
		t.Fatalf("second subject: %s", w.Header().Get("Location"))
	}
	// A disabled account can't sign in this way either.
	f.st.SetStatus(existing.ID, users.StatusDisabled)
	p.person["sub"] = "SM-BBBBBBBBBB"
	if w := p.signIn(t, f, "", nil); !strings.Contains(w.Header().Get("Location"), "signin=disabled") {
		t.Fatalf("disabled: %s", w.Header().Get("Location"))
	}
}

func TestOIDCStateIsBoundAndSingleUse(t *testing.T) {
	f, p := oidcFixture(t, false)
	p.person = map[string]any{"sub": "SM-DDDDDDDDDD", "email": "d@example.com", "email_verified": true, "name": "Dee"}
	w := p.signIn(t, f, "", func(state string) (string, string) { return state, "another-browser" })
	if !strings.Contains(w.Header().Get("Location"), "signin=expired") || sessionOf(w) != "" {
		t.Fatalf("foreign cookie: %s", w.Header().Get("Location"))
	}
	// Replaying the callback after the state was used.
	var used string
	w = p.signIn(t, f, "", func(state string) (string, string) { used = state; return state, state })
	if sessionOf(w) == "" {
		t.Fatal("first use failed")
	}
	p.codes["good"] = "x"
	w = f.do("GET", "/api/auth/oidc/callback?code=good&state="+url.QueryEscape(used), nil, func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: used})
	})
	if sessionOf(w) != "" {
		t.Fatal("state worked twice")
	}
}

func TestOIDCReturnStaysOnSite(t *testing.T) {
	for _, bad := range []string{"https://evil.example/", "//evil.example", "/\\evil.example", "javascript:alert(1)"} {
		if got := safeReturn(bad); got != "/#/account" {
			t.Errorf("safeReturn(%q) = %q", bad, got)
		}
	}
	if got := safeReturn("/#/nodes"); got != "/#/nodes" {
		t.Errorf("safeReturn kept %q", got)
	}
}

func TestOIDCOnlyRefusesPasswordRoutes(t *testing.T) {
	f, _ := oidcFixture(t, true)
	for _, path := range []string{"/api/auth/register", "/api/auth/login", "/api/auth/forgot", "/api/auth/reset", "/api/auth/device-token"} {
		w := f.do("POST", path, map[string]string{"email": "x@example.com", "password": "a long password here"}, header("Origin", "https://cs.example"))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", path, w.Code)
		}
	}
}

func TestOIDCAccountDeletesWithTypedConfirm(t *testing.T) {
	f, p := oidcFixture(t, true)
	p.person = map[string]any{"sub": "SM-EEEEEEEEEE", "email": "e@example.com", "email_verified": true, "name": "Eve"}
	c := &client{cookie: &http.Cookie{Name: sessionCookieName, Value: sessionOf(p.signIn(t, f, "", nil))}}
	me := decode[meResponse](t, f.do("GET", "/api/auth/me", nil, as(c)))
	if !me.NoPassword {
		t.Fatal("me should say there is no password")
	}
	c.csrf = me.CSRFToken
	if w := f.do("DELETE", "/api/account", map[string]string{"currentPassword": ""}, as(c)); w.Code != http.StatusForbidden {
		t.Fatalf("delete without the word = %d", w.Code)
	}
	if w := f.do("DELETE", "/api/account", map[string]string{"confirm": "DELETE"}, as(c)); w.Code >= 300 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if _, err := f.st.UserByExternal(f.srv.auth.oidc.set.issuer, "SM-EEEEEEEEEE"); err == nil {
		t.Fatal("link survived the account")
	}
}

// Someone registers the victim's address with their own password and never
// confirms it. When the real owner signs in through the provider, that
// password must not open the account.
func TestOIDCClaimsPendingAccountWithoutItsPassword(t *testing.T) {
	f, p := oidcFixture(t, false)
	hash, _ := users.HashPassword("attacker password here")
	pending, _ := f.st.CreatePending("victim@example.com", "Victim", hash)
	p.person = map[string]any{"sub": "SM-FFFFFFFFFF", "email": "victim@example.com", "email_verified": true, "name": "Victim"}
	if w := p.signIn(t, f, "", nil); sessionOf(w) == "" {
		t.Fatalf("owner could not sign in: %s", w.Header().Get("Location"))
	}
	u, _ := f.st.GetByID(pending.ID)
	if u.Status != users.StatusActive || u.PasswordHash != "" {
		t.Fatalf("pending account kept its password: %+v", u)
	}
	w := f.do("POST", "/api/auth/login", map[string]string{"email": "victim@example.com", "password": "attacker password here"}, header("Origin", "https://cs.example"))
	if w.Code == http.StatusOK {
		t.Fatal("the registrant's password still signs in")
	}
}

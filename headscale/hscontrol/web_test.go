package hscontrol

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/juanfont/headscale/hscontrol/types"
	"tailscale.com/types/key"
)

func testWebConsole(t *testing.T, upstream string) *webConsole {
	t.Helper()

	w := &webConsole{
		cfg:    types.WebConfig{Enabled: true, Path: "/admin", Upstream: upstream, SessionMaxAge: time.Hour},
		secret: []byte("0123456789abcdef0123456789abcdef"),
	}

	return w
}

func TestWebSessionSignVerify(t *testing.T) {
	w := testWebConsole(t, "http://127.0.0.1:1")

	exp := time.Now().Add(time.Hour).Unix()
	w.sessions.Store("sid-1", exp)
	good, _ := json.Marshal(webSession{ID: "sid-1", UserID: 42, Expiry: exp})
	s, err := w.verify(w.sign(good))
	if err != nil || s.UserID != 42 {
		t.Fatalf("valid session rejected: %v", err)
	}

	// Logout revokes the session even if the cookie is replayed.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/web/logout", nil)
	req.AddCookie(&http.Cookie{Name: webSessionCookie, Value: w.sign(good)})
	w.LogoutHandler(rec, req)
	if _, err := w.verify(w.sign(good)); err == nil {
		t.Fatal("session still valid after logout")
	}

	unknown, _ := json.Marshal(webSession{ID: "never-issued", UserID: 42, Expiry: exp})
	if _, err := w.verify(w.sign(unknown)); err == nil {
		t.Fatal("never-issued session accepted")
	}

	expired, _ := json.Marshal(webSession{ID: "sid-1", UserID: 42, Expiry: time.Now().Add(-time.Second).Unix()})
	if _, err := w.verify(w.sign(expired)); err == nil {
		t.Fatal("expired session accepted")
	}

	other := testWebConsole(t, "http://127.0.0.1:1")
	other.secret = []byte("ffffffffffffffffffffffffffffffff")
	if _, err := w.verify(other.sign(good)); err == nil {
		t.Fatal("session signed with another key accepted")
	}

	for _, bad := range []string{"", "abc", "a.b", w.sign(good) + "x"} {
		if _, err := w.verify(bad); err == nil {
			t.Fatalf("malformed session %q accepted", bad)
		}
	}
}

func TestWebSafeReturnTo(t *testing.T) {
	w := testWebConsole(t, "http://127.0.0.1:1")

	cases := map[string]string{
		"":                        "/admin",
		"/admin/machines":         "/admin/machines",
		"https://evil.example/":   "/admin",
		"//evil.example/admin":    "/admin",
		"/other":                  "/admin",
		"/admin\\@evil.example":   "/admin",
		"/admin/x\r\nSet-Cookie:": "/admin",
	}
	for in, want := range cases {
		if got := w.safeReturnTo(in); got != want {
			t.Errorf("safeReturnTo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWebProxyStripsForgedIdentity(t *testing.T) {
	var seen http.Header

	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
	}))
	defer upstream.Close()

	cfg := &types.Config{ServerURL: "http://127.0.0.1:8080", Web: types.WebConfig{
		Enabled: true, Path: "/admin", Upstream: upstream.URL, SessionMaxAge: time.Hour,
	}}

	w, err := newWebConsole(&Headscale{cfg: cfg, noisePrivateKey: testNoiseKey(t)})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/machines", nil)
	req.Header.Set("X-Headscale-User-Id", "1")
	req.Header.Set("x-headscale-user-email", "root@example.com")
	req.AddCookie(&http.Cookie{Name: webSessionCookie, Value: "forged.value"})

	w.ProxyHandler(httptest.NewRecorder(), req)

	if seen == nil {
		t.Fatal("request did not reach upstream")
	}

	for name := range seen {
		if len(name) >= len(webHeaderPrefix) && http.CanonicalHeaderKey(name)[:len(webHeaderPrefix)] == webHeaderPrefix {
			t.Fatalf("forged identity header %s reached upstream", name)
		}
	}
}

func testNoiseKey(t *testing.T) *key.MachinePrivate {
	t.Helper()

	k := key.NewMachine()

	return &k
}

// /web/login is unauthenticated, so it must not hold server-side state that a
// flood could use up and starve device registrations or SSH checks.
func TestWebLoginFloodCannotStarveDeviceLogins(t *testing.T) {
	a := newOIDCPendingProvider(t, 4)
	a.h.authProvider = a
	a.h.cfg.Web = types.WebConfig{Enabled: true, Path: "/admin", Upstream: "http://127.0.0.1:1", SessionMaxAge: time.Hour}

	w, err := newWebConsole(a.h)
	if err != nil {
		t.Fatal(err)
	}
	a.h.web = w

	var last *httptest.ResponseRecorder
	for range 2000 {
		last = httptest.NewRecorder()
		w.LoginHandler(last, httptest.NewRequest(http.MethodGet, "/web/login?return_to=/admin/users", nil))
		if last.Code != http.StatusFound {
			t.Fatalf("web login status %d, want 302", last.Code)
		}
	}

	if n := a.authCache.Len(); n != 0 {
		t.Fatalf("web logins stored %d server-side entries, want 0", n)
	}

	if rec, _ := startOIDCPendingAuth(t, a, true); rec.Code != http.StatusFound {
		t.Fatalf("device registration after web flood: status %d, want 302", rec.Code)
	}

	if rec, _ := startOIDCPendingAuth(t, a, false); rec.Code != http.StatusFound {
		t.Fatalf("SSH check after web flood: status %d, want 302", rec.Code)
	}

	// The last login's cookie restores its flow exactly once, and only for
	// the matching state.
	var state string
	var login *http.Cookie
	for _, c := range last.Result().Cookies() {
		switch {
		case c.Name == webLoginStateCookie:
			login = c
		case len(c.Name) > 6 && c.Name[:6] == "state_":
			state = c.Value
		}
	}
	if login == nil || state == "" {
		t.Fatal("login did not set state cookies")
	}

	cb := httptest.NewRequest(http.MethodGet, "/oidc/callback", nil)
	cb.AddCookie(login)

	if info := w.authInfoFromCookie(httptest.NewRecorder(), cb, "wrong"+state); info != nil {
		t.Fatal("login cookie accepted for a different state")
	}

	info := w.authInfoFromCookie(httptest.NewRecorder(), cb, state)
	if info == nil || !info.Web || info.ReturnTo != "/admin/users" {
		t.Fatalf("login cookie not restored: %+v", info)
	}

	tampered := *login
	tampered.Value = login.Value[:len(login.Value)-2] + "xx"
	cb2 := httptest.NewRequest(http.MethodGet, "/oidc/callback", nil)
	cb2.AddCookie(&tampered)
	if info := w.authInfoFromCookie(httptest.NewRecorder(), cb2, state); info != nil {
		t.Fatal("tampered login cookie accepted")
	}
}

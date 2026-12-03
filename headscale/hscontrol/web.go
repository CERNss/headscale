package hscontrol

// headscale-plane: unified web console.
//
// Browser logins to the admin console go through headscale's own OIDC flow
// (/web/login -> IdP -> /oidc/callback), so they create or update users through
// the exact same createOrUpdateUserFromClaim path as device logins. After the
// callback, headscale issues a signed session cookie and reverse-proxies
// /admin to the headplane container, injecting the authenticated headscale
// user as trusted headers. There is no second user identity and nothing to link.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juanfont/headscale/hscontrol/types"
	"github.com/rs/zerolog/log"
	"golang.org/x/oauth2"
	"tailscale.com/util/rands"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	webSessionCookie = "hs_web_session"

	// Identity headers injected into requests proxied to the console. Any
	// header with this prefix sent by a client is stripped first.
	webHeaderPrefix  = "X-Headscale-User-"
	webHeaderID      = webHeaderPrefix + "Id"
	webHeaderEmail   = webHeaderPrefix + "Email"
	webHeaderName    = webHeaderPrefix + "Name"
	webHeaderPicture = webHeaderPrefix + "Picture"
	// Immutable OIDC identity (issuer/sub). Use this, not email, for any
	// authorization decision in the console.
	webHeaderProviderID = webHeaderPrefix + "Provider-Id"
)

const (
	webLoginStateCookie = "hs_web_login"
	webLoginStateTTL    = 10 * time.Minute
)

var errWebSessionInvalid = errors.New("invalid web session")

type webLoginState struct {
	State    string  `json:"s"`
	Verifier *string `json:"v,omitempty"`
	ReturnTo string  `json:"r"`
	Expiry   int64   `json:"e"`
}

type webSession struct {
	ID     string `json:"i"`
	UserID uint   `json:"u"`
	Expiry int64  `json:"e"`
}

// webConsole serves /web/* and proxies the console path to headplane.
type webConsole struct {
	h      *Headscale
	cfg    types.WebConfig
	secret []byte
	proxy  *httputil.ReverseProxy

	// sessions holds live session IDs so logout revokes a session even if
	// its cookie was copied. A headscale restart signs everyone out.
	sessions sync.Map // id -> expiry (unix seconds)
}

func newWebConsole(h *Headscale) (*webConsole, error) {
	cfg := h.cfg.Web

	upstream, err := url.Parse(cfg.Upstream)
	if err != nil || upstream.Scheme == "" || upstream.Host == "" {
		return nil, fmt.Errorf("web.upstream %q is not a valid URL", cfg.Upstream)
	}

	// Derive the session key from the noise private key so the console needs
	// no extra secret: it is stable across restarts and never leaves the host.
	noiseText, err := h.noisePrivateKey.MarshalText()
	if err != nil {
		return nil, fmt.Errorf("deriving web session key: %w", err)
	}

	mac := hmac.New(sha256.New, noiseText)
	mac.Write([]byte("headscale-plane/web-session/v1"))

	w := &webConsole{
		h:      h,
		cfg:    cfg,
		secret: mac.Sum(nil),
	}

	proxy := httputil.NewSingleHostReverseProxy(upstream)
	// Stream server-sent events and long polls without buffering.
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(rw http.ResponseWriter, req *http.Request, err error) {
		log.Warn().Err(err).Str("path", req.URL.Path).Msg("web console upstream unavailable")
		http.Error(rw, "console is starting, retry in a few seconds", http.StatusBadGateway)
	}
	w.proxy = proxy

	return w, nil
}

func (w *webConsole) oidc() (*AuthProviderOIDC, bool) {
	p, ok := w.h.authProvider.(*AuthProviderOIDC)

	return p, ok
}

func (w *webConsole) cookieSecure() bool {
	return strings.HasPrefix(w.h.cfg.ServerURL, "https://")
}

func (w *webConsole) sign(payload []byte) string {
	mac := hmac.New(sha256.New, w.secret)
	mac.Write(payload)

	return base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// openSigned checks the signature and returns the payload.
func (w *webConsole) openSigned(value string) ([]byte, error) {
	body, sig, ok := strings.Cut(value, ".")
	if !ok {
		return nil, errWebSessionInvalid
	}

	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, errWebSessionInvalid
	}

	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return nil, errWebSessionInvalid
	}

	mac := hmac.New(sha256.New, w.secret)
	mac.Write(payload)

	if !hmac.Equal(got, mac.Sum(nil)) {
		return nil, errWebSessionInvalid
	}

	return payload, nil
}

func (w *webConsole) verify(value string) (*webSession, error) {
	payload, err := w.openSigned(value)
	if err != nil {
		return nil, err
	}

	var s webSession
	if err := json.Unmarshal(payload, &s); err != nil { //nolint:noinlineerr
		return nil, errWebSessionInvalid
	}

	if time.Now().Unix() > s.Expiry {
		return nil, errWebSessionInvalid
	}

	if _, live := w.sessions.Load(s.ID); !live {
		return nil, errWebSessionInvalid
	}

	return &s, nil
}

// safeReturnTo only allows local paths under the console path.
func (w *webConsole) safeReturnTo(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, w.cfg.Path) || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\\r\n") {
		return w.cfg.Path
	}

	return raw
}

// LoginHandler starts the browser OIDC flow. Listens on /web/login.
func (w *webConsole) LoginHandler(rw http.ResponseWriter, req *http.Request) {
	a, ok := w.oidc()
	if !ok {
		httpUserError(rw, NewHTTPError(http.StatusNotImplemented, "web login requires OIDC to be configured", nil))
		return
	}

	state := rands.HexString(64)
	nonce := rands.HexString(64)

	info := AuthInfo{
		Web:      true,
		ReturnTo: w.safeReturnTo(req.URL.Query().Get("return_to")),
	}

	extras := make([]oauth2.AuthCodeOption, 0, len(a.cfg.ExtraParams)+defaultOAuthOptionsCount)

	if a.cfg.PKCE.Enabled {
		verifier := oauth2.GenerateVerifier()
		info.Verifier = &verifier

		switch a.cfg.PKCE.Method {
		case types.PKCEMethodS256:
			extras = append(extras, oauth2.S256ChallengeOption(verifier))
		case types.PKCEMethodPlain:
			extras = append(extras, oauth2.SetAuthURLParam("code_challenge_method", "plain"), oauth2.SetAuthURLParam("code_challenge", verifier))
		}
	}

	for k, v := range a.cfg.ExtraParams {
		extras = append(extras, oauth2.SetAuthURLParam(k, v))
	}

	extras = append(extras, oidc.Nonce(nonce))

	// Nothing is stored server-side for a login start: the flow state lives
	// in a signed, short-lived cookie bound to this browser, so unauthenticated
	// requests to /web/login cannot use up the shared OIDC state cache.
	payload, err := json.Marshal(webLoginState{
		State:    state,
		Verifier: info.Verifier,
		ReturnTo: info.ReturnTo,
		Expiry:   time.Now().Add(webLoginStateTTL).Unix(),
	})
	if err != nil {
		httpUserError(rw, err)
		return
	}

	http.SetCookie(rw, &http.Cookie{ //nolint:gosec // Secure is derived from server_url
		Name:     webLoginStateCookie,
		Value:    w.sign(payload),
		Path:     a.oidcCallbackPath(),
		MaxAge:   int(webLoginStateTTL.Seconds()),
		Secure:   w.cookieSecure() || req.TLS != nil,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	a.setCSRFCookie(rw, req, "state", state)
	a.setCSRFCookie(rw, req, "nonce", nonce)

	http.Redirect(rw, req, a.oauth2Config.AuthCodeURL(state, extras...), http.StatusFound)
}

// authInfoFromCookie restores a web login started by LoginHandler. The cookie
// is single-use: it is cleared whether or not it matches.
func (w *webConsole) authInfoFromCookie(rw http.ResponseWriter, req *http.Request, state string) *AuthInfo {
	c, err := req.Cookie(webLoginStateCookie)
	if err != nil {
		return nil
	}

	if a, ok := w.oidc(); ok {
		http.SetCookie(rw, &http.Cookie{ //nolint:gosec // deletion cookie
			Name:   webLoginStateCookie,
			Path:   a.oidcCallbackPath(),
			MaxAge: -1,
		})
	}

	payload, err := w.openSigned(c.Value)
	if err != nil {
		return nil
	}

	var ls webLoginState
	if err := json.Unmarshal(payload, &ls); err != nil { //nolint:noinlineerr
		return nil
	}

	if ls.State == "" || !hmac.Equal([]byte(ls.State), []byte(state)) || time.Now().Unix() > ls.Expiry {
		return nil
	}

	return &AuthInfo{Web: true, Verifier: ls.Verifier, ReturnTo: w.safeReturnTo(ls.ReturnTo)}
}

// finishLogin is called by the OIDC callback once the user has been created or
// updated from the verified claims.
func (w *webConsole) finishLogin(rw http.ResponseWriter, req *http.Request, user *types.User, returnTo string) {
	maxAge := w.cfg.SessionMaxAge
	expiry := time.Now().Add(maxAge).Unix()
	sid := rands.HexString(32)

	w.pruneSessions()
	w.sessions.Store(sid, expiry)

	payload, err := json.Marshal(webSession{
		ID:     sid,
		UserID: user.ID,
		Expiry: expiry,
	})
	if err != nil {
		httpUserError(rw, err)
		return
	}

	http.SetCookie(rw, &http.Cookie{ //nolint:gosec // Secure is derived from server_url
		Name:     webSessionCookie,
		Value:    w.sign(payload),
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		Secure:   w.cookieSecure() || req.TLS != nil,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	log.Info().Uint("user_id", user.ID).Str("user", user.Username()).Msg("web console login")
	http.Redirect(rw, req, w.safeReturnTo(returnTo), http.StatusFound)
}

// LogoutHandler clears the web session. Listens on /web/logout.
func (w *webConsole) LogoutHandler(rw http.ResponseWriter, req *http.Request) {
	if c, err := req.Cookie(webSessionCookie); err == nil { //nolint:noinlineerr
		if s, err := w.verify(c.Value); err == nil { //nolint:noinlineerr
			w.sessions.Delete(s.ID)
		}
	}

	http.SetCookie(rw, &http.Cookie{ //nolint:gosec // deletion cookie
		Name:   webSessionCookie,
		Path:   "/",
		MaxAge: -1,
	})
	http.Redirect(rw, req, w.cfg.Path+"/login?s=logout", http.StatusFound)
}

// ProxyHandler forwards console requests to headplane with identity headers.
func (w *webConsole) ProxyHandler(rw http.ResponseWriter, req *http.Request) {
	out := req.Clone(req.Context())

	for name := range out.Header {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), webHeaderPrefix) {
			out.Header.Del(name)
		}
	}

	if c, err := req.Cookie(webSessionCookie); err == nil { //nolint:noinlineerr
		if s, err := w.verify(c.Value); err == nil { //nolint:noinlineerr
			// Re-read the user on every request so deletions and profile
			// changes take effect immediately.
			if user, err := w.h.state.GetUserByID(types.UserID(s.UserID)); err == nil { //nolint:noinlineerr
				out.Header.Set(webHeaderID, strconv.FormatUint(uint64(user.ID), 10))
				out.Header.Set(webHeaderName, headerSafe(user.Display()))

				if user.Email != "" {
					out.Header.Set(webHeaderEmail, headerSafe(user.Email))
				}

				if user.ProviderIdentifier.Valid {
					out.Header.Set(webHeaderProviderID, headerSafe(user.ProviderIdentifier.String))
				}

				if user.ProfilePicURL != "" {
					out.Header.Set(webHeaderPicture, headerSafe(user.ProfilePicURL))
				}

				// Live updates are a server-sent event stream that stays open
				// while a page is; only for signed-in users, lift the
				// server-wide write timeout on that stream.
				if strings.Contains(req.Header.Get("Accept"), "text/event-stream") {
					_ = http.NewResponseController(rw).SetWriteDeadline(time.Time{})
				}
			}
		}
	}

	w.proxy.ServeHTTP(rw, out)
}

func (w *webConsole) pruneSessions() {
	now := time.Now().Unix()

	w.sessions.Range(func(k, v any) bool {
		if exp, ok := v.(int64); !ok || now > exp {
			w.sessions.Delete(k)
		}

		return true
	})
}

// headerSafe percent-encodes non-ASCII so names like 于辰宁 survive HTTP headers.
func headerSafe(v string) string {
	for i := range len(v) {
		if v[i] < 0x20 || v[i] > 0x7e {
			return url.PathEscape(v)
		}
	}

	return v
}

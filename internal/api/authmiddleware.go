package api

import (
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/labstack/echo/v5"
)

const (
	contextKeyUser       = "mkdocseditor.user"
	contextKeySession    = "mkdocseditor.session"
	contextKeyAuthMethod = "mkdocseditor.authMethod"
	contextKeyAppToken   = "mkdocseditor.appToken" //nolint:gosec // a context key
	// the kiosk account of a session that acts as another user, and until when
	contextKeyKioskAccount = "mkdocseditor.kioskAccount"
	contextKeyActingUntil  = "mkdocseditor.actingUntil"

	EndpointPathWhoAmI   = "/auth/whoami/"
	EndpointPathWsTicket = "/auth/ws-ticket/"

	// session cookie names: with the __Host- prefix over HTTPS, without over plain HTTP
	cookieNameSecure   = "__Host-mkdocseditor_session"
	cookieNameInsecure = "mkdocseditor_session"
)

// Authentication methods of a request (whoami authMethod)
const (
	AuthMethodSession   = "session"
	AuthMethodAppToken  = "app-token"
	AuthMethodAnonymous = "anonymous"
)

// Error codes of REST error responses, see docs/auth.md section 10
//
//nolint:gosec // error codes, not credentials
const (
	CodeBadRequest                = "bad-request"
	CodeInvalidUsername           = "invalid-username"
	CodeWeakPassword              = "weak-password"
	CodeInvalidLink               = "invalid-link"
	CodeInvalidSecondFactor       = "invalid-second-factor"
	CodePasskeyRegistrationFailed = "passkey-registration-failed"
	CodeUnauthenticated           = "unauthenticated"
	CodeInvalidCredentials        = "invalid-credentials"
	CodeChallengeExpired          = "challenge-expired"
	CodePasskeyVerificationFailed = "passkey-verification-failed"
	CodeForbidden                 = "forbidden"
	CodeAccountDisabled           = "account-disabled"
	CodeReauthRequired            = "reauth-required"
	CodeSecondFactorSetupRequired = "second-factor-setup-required"
	CodeCSRFCheckFailed           = "csrf-check-failed"
	CodeOriginNotAllowed          = "origin-not-allowed"
	CodeNotFound                  = "not-found"
	CodePasskeysDisabled          = "passkeys-disabled"
	CodeUsernameTaken             = "username-taken"
	CodeTOTPAlreadyEnabled        = "totp-already-enabled"
	CodeTOTPNotEnabled            = "totp-not-enabled"
	CodeLastLoginMethod           = "last-login-method"
	CodeSecondFactorRequired      = "second-factor-required"
	CodeConflict                  = "conflict"
	CodeRateLimited               = "rate-limited"
	CodeInternal                  = "internal"
	CodeInvalidAccessRequest      = "invalid-access-request"
	CodeAccessRequestsDisabled    = "access-requests-disabled"
	CodeTooManyAccessRequests     = "too-many-access-requests"
	CodePayloadTooLarge           = "payload-too-large"
	CodeUnsupportedMediaType      = "unsupported-media-type"
	CodeInvalidImage              = "invalid-image"
	CodeKioskActing               = "kiosk-acting"
	CodeNotActing                 = "not-acting"
	CodeInvalidPattern            = "invalid-pattern"
	CodePatternLocked             = "pattern-locked"
)

// TicketResponse is the response of POST /auth/ws-ticket/
type TicketResponse struct {
	Ticket    string    `json:"ticket"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// UserFromContext returns the authenticated user of a request, or nil
func UserFromContext(c *echo.Context) *auth.User {
	u, _ := c.Get(contextKeyUser).(*auth.User)
	return u
}

// SessionFromContext returns the session of a request authenticated by a session, or nil
func SessionFromContext(c *echo.Context) *auth.Session {
	s, _ := c.Get(contextKeySession).(*auth.Session)
	return s
}

// AppTokenFromContext returns the app token of a request authenticated by one, or nil
func AppTokenFromContext(c *echo.Context) *auth.AppToken {
	t, _ := c.Get(contextKeyAppToken).(*auth.AppToken)
	return t
}

func (rs *RestService) authenticateAppToken(c *echo.Context, token string, username string) error {
	user, t, err := rs.authenticator.AuthenticateAppToken(token)
	if err != nil || (username != "" && !strings.EqualFold(username, user.Username)) {
		if err := rs.limitIP(c); err != nil {
			return err
		}
		return responded(rs.unauthorized(c))
	}
	if t.Scope != auth.ScopeWrite && user.CanWrite() {
		// the effective rights are the intersection of scope and role; websockets read
		// the role of the context user
		readOnly := *user
		readOnly.Role = auth.RoleReader
		user = &readOnly
	}
	c.Set(contextKeyUser, user)
	c.Set(contextKeyAppToken, t)
	c.Set(contextKeyAuthMethod, AuthMethodAppToken)
	return nil
}

func authMethodFromContext(c *echo.Context) string {
	m, _ := c.Get(contextKeyAuthMethod).(string)
	return m
}

// isWebsocketPath reports whether the request path is a websocket endpoint.
// Websockets may also authenticate after the upgrade (ticket in the hello message).
func isWebsocketPath(path string) bool {
	return strings.HasSuffix(path, "/ws/")
}

func isReadOnlyMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// isPublicPath reports whether a path is reachable without authentication
func isPublicPath(path string) bool {
	switch path {
	case EndpointPathAlive, "/auth/status/", "/.well-known/assetlinks.json/", "/server-info/", EndpointPathForward,
		EndpointPathGitRemoteCallback:
		return true
	}
	return strings.HasPrefix(path, "/auth/login/") || strings.HasPrefix(path, "/auth/passkey/login/") || strings.HasPrefix(path, "/auth/link/") ||
		strings.HasPrefix(path, "/auth/device-link/") || strings.HasPrefix(path, "/auth/access-requests/")
}

// restrictedPaths are reachable by a session that must still set up a second factor
func isRestrictedAllowed(method, path string) bool {
	switch path {
	case EndpointPathWhoAmI, EndpointPathForward, "/auth/logout/", "/auth/status/", "/account/", "/account/totp/", "/account/totp/confirm/",
		"/account/passkeys/", "/account/passkeys/begin/", "/account/passkeys/finish/":
		return path != "/account/" || method == http.MethodGet
	}
	return strings.HasPrefix(path, "/auth/reauth/")
}

// errResponded is returned by helpers that already wrote an error response. The HTTP
// error handler ignores it.
var errResponded = errors.New("error response written")

// responded turns the result of writing a response into errResponded, so callers stop
func responded(err error) error {
	if err != nil {
		return err
	}
	return errResponded
}

// stop ends a middleware after a helper wrote the response
func stop(err error) error {
	if errors.Is(err, errResponded) {
		return nil
	}
	return err
}

// apiError writes an error response with a machine-readable code
func apiError(c *echo.Context, status int, code string, message string, details map[string]any) error {
	return c.JSONPretty(status, &ErrorResult{Name: http.StatusText(status), Code: code, Message: message, Details: details}, jsonIndent)
}

// authMiddleware authenticates every request (session cookie, bearer session, app token),
// applies the CSRF checks and enforces the role of the user. See docs/auth.md
// sections 4 and 5.
func (rs *RestService) authMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		req := c.Request()
		path := req.URL.Path
		if req.Method == http.MethodOptions || path == EndpointPathAlive {
			return next(c)
		}

		if !rs.authenticator.Enabled() {
			if strings.HasPrefix(path, "/account/") || strings.HasPrefix(path, "/admin/") || strings.HasPrefix(path, "/auth/reauth/") {
				return apiError(c, http.StatusForbidden, CodeForbidden, "authentication is disabled (server.auth.disabled), there are no accounts", nil)
			}
			c.Set(contextKeyUser, auth.Anonymous())
			c.Set(contextKeyAuthMethod, AuthMethodAnonymous)
			return next(c)
		}

		if isOAuthPublicPath(path) {
			// these authenticate the client (PKCE, refresh token), not a user
			return next(c)
		}
		if strings.HasPrefix(path, EndpointPathUpload) {
			// the secret in the URL is the credential, see mcpupload.go
			return next(c)
		}
		authorization := req.Header.Get(echo.HeaderAuthorization)
		if isForeignBasicAuth(req) {
			// the Basic auth of another app on the same host, such as a protected MkDocs site
			// next to /api: the browser may send it along, it is no login of this backend
			authorization = ""
		}
		if path == EndpointPathMCP && authorization == "" {
			// MCP clients send a token; the session cookie of a browser does not count here
			return rs.unauthorized(c)
		}
		cookie := rs.sessionCookie(c)
		if err := rs.checkCSRF(c, authorization != "", cookie != ""); err != nil {
			return stop(err)
		}

		switch {
		case authorization != "":
			if err := rs.authenticateHeader(c, authorization); err != nil {
				return stop(err)
			}
		case cookie != "":
			// a websocket upgrade from a foreign page must not ride on the cookie
			if !isWebsocketPath(path) || rs.originAllowed(c, req.Header.Get(echo.HeaderOrigin)) {
				user, sess, err := rs.authenticator.AuthenticateSession(cookie, c.RealIP())
				if err != nil {
					rs.clearSessionCookie(c)
					if !isPublicPath(path) {
						return rs.unauthorized(c)
					}
				} else {
					rs.setSessionUser(c, user, sess)
				}
			}
		}

		user := UserFromContext(c)
		if user == nil {
			if isPublicPath(path) || isWebsocketPath(path) {
				return next(c)
			}
			return rs.unauthorized(c)
		}
		if err := rs.authorize(c, user); err != nil {
			return stop(err)
		}
		return next(c)
	}
}

// setSessionUser puts the user of a session into the context. The session of a kiosk
// account that acts as someone else runs as that user (docs/auth.md section 18).
func (rs *RestService) setSessionUser(c *echo.Context, user *auth.User, sess *auth.Session) {
	if acting, until := rs.authenticator.KioskActing(sess); acting != nil {
		c.Set(contextKeyKioskAccount, user)
		c.Set(contextKeyActingUntil, until)
		user = acting
	}
	c.Set(contextKeyUser, user)
	c.Set(contextKeySession, sess)
	c.Set(contextKeyAuthMethod, AuthMethodSession)
}

// kioskAccountFromContext returns the kiosk account of a session that acts as another user, or nil
func kioskAccountFromContext(c *echo.Context) *auth.User {
	u, _ := c.Get(contextKeyKioskAccount).(*auth.User)
	return u
}

// isKioskBlockedPath reports whether a path is closed to a kiosk session that acts as a user:
// nobody changes accounts, sessions or settings from the screen at the door
func isKioskBlockedPath(path string) bool {
	return strings.HasPrefix(path, "/account/") || strings.HasPrefix(path, "/admin/") || strings.HasPrefix(path, "/auth/reauth/") ||
		path == "/auth/logout/" || strings.HasPrefix(path, "/push/") || strings.HasPrefix(path, "/oauth/requests/")
}

// isForeignBasicAuth reports whether the request has Basic auth whose password is no app token
func isForeignBasicAuth(req *http.Request) bool {
	_, password, ok := req.BasicAuth()
	return ok && !auth.ValidAppToken(password)
}

// authenticateHeader handles the Authorization header. An invalid header is a 401, the
// cookie is not tried.
func (rs *RestService) authenticateHeader(c *echo.Context, authorization string) error {
	scheme, value, _ := strings.Cut(authorization, " ")
	value = strings.TrimSpace(value)
	switch strings.ToLower(scheme) {
	case "bearer":
		if auth.ValidSessionToken(value) {
			user, sess, err := rs.authenticator.AuthenticateSession(value, c.RealIP())
			if err != nil {
				return responded(rs.unauthorized(c))
			}
			rs.setSessionUser(c, user, sess)
			return nil
		}
		if auth.ValidAppToken(value) || auth.ValidOAuthAccessToken(value) {
			return rs.authenticateAppToken(c, value, "")
		}
		return responded(rs.unauthorized(c))
	case "basic":
		username, password, ok := c.Request().BasicAuth()
		if !ok {
			return responded(rs.unauthorized(c))
		}
		if auth.ValidAppToken(password) {
			// username + app token, for tools that only speak basic auth; account passwords
			// are not accepted here
			return rs.authenticateAppToken(c, password, username)
		}
		return responded(rs.unauthorized(c))
	}
	return responded(rs.unauthorized(c))
}

// authorize applies the route group rules of docs/auth.md section 4
func (rs *RestService) authorize(c *echo.Context, user *auth.User) error {
	req := c.Request()
	path := req.URL.Path
	method := authMethodFromContext(c)
	isAccount := strings.HasPrefix(path, "/account/")
	isAdmin := strings.HasPrefix(path, "/admin/")
	// push subscriptions end with the session that made them
	isPush := strings.HasPrefix(path, "/push/")
	// the decision on an OAuth request is the user's, never an app's
	isOAuthConsent := strings.HasPrefix(path, "/oauth/requests/")
	if kioskAccountFromContext(c) != nil && isKioskBlockedPath(path) {
		return responded(apiError(c, http.StatusForbidden, CodeKioskActing, "this is not possible while the kiosk acts as a user: go back to the kiosk first", nil))
	}
	needsSession := isAccount || isAdmin || isPush || isOAuthConsent || path == "/auth/logout/" || strings.HasPrefix(path, "/auth/reauth/")

	if needsSession && method != AuthMethodSession {
		return responded(apiError(c, http.StatusForbidden, CodeForbidden, "this endpoint needs a session (log in with a password or passkey)", nil))
	}
	if method == AuthMethodSession && rs.authenticator.SecondFactorSetupRequired(user) && !isRestrictedAllowed(req.Method, path) {
		return responded(apiError(c, http.StatusForbidden, CodeSecondFactorSetupRequired, "set up a second factor (TOTP or a passkey) first", nil))
	}
	if isAdmin && !user.IsAdmin() {
		return responded(apiError(c, http.StatusForbidden, CodeForbidden, "only admins may do this", nil))
	}
	// readers may change their own pins and push subscriptions, the handler checks the family pins
	isPins := strings.HasPrefix(path, "/pins/")
	// what an account saw is its own state, like pins: readers and read tokens set it too
	isSeen := strings.HasPrefix(path, "/document/") && strings.HasSuffix(path, "/seen/") && req.Method == http.MethodPut
	// the search history is the account's own state too: what it searched for, not the wiki
	isSearchHistory := path == "/search-history/sync/"
	if t := AppTokenFromContext(c); t != nil && t.OAuthClientID != "" && path != EndpointPathMCP {
		// OAuth grants are bound to their resource, the MCP endpoint (RFC 8707)
		return responded(apiError(c, http.StatusForbidden, CodeForbidden, "this OAuth token is only valid for the MCP endpoint", nil))
	}
	// MCP requests are all POST: readers and read tokens only get the read tools
	if path == EndpointPathMCP {
		return nil
	}
	if !user.CanWrite() && !isReadOnlyMethod(req.Method) && !isAccount && !isPins && !isSeen && !isSearchHistory && !isPush && !isOAuthConsent && !strings.HasPrefix(path, "/auth/") && !strings.HasPrefix(path, "/kiosk/") {
		return responded(apiError(c, http.StatusForbidden, CodeForbidden,
			"user '"+user.Username+"' has the role '"+user.Role+"' and may not change anything", nil))
	}
	if t := AppTokenFromContext(c); t != nil && t.Scope != auth.ScopeWrite && !isReadOnlyMethod(req.Method) && !isSeen && !isSearchHistory {
		// also no websocket tickets: a ticket carries the account, not the token's scope
		return responded(apiError(c, http.StatusForbidden, CodeForbidden, "the app token has the scope 'read' and may not change anything", nil))
	}
	return nil
}

// checkCSRF requires X-Requested-With and an allowed Origin on state-changing requests that
// are not authenticated by an Authorization header
func (rs *RestService) checkCSRF(c *echo.Context, hasAuthorization bool, hasCookie bool) error {
	req := c.Request()
	if isReadOnlyMethod(req.Method) || hasAuthorization {
		return nil
	}
	if req.Header.Get("X-Requested-With") == "" {
		return responded(apiError(c, http.StatusForbidden, CodeCSRFCheckFailed, "the header X-Requested-With is required", nil))
	}
	origin := req.Header.Get(echo.HeaderOrigin)
	if origin == "" {
		if hasCookie {
			return responded(apiError(c, http.StatusForbidden, CodeOriginNotAllowed, "the Origin header is required with the session cookie", nil))
		}
		return nil
	}
	if !rs.originAllowed(c, origin) {
		return responded(apiError(c, http.StatusForbidden, CodeOriginNotAllowed, "the origin "+origin+" is not allowed", nil))
	}
	return nil
}

// originAllowed reports whether an Origin is the backend's own origin or a configured one.
// An empty origin (native clients) is allowed.
func (rs *RestService) originAllowed(c *echo.Context, origin string) bool {
	if origin == "" {
		return true
	}
	if strings.EqualFold(origin, rs.ownOrigin(c)) {
		return true
	}
	for _, allowed := range rs.allowedOrigins {
		if strings.EqualFold(strings.TrimRight(allowed, "/"), origin) {
			return true
		}
	}
	return false
}

func (rs *RestService) ownOrigin(c *echo.Context) string {
	scheme := "http"
	if rs.isHTTPS(c) {
		scheme = "https"
	}
	return scheme + "://" + c.Request().Host
}

// isHTTPS reports whether the client uses HTTPS: directly, or through a trusted proxy
func (rs *RestService) isHTTPS(c *echo.Context) bool {
	req := c.Request()
	if req.TLS != nil {
		return true
	}
	return rs.fromTrustedProxy(req) && strings.EqualFold(req.Header.Get(echo.HeaderXForwardedProto), "https")
}

func (rs *RestService) fromTrustedProxy(req *http.Request) bool {
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		host = req.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range rs.trustedProxies {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// cookieSecure decides the Secure flag (and the cookie name) of the session cookie
func (rs *RestService) cookieSecure(c *echo.Context) bool {
	switch rs.authenticator.CookieSecure() {
	case auth.CookieSecureAlways:
		return true
	case auth.CookieSecureNever:
		return false
	}
	return rs.isHTTPS(c)
}

// sessionCookie returns the session token of the request cookie, or ""
func (rs *RestService) sessionCookie(c *echo.Context) string {
	for _, name := range []string{cookieNameSecure, cookieNameInsecure} {
		if ck, err := c.Cookie(name); err == nil && ck.Value != "" {
			return ck.Value
		}
	}
	return ""
}

func (rs *RestService) setSessionCookie(c *echo.Context, token string, expires time.Time) {
	secure := rs.cookieSecure(c)
	name := cookieNameInsecure
	if secure {
		name = cookieNameSecure
	}
	maxAge := int(time.Until(expires).Seconds())
	// Secure is off only for plain HTTP (development), see server.auth.cookieSecure
	c.SetCookie(&http.Cookie{ //nolint:gosec // see above
		Name: name, Value: token, Path: "/", MaxAge: maxAge, Expires: expires,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode,
	})
}

func (rs *RestService) clearSessionCookie(c *echo.Context) {
	for _, name := range []string{cookieNameSecure, cookieNameInsecure} {
		if _, err := c.Cookie(name); err == nil {
			c.SetCookie(&http.Cookie{ //nolint:gosec // clears a cookie
				Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
				Secure: name == cookieNameSecure, SameSite: http.SameSiteLaxMode,
			})
		}
	}
}

// unauthorized writes a 401 response
func (rs *RestService) unauthorized(c *echo.Context) error {
	if c.Request().URL.Path == EndpointPathMCP && rs.authenticator.Enabled() {
		c.Response().Header().Set(echo.HeaderWWWAuthenticate, rs.mcpChallenge(c))
	}
	return apiError(c, http.StatusUnauthorized, CodeUnauthenticated, "missing or invalid credentials", nil)
}

// requestInfo describes the client for audit events and rate limits
func requestInfo(c *echo.Context) auth.RequestInfo {
	return auth.RequestInfo{IP: c.RealIP(), UserAgent: c.Request().UserAgent()}
}

// limitIP applies the per-IP rate limit of the login endpoints
func (rs *RestService) limitIP(c *echo.Context) error {
	if err := rs.authenticator.AllowIP(c.RealIP()); err != nil {
		return responded(rs.authError(c, err))
	}
	return nil
}

// authErrorResponses maps the plain errors of the auth package to responses
var authErrorResponses = []struct {
	err    error
	status int
	code   string
}{
	{auth.ErrInvalidCredentials, http.StatusUnauthorized, CodeInvalidCredentials},
	{auth.ErrAccountDisabled, http.StatusForbidden, CodeAccountDisabled},
	{auth.ErrChallengeExpired, http.StatusUnauthorized, CodeChallengeExpired},
	{auth.ErrInvalidLink, http.StatusBadRequest, CodeInvalidLink},
	{auth.ErrInvalidUsername, http.StatusBadRequest, CodeInvalidUsername},
	{auth.ErrUsernameTaken, http.StatusConflict, CodeUsernameTaken},
	{auth.ErrInvalidDisplayName, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidNote, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidColor, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidEmail, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidTOTPCode, http.StatusBadRequest, CodeInvalidSecondFactor},
	{auth.ErrTOTPAlreadyEnabled, http.StatusConflict, CodeTOTPAlreadyEnabled},
	{auth.ErrTOTPNotEnabled, http.StatusConflict, CodeTOTPNotEnabled},
	{auth.ErrNoTOTPEnrollment, http.StatusConflict, CodeConflict},
	{auth.ErrLastLoginMethod, http.StatusConflict, CodeLastLoginMethod},
	{auth.ErrSecondFactorRequired, http.StatusConflict, CodeSecondFactorRequired},
	{auth.ErrPasskeysDisabled, http.StatusNotFound, CodePasskeysDisabled},
	{auth.ErrPasskeyVerificationFailed, http.StatusUnauthorized, CodePasskeyVerificationFailed},
	{auth.ErrPasskeyRegistrationFailed, http.StatusBadRequest, CodePasskeyRegistrationFailed},
	{auth.ErrInvalidPasskeyName, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidTokenName, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidTokenScope, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidTokenExpiry, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidTokenExpiresAt, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrDeviceLinkRedeemed, http.StatusConflict, CodeConflict},
	{auth.ErrInvalidAccessRequest, http.StatusBadRequest, CodeInvalidAccessRequest},
	{auth.ErrInvalidAccessRequestName, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidAccessRequestText, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrInvalidAccessRequestClaim, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrTooManyAccessRequests, http.StatusTooManyRequests, CodeTooManyAccessRequests},
	{auth.ErrAccessRequestDecided, http.StatusConflict, CodeConflict},
	{auth.ErrNotKiosk, http.StatusForbidden, CodeForbidden},
	{auth.ErrInvalidPattern, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrKioskRole, http.StatusBadRequest, CodeBadRequest},
	{auth.ErrKioskPattern, http.StatusBadRequest, CodeBadRequest},
}

// authError maps errors of the auth package to responses
func (rs *RestService) authError(c *echo.Context, err error) error {
	var rl *auth.RateLimitError
	var weak *auth.WeakPasswordError
	var second *auth.SecondFactorError
	var guard *auth.ErrAdminGuard
	var wrong *auth.WrongPatternError
	var locked *auth.PatternLockedError
	switch {
	case errors.As(err, &wrong):
		return apiError(c, http.StatusUnauthorized, CodeInvalidPattern, err.Error(), map[string]any{"triesLeft": wrong.TriesLeft})
	case errors.As(err, &locked):
		secs := max(1, int(time.Until(locked.Until).Seconds())+1)
		c.Response().Header().Set("Retry-After", strconv.Itoa(secs))
		return apiError(c, http.StatusTooManyRequests, CodePatternLocked, err.Error(), map[string]any{"lockedUntil": locked.Until, "retryAfter": secs})
	case errors.As(err, &rl):
		c.Response().Header().Set("Retry-After", strconv.Itoa(rl.Seconds()))
		return apiError(c, http.StatusTooManyRequests, CodeRateLimited, err.Error(), map[string]any{"retryAfter": rl.Seconds()})
	case errors.As(err, &weak):
		return apiError(c, http.StatusBadRequest, CodeWeakPassword, err.Error(), map[string]any{
			"reason": weak.Reason, "minLength": auth.PasswordMinLength, "maxLength": auth.PasswordMaxLength})
	case errors.As(err, &second):
		return apiError(c, http.StatusUnauthorized, CodeInvalidSecondFactor, err.Error(), map[string]any{"attemptsLeft": second.AttemptsLeft})
	case errors.As(err, &guard):
		return apiError(c, http.StatusConflict, CodeConflict, err.Error(), nil)
	case errors.Is(err, auth.ErrNotFound):
		return apiError(c, http.StatusNotFound, CodeNotFound, "not found", nil)
	case errors.Is(err, auth.ErrUnauthenticated):
		return rs.unauthorized(c)
	}
	for _, r := range authErrorResponses {
		if errors.Is(err, r.err) {
			return apiError(c, r.status, r.code, err.Error(), nil)
		}
	}
	log.Printf("auth: %v", err)
	return apiError(c, http.StatusInternalServerError, CodeInternal, "internal error", nil)
}

// sessionIDFromContext returns the id of the session that authenticated a request, or ""
func sessionIDFromContext(c *echo.Context) string {
	if sess := SessionFromContext(c); sess != nil {
		return sess.ID
	}
	return ""
}

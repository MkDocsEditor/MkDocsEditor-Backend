package api

import (
	"net/http"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/labstack/echo/v5"
)

// FeatureKioskSwitch means kiosk accounts can switch to a family member by a pattern, see docs/auth.md section 18
const FeatureKioskSwitch = "kiosk-switch"

type (
	// KioskPatternRequest is the body of PUT /account/kiosk-pattern/ and the pattern of a switch:
	// the dots of the 3x3 grid in the order they were drawn, numbered 0 to 8 row by row
	KioskPatternRequest struct {
		Pattern []int `json:"pattern"`
	}

	KioskSwitchRequest struct {
		UserID  string `json:"userId"`
		Pattern []int  `json:"pattern"`
	}

	KioskSwitchResponse struct {
		User        *UserView `json:"user"`
		ActingUntil time.Time `json:"actingUntil"`
	}

	KioskTouchResponse struct {
		ActingUntil time.Time `json:"actingUntil"`
	}
)

// registerKioskRoutes adds the endpoints of kiosk sessions
func (rs *RestService) registerKioskRoutes(echoRest *echo.Echo) {
	echoRest.PUT("/account/kiosk-pattern/", rs.putKioskPattern)
	echoRest.DELETE("/account/kiosk-pattern/", rs.deleteKioskPattern)
	echoRest.GET("/kiosk/users/", rs.kioskUsers)
	echoRest.POST("/kiosk/switch/", rs.kioskSwitch)
	echoRest.POST("/kiosk/touch/", rs.kioskTouch)
	echoRest.POST("/kiosk/return/", rs.kioskReturn)
}

// PUT /account/kiosk-pattern/
func (rs *RestService) putKioskPattern(c *echo.Context) error {
	var r KioskPatternRequest
	if err := decodeJSON(c, &r); err != nil {
		return err
	}
	if err := rs.requireReauth(c); err != nil {
		return err
	}
	if err := rs.authenticator.SetKioskPattern(UserFromContext(c).ID, r.Pattern, requestInfo(c)); err != nil {
		return rs.authError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// DELETE /account/kiosk-pattern/
func (rs *RestService) deleteKioskPattern(c *echo.Context) error {
	if err := rs.authenticator.RemoveKioskPattern(UserFromContext(c).ID, requestInfo(c)); err != nil {
		return rs.authError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// kioskSession returns the session of the request when it belongs to a kiosk account
func (rs *RestService) kioskSession(c *echo.Context) (*auth.Session, error) {
	sess := SessionFromContext(c)
	if !rs.authenticator.IsKioskSession(sess) {
		return nil, responded(apiError(c, http.StatusForbidden, CodeForbidden, "only sessions of kiosk accounts may do this", nil))
	}
	return sess, nil
}

// GET /kiosk/users/
func (rs *RestService) kioskUsers(c *echo.Context) error {
	if _, err := rs.kioskSession(c); err != nil {
		return err
	}
	users, err := rs.authenticator.KioskUsers()
	if err != nil {
		return rs.authError(c, err)
	}
	return c.JSONPretty(http.StatusOK, users, jsonIndent)
}

// POST /kiosk/switch/
func (rs *RestService) kioskSwitch(c *echo.Context) error {
	sess, err := rs.kioskSession(c)
	if err != nil {
		return err
	}
	var r KioskSwitchRequest
	if err = decodeJSON(c, &r); err != nil {
		return err
	}
	if err = rs.limitIP(c); err != nil {
		return err
	}
	user, until, err := rs.authenticator.KioskSwitch(sess, r.UserID, r.Pattern, requestInfo(c))
	if err != nil {
		return rs.authError(c, err)
	}
	return c.JSONPretty(http.StatusOK, &KioskSwitchResponse{User: rs.userView(user), ActingUntil: until}, jsonIndent)
}

// POST /kiosk/touch/
func (rs *RestService) kioskTouch(c *echo.Context) error {
	sess, err := rs.kioskSession(c)
	if err != nil {
		return err
	}
	until, ok := rs.authenticator.KioskTouch(sess)
	if !ok {
		return apiError(c, http.StatusConflict, CodeNotActing, "the kiosk acts as nobody", nil)
	}
	return c.JSONPretty(http.StatusOK, &KioskTouchResponse{ActingUntil: until}, jsonIndent)
}

// POST /kiosk/return/
func (rs *RestService) kioskReturn(c *echo.Context) error {
	sess, err := rs.kioskSession(c)
	if err != nil {
		return err
	}
	if err = rs.authenticator.KioskReturn(sess, requestInfo(c)); err != nil {
		return rs.authError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

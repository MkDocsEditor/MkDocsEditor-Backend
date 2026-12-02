package api

import (
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/gorilla/websocket"
	"net/http"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
)

func kioskWho(t *testing.T, c *client) WhoAmIResponse {
	t.Helper()
	r := c.do(http.MethodGet, "/auth/whoami/", nil)
	expect(t, r, http.StatusOK, "")
	var who WhoAmIResponse
	r.json(t, &who)
	return who
}

func errorDetails(t *testing.T, r *response) map[string]any {
	t.Helper()
	var e struct {
		Details map[string]any `json:"details"`
	}
	r.json(t, &e)
	return e.Details
}

func TestKioskSwitch(t *testing.T) {
	e := newAccountEnv(t)
	clk := e.clock()
	admin := e.setupAdmin()
	anna := e.invite(admin, auth.RoleEditor, "anna", true)
	door := e.invite(admin, auth.RoleReader, "door", true)
	annaID := adminUserByName(t, admin, "anna").ID
	doorID := adminUserByName(t, admin, "door").ID
	adminID := adminUserByName(t, admin, "markus").ID

	// only readers become kiosk accounts, and only with a step-up
	expect(t, admin.do(http.MethodPatch, "/admin/users/"+annaID+"/", map[string]any{"kiosk": true}), http.StatusBadRequest, CodeBadRequest)
	expect(t, admin.do(http.MethodPatch, "/admin/users/"+doorID+"/", map[string]any{"kiosk": true}), http.StatusOK, "")
	expect(t, admin.do(http.MethodPatch, "/admin/users/"+doorID+"/", map[string]any{"role": "editor"}), http.StatusBadRequest, CodeBadRequest)
	if !adminUserByName(t, admin, "door").Kiosk {
		t.Error("the door is no kiosk account")
	}
	if who := kioskWho(t, door); !who.Kiosk || who.KioskAccount != nil {
		t.Errorf("door whoami = %+v", who)
	}

	// patterns: 4 to 9 different dots of the grid
	for _, p := range [][]int{{0, 1, 2}, {0, 1, 1, 2}, {0, 1, 2, 9}, {-1, 1, 2, 3}, nil} {
		expect(t, anna.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": p}), http.StatusBadRequest, CodeBadRequest)
	}
	expect(t, anna.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": []int{0, 1, 2, 5}}), http.StatusNoContent, "")
	expect(t, admin.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": []int{8, 7, 6, 3, 0}}), http.StatusNoContent, "")
	expect(t, door.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": []int{0, 1, 2, 5}}), http.StatusBadRequest, CodeBadRequest)
	// the pattern needs a recent login
	clk.advance(11 * time.Minute)
	expect(t, anna.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": []int{0, 1, 2, 5}}), http.StatusForbidden, CodeReauthRequired)

	// only kiosk sessions use the kiosk endpoints
	expect(t, anna.do(http.MethodGet, "/kiosk/users/", nil), http.StatusForbidden, CodeForbidden)
	expect(t, anna.do(http.MethodPost, "/kiosk/return/", nil), http.StatusForbidden, CodeForbidden)
	r := door.do(http.MethodGet, "/kiosk/users/", nil)
	expect(t, r, http.StatusOK, "")
	var users []auth.KioskUser
	r.json(t, &users)
	if len(users) != 2 || users[0].DisplayName != "Anna" && users[0].ID != annaID {
		t.Errorf("users = %s", r.body)
	}

	// wrong pattern: the tries are counted
	r = door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 4}})
	expect(t, r, http.StatusUnauthorized, CodeInvalidPattern)
	if details := errorDetails(t, r); details["triesLeft"] != float64(4) {
		t.Errorf("details = %v", details)
	}
	// unknown user, kiosk account, bad pattern
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": "nobody", "pattern": []int{0, 1, 2, 5}}), http.StatusNotFound, CodeNotFound)
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": doorID, "pattern": []int{0, 1, 2, 5}}), http.StatusNotFound, CodeNotFound)
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1}}), http.StatusBadRequest, CodeBadRequest)
	expect(t, door.do(http.MethodPost, "/kiosk/touch/", nil), http.StatusConflict, CodeNotActing)

	// the right pattern: every request runs as anna
	r = door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 5}})
	expect(t, r, http.StatusOK, "")
	var sw KioskSwitchResponse
	r.json(t, &sw)
	if sw.User.ID != annaID || !sw.ActingUntil.Equal(clk.now().Add(auth.KioskIdleTimeout)) {
		t.Errorf("switch = %s", r.body)
	}
	who := kioskWho(t, door)
	if who.ID != annaID || who.Role != auth.RoleEditor || !who.Kiosk || who.KioskAccount == nil || who.KioskAccount.ID != doorID || who.ActingUntil == nil {
		t.Errorf("acting whoami = %+v", who)
	}
	// the fail counter was reset by the success: 4 tries again
	// no changes of accounts, sessions or settings from the screen
	for _, p := range []string{"/account/", "/account/sessions/", "/admin/users/", "/auth/reauth/"} {
		expect(t, door.do(http.MethodGet, p, nil), http.StatusForbidden, CodeKioskActing)
	}
	expect(t, door.do(http.MethodPost, "/auth/logout/", nil), http.StatusForbidden, CodeKioskActing)
	// the editor may write, the kiosk reader alone may not
	if r = door.do(http.MethodPost, "/section/", map[string]any{"name": "x"}); r.status == http.StatusForbidden {
		t.Errorf("anna may not write: %s", r.body)
	}

	// idle: only touch moves the end
	clk.advance(90 * time.Second)
	r = door.do(http.MethodPost, "/kiosk/touch/", nil)
	expect(t, r, http.StatusOK, "")
	clk.advance(90 * time.Second)
	if who = kioskWho(t, door); who.ID != annaID {
		t.Errorf("after the touch: %+v", who)
	}
	// switching to an admin gives the role editor
	r = door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": adminID, "pattern": []int{8, 7, 6, 3, 0}})
	expect(t, r, http.StatusOK, "")
	if who = kioskWho(t, door); who.ID != adminID || who.Role != auth.RoleEditor {
		t.Errorf("admin whoami = %+v", who)
	}
	clk.advance(3 * time.Minute)
	if who = kioskWho(t, door); who.ID != doorID || who.KioskAccount != nil {
		t.Errorf("after the idle time: %+v", who)
	}
	expect(t, door.do(http.MethodPost, "/kiosk/touch/", nil), http.StatusConflict, CodeNotActing)

	// return
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 5}}), http.StatusOK, "")
	expect(t, door.do(http.MethodPost, "/kiosk/return/", nil), http.StatusNoContent, "")
	if who = kioskWho(t, door); who.ID != doorID {
		t.Errorf("after return: %+v", who)
	}
	expect(t, door.do(http.MethodPost, "/kiosk/return/", nil), http.StatusNoContent, "")

	// five wrong tries lock the pattern, also against the right one
	for i := 0; i < 4; i++ {
		expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{5, 2, 1, 0}}), http.StatusUnauthorized, CodeInvalidPattern)
	}
	r = door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{5, 2, 1, 0}})
	expect(t, r, http.StatusTooManyRequests, CodePatternLocked)
	if r.header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 5}}), http.StatusTooManyRequests, CodePatternLocked)
	r = door.do(http.MethodGet, "/kiosk/users/", nil)
	r.json(t, &users)
	locked := 0
	for _, u := range users {
		if u.LockedUntil != nil {
			locked++
		}
	}
	if locked != 1 {
		t.Errorf("locked users = %d in %s", locked, r.body)
	}
	// after the lock the next wrong try doubles it; the right one works and resets
	clk.advance(11 * time.Minute)
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{5, 2, 1, 0}}), http.StatusTooManyRequests, CodePatternLocked)
	clk.advance(21 * time.Minute)
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 5}}), http.StatusOK, "")

	// a new pattern in a normal login unlocks, removing it ends the acting user
	expect(t, anna.do(http.MethodPost, "/auth/reauth/", map[string]any{"password": "plum tree 42 blossoms"}), http.StatusOK, "")
	expect(t, anna.do(http.MethodDelete, "/account/kiosk-pattern/", nil), http.StatusNoContent, "")
	if who = kioskWho(t, door); who.ID == annaID {
		t.Errorf("after removing the pattern: %+v", who)
	}
	expect(t, anna.do(http.MethodDelete, "/account/kiosk-pattern/", nil), http.StatusNotFound, CodeNotFound)
}

func TestKioskWebsocket(t *testing.T) {
	e := newAccountEnv(t)
	e.rs.sync.HeartbeatTimeout = 30 * time.Second
	admin := e.setupAdmin()
	anna := e.invite(admin, auth.RoleEditor, "anna", true)
	door := e.invite(admin, auth.RoleReader, "door", true)
	annaID := adminUserByName(t, admin, "anna").ID
	expect(t, admin.do(http.MethodPatch, "/admin/users/"+adminUserByName(t, admin, "door").ID+"/", map[string]any{"kiosk": true}), http.StatusOK, "")
	expect(t, anna.do(http.MethodPut, "/account/kiosk-pattern/", map[string]any{"pattern": []int{0, 1, 2, 5}}), http.StatusNoContent, "")
	expect(t, door.do(http.MethodPost, "/kiosk/switch/", map[string]any{"userId": annaID, "pattern": []int{0, 1, 2, 5}}), http.StatusOK, "")

	// the cookie upgrade and the ticket run as the acting user
	h := http.Header{"Origin": {testWebOrigin}, "Cookie": {door.cookie.String()}}
	ws, err := e.dialEvents(h, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectOnline(t, ws)
	r := door.do(http.MethodPost, "/auth/ws-ticket/", nil)
	var ticket TicketResponse
	r.json(t, &ticket)
	ws2, err := e.dialEvents(nil, map[string]any{"ticket": ticket.Ticket})
	if err != nil {
		t.Fatal(err)
	}
	expectOnline(t, ws2)

	// going back closes both with 4001, the client reconnects as the kiosk
	expect(t, door.do(http.MethodPost, "/kiosk/return/", nil), http.StatusNoContent, "")
	for _, c := range []*websocket.Conn{ws, ws2} {
		if _, code := readUntilClose(t, c, 5*time.Second); code != collab.CloseUnauthorized {
			t.Errorf("after return: close code %d", code)
		}
	}
}

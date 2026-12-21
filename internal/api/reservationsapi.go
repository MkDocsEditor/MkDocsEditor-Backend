package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"path"
	"path/filepath"
	"strconv"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
)

// Files and pages that clients register before they send them, so people can work offline. See
// docs/offline-resources.md.

const (
	// CodeHashMismatch is a registered file whose bytes have another sha256
	CodeHashMismatch = "hash-mismatch"
	// headerReservationReceived tells how many bytes of a registered file the server has
	headerReservationReceived = "Reservation-Received"
	// headerReservationReason is the reason of a HEAD /reservations/{id}/ answered 403
	headerReservationReason = "Reservation-Reason"
	// maxRegistrationBodyBytes limits the body of POST /reservations/: room for a few pages
	// with the largest state (4 MiB each, a third more in base64) and many files
	maxRegistrationBodyBytes = 16 << 20
)

type (
	// ReservationsResponse is the answer of POST /reservations/
	ReservationsResponse struct {
		Results []*ReservationResult `json:"results"`
	}

	// ReservationResult is the answer for one item, with who changed a version a replace kept
	ReservationResult struct {
		*reservations.Result
		KeptBoth *KeptBothVersion `json:"keptBoth,omitempty"`
	}

	// KeptBothVersion is the version a replace did not overwrite, see
	// docs/offline-resources.md section 12
	KeptBothVersion struct {
		reservations.KeptBoth
		// ChangedBy is the author of its last commit, nil without git
		ChangedBy *HistoryAuthor `json:"changedBy,omitempty"`
	}

	// Uploader is the account that registered a file
	Uploader struct {
		AccountID   string `json:"accountId"`
		DisplayName string `json:"displayName"`
		Color       string `json:"color"`
	}

	// ReservationEntry is a registration in GET /reservations/
	ReservationEntry struct {
		ReservationID string     `json:"reservationId"`
		Type          string     `json:"type"`
		Path          string     `json:"path"`
		ID            string     `json:"id"`
		State         string     `json:"state"`
		Size          int64      `json:"size"`
		Received      int64      `json:"received"`
		MimeType      string     `json:"mimeType"`
		Uploader      Uploader   `json:"uploader"`
		Device        string     `json:"device"`
		CreatedAt     time.Time  `json:"createdAt"`
		UpdatedAt     time.Time  `json:"updatedAt"`
		ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
		Reason        string     `json:"reason,omitempty"`
		Message       string     `json:"message,omitempty"`
	}

	// ReservationList is the answer of GET /reservations/
	ReservationList struct {
		Reservations []*ReservationEntry `json:"reservations"`
	}
)

// registerReservationRoutes adds the endpoints below /reservations/. They are not below
// /uploads/, whose authentication the middleware skips.
func (rs *RestService) registerReservationRoutes(echoRest *echo.Echo) {
	echoRest.GET("/reservations/", rs.getReservations)
	echoRest.POST("/reservations/", rs.postReservations)
	echoRest.HEAD("/reservations/:"+urlParamID+"/", rs.headReservation)
	echoRest.DELETE("/reservations/:"+urlParamID+"/", rs.deleteReservation)
	echoRest.PUT("/reservations/:"+urlParamID+"/content/", rs.putReservationContent)
}

// requireWrite answers 403 unless the request may change content: editors and admins, app
// tokens with the scope write. The middleware lets readers do HEAD requests.
func (rs *RestService) requireWrite(c *echo.Context) error {
	user := UserFromContext(c)
	if !user.CanWrite() {
		return apiError(c, http.StatusForbidden, CodeForbidden, "user '"+user.Username+"' has the role '"+user.Role+"' and may not change anything", nil)
	}
	if t := AppTokenFromContext(c); t != nil && t.Scope != auth.ScopeWrite {
		return apiError(c, http.StatusForbidden, CodeForbidden, "the app token has the scope 'read' and may not change anything", nil)
	}
	return nil
}

// reservationError writes the answer of a failed reservations request
func (rs *RestService) reservationError(c *echo.Context, err error) error {
	var re *reservations.Error
	if !errors.As(err, &re) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return apiError(c, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the request body is too large", map[string]any{"maxBytes": tooLarge.Limit})
		}
		return rs.ReturnError(c, err)
	}
	details := map[string]any{}
	if re.Reason != "" {
		details["reason"] = re.Reason
	}
	switch re.Kind {
	case reservations.KindNotFound:
		return apiError(c, http.StatusNotFound, CodeNotFound, re.Message, nil)
	case reservations.KindForbidden:
		if len(details) == 0 {
			details = nil
		}
		return apiError(c, http.StatusForbidden, CodeForbidden, re.Message, details)
	case reservations.KindConflict:
		details["received"] = re.Received
		return apiError(c, http.StatusConflict, CodeConflict, re.Message, details)
	case reservations.KindHashMismatch:
		return apiError(c, http.StatusUnprocessableEntity, CodeHashMismatch, re.Message, details)
	}
	if len(details) == 0 {
		details = nil
	}
	return apiError(c, http.StatusBadRequest, CodeBadRequest, re.Message, details)
}

// GET /reservations/: the file registrations others are waiting for
func (rs *RestService) getReservations(c *echo.Context) error {
	list := rs.reservations.List()
	result := &ReservationList{Reservations: make([]*ReservationEntry, 0, len(list))}
	users := map[string]Uploader{}
	for _, r := range list {
		uploader, ok := users[r.AccountID]
		if !ok {
			uploader = rs.uploader(r.AccountID)
			users[r.AccountID] = uploader
		}
		e := &ReservationEntry{
			ReservationID: r.ReservationID,
			Type:          r.Type,
			Path:          r.Path,
			ID:            rs.reservations.ID(r.Path),
			State:         r.State,
			Size:          r.Size,
			Received:      r.Received,
			MimeType:      r.MimeType,
			Uploader:      uploader,
			Device:        r.Device,
			CreatedAt:     r.CreatedAt,
			UpdatedAt:     r.UpdatedAt,
			Reason:        r.Reason,
			Message:       r.Message,
		}
		if expires := rs.reservations.ExpiresAt(r); !expires.IsZero() {
			e.ExpiresAt = &expires
		}
		result.Reservations = append(result.Reservations, e)
	}
	return c.JSONPretty(http.StatusOK, result, jsonIndent)
}

// uploader describes the account of a registration
func (rs *RestService) uploader(accountID string) Uploader {
	u := rs.authenticator.UserByID(accountID)
	if u == nil && accountID == auth.AnonymousID {
		u = auth.Anonymous()
	}
	if u == nil {
		return Uploader{AccountID: accountID}
	}
	name := u.DisplayName
	if name == "" {
		name = u.Username
	}
	return Uploader{AccountID: u.ID, DisplayName: name, Color: u.Color}
}

// POST /reservations/: register files before their bytes
func (rs *RestService) postReservations(c *echo.Context) error {
	if err := rs.requireWrite(c); err != nil {
		return err
	}
	req := c.Request()
	req.Body = http.MaxBytesReader(c.Response(), req.Body, maxRegistrationBodyBytes)
	var body reservations.RegisterRequest
	if err := c.Bind(&body); err != nil {
		return rs.ReturnError(c, err)
	}
	user := UserFromContext(c)
	results, err := rs.reservations.Register(user.ID, &body)
	if err != nil {
		return rs.reservationError(c, err)
	}
	for _, r := range results {
		if !r.Created && !r.Recovered {
			continue
		}
		abs := filepath.Join(rs.treeManager.RootPath(), filepath.FromSlash(r.Path))
		if r.Type == wiki.TypeDocument && r.State == reservations.StateDone {
			// git does not track empty folders: only pages are committed
			rs.commitTreeWithBody(user, "Create %s", uploadCommitBody(r.RequestedPath, r.Path), abs)
		}
		if r.Created {
			rs.itemCreatedBy(user.ID, r.Type, abs)
		}
	}
	response := &ReservationsResponse{Results: make([]*ReservationResult, 0, len(results))}
	for _, r := range results {
		response.Results = append(response.Results, rs.reservationResult(r))
	}
	return c.JSONPretty(http.StatusOK, response, jsonIndent)
}

// reservationResult adds the author of the last change of a version a replace kept
func (rs *RestService) reservationResult(r *reservations.Result) *ReservationResult {
	out := &ReservationResult{Result: r}
	if r.KeptBoth == nil {
		return out
	}
	out.KeptBoth = &KeptBothVersion{KeptBoth: *r.KeptBoth}
	if rs.git != nil {
		commits, err := rs.git.Repo().FileHistory(r.KeptBoth.Path, 1)
		if err != nil {
			log.Printf("Unable to read the history of %s: %v", r.KeptBoth.Path, err)
		} else if len(commits) > 0 {
			author := rs.historyAuthor(commits[0].Author)
			out.KeptBoth.ChangedBy = &author
		}
	}
	return out
}

// HEAD /reservations/:id/: how many bytes the server has, for the uploader or an admin
func (rs *RestService) headReservation(c *echo.Context) error {
	if err := rs.requireWrite(c); err != nil {
		return err
	}
	user := UserFromContext(c)
	received, ok, err := rs.reservations.Received(user.ID, user.IsAdmin(), c.Param(urlParamID))
	if !ok {
		return c.NoContent(http.StatusNotFound)
	}
	var re *reservations.Error
	if errors.As(err, &re) && re.Kind == reservations.KindForbidden {
		// a HEAD answer has no body: the reason is a header
		c.Response().Header().Set(headerReservationReason, re.Reason)
		return c.NoContent(http.StatusForbidden)
	}
	c.Response().Header().Set(headerReservationReceived, strconv.FormatInt(received, 10))
	return c.NoContent(http.StatusOK)
}

// DELETE /reservations/:id/: give up a file; ?sha256= lets another editor who has the file
// cancel it
func (rs *RestService) deleteReservation(c *echo.Context) error {
	if err := rs.requireWrite(c); err != nil {
		return err
	}
	user := UserFromContext(c)
	if err := rs.reservations.Cancel(user.ID, user.IsAdmin(), c.Param(urlParamID), c.QueryParam("sha256")); err != nil {
		return rs.reservationError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// PUT /reservations/:id/content/: the bytes of a registered file, whole or in chunks
func (rs *RestService) putReservationContent(c *echo.Context) error {
	if err := rs.requireWrite(c); err != nil {
		return err
	}
	id := c.Param(urlParamID)
	var rng *reservations.Range
	if h := c.Request().Header.Get("Content-Range"); h != "" {
		var err error
		if rng, err = reservations.ParseContentRange(h); err != nil {
			return rs.reservationError(c, err)
		}
	}
	user := UserFromContext(c)
	body := http.MaxBytesReader(c.Response(), c.Request().Body, reservations.MaxChunkBytes)
	upload, err := rs.reservations.Receive(user.ID, id, rng, body)
	// only the uploader may upload, also when an admin sends the bytes
	if received, ok, rerr := rs.reservations.Received(user.ID, false, id); ok && rerr == nil {
		c.Response().Header().Set(headerReservationReceived, strconv.FormatInt(received, 10))
	}
	if err != nil {
		return rs.reservationError(c, err)
	}
	if upload.State != reservations.StateDone {
		return c.NoContent(http.StatusNoContent)
	}
	status := http.StatusOK
	if upload.Completed {
		status = http.StatusCreated
	}
	if upload.Completed && upload.Resource != nil {
		// also when the file was there already: after a crash or a failed commit, the retry
		// finds it with the same sha256 and commits it now (a commit without changes is none)
		switch {
		case upload.Replaced:
			rs.commitTreeWithBody(user, "Replace %s", "", upload.Resource.Path)
		case upload.KeptBoth != nil:
			rs.commitTreeWithBody(user, "Upload %s", "A new version of "+upload.KeptBoth.Path+
				", kept next to it: that file was changed meanwhile.", upload.Resource.Path)
		case upload.Recreated:
			rs.commitTreeWithBody(user, "Upload %s", "A new version of "+upload.RequestedPath+
				", which was deleted meanwhile.", upload.Resource.Path)
		default:
			rs.commitTreeWithBody(user, "Upload %s", uploadCommitBody(upload.RequestedPath, upload.Resource.RelPath), upload.Resource.Path)
		}
	}
	if upload.Resource == nil {
		return c.JSONPretty(status, upload.Result, jsonIndent)
	}
	return c.JSONPretty(status, upload.Resource, jsonIndent)
}

// uploadCommitBody says why a file is not at the path its uploader asked for
func uploadCommitBody(requested string, final string) string {
	if requested == final {
		return ""
	}
	movedFolder := path.Dir(requested) != path.Dir(final)
	renamed := path.Base(requested) != path.Base(final)
	switch {
	case movedFolder && renamed:
		return "Requested as " + requested + ": its folder was moved and the name was taken."
	case movedFolder:
		return "Requested as " + requested + ": its folder was moved."
	}
	return "Renamed from " + requested + ": the name was taken."
}

// commitTreeWithBody is commitTreeAs with a message body
func (rs *RestService) commitTreeWithBody(user *auth.User, format string, body string, absPath string) {
	if rs.git == nil {
		return
	}
	rel, err := filepath.Rel(rs.treeManager.RootPath(), absPath)
	if err != nil || !filepath.IsLocal(rel) {
		log.Printf("Not committing %s: outside the docs folder", absPath)
		return
	}
	rel = filepath.ToSlash(rel)
	rs.git.CommitTreeChangeWithBody(user, fmt.Sprintf(format, rel), body, rel)
}

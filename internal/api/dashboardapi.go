package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/activity"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
)

const (
	// FeaturePins means the server has the pins of docs/dashboard.md
	FeaturePins = "pins"
	// FeatureFeed means the server has the change feed of docs/dashboard.md
	FeatureFeed = "feed"
	// FeaturePinOrder means the pins can be reordered, see docs/dashboard.md
	FeaturePinOrder = "pin-order"
	// FeatureFeedFilters means GET /feed/ takes kind, itemType, exists and author, see docs/dashboard.md
	FeatureFeedFilters = "feed-filters"
	// FeatureFeedRanges means edit summaries have textHash and ranges, see docs/dashboard.md
	FeatureFeedRanges = "feed-ranges"

	feedDefaultLimit = 50
	feedMaxLimit     = 200

	// pseudoAuthorColor is the color of the server's pseudo users
	pseudoAuthorColor = "#868e96"
)

type (
	// Author is who pinned a document or made a feed entry
	Author struct {
		AccountID   string  `json:"accountId,omitempty"`
		Username    string  `json:"username,omitempty"`
		DisplayName string  `json:"displayName"`
		Color       string  `json:"color"`
		Avatar      *string `json:"avatar"`
	}

	// PinResponse is a pinned document
	PinResponse struct {
		DocumentID string `json:"documentId"`
		Path       string `json:"path"`
		Name       string `json:"name"`
		// Title is the page name, see docs/page-meta.md
		Title    string `json:"title"`
		PinnedBy Author `json:"pinnedBy"`
		PinnedAt string `json:"pinnedAt"`
	}

	// PinOrderRequest is the body of PUT /pins/{family|personal}/order/
	PinOrderRequest struct {
		DocumentIDs []string `json:"documentIds"`
	}

	// PinsResponse is the answer of GET /pins/ and of the pin changes
	PinsResponse struct {
		Family   []PinResponse `json:"family"`
		Personal []PinResponse `json:"personal"`
	}

	// FeedEntryResponse is an entry of the feed
	FeedEntryResponse struct {
		ID         string `json:"id"`
		Time       string `json:"time"`
		Kind       string `json:"kind"`
		ItemType   string `json:"itemType"`
		DocumentID string `json:"documentId,omitempty"`
		// Title is the page name of the document at path, null if there is none
		Title   *string           `json:"title"`
		Path    string            `json:"path"`
		OldPath string            `json:"oldPath,omitempty"`
		Authors []Author          `json:"authors"`
		Summary *activity.Summary `json:"summary,omitempty"`
		// Hidden marks, with hidden=include, an entry outside the feed audience of the account
		Hidden bool `json:"hidden,omitempty"`
	}

	// FeedResponse is the answer of GET /feed/
	FeedResponse struct {
		Entries []FeedEntryResponse `json:"entries"`
		Next    *string             `json:"next"`
	}
)

// author describes an account id or one of the server's pseudo users as it is now
func (rs *RestService) author(subject string) Author {
	switch subject {
	case collab.ActorUserDisk:
		return Author{DisplayName: "External change", Color: pseudoAuthorColor}
	case collab.ActorUserServer:
		return Author{DisplayName: "Server", Color: pseudoAuthorColor}
	}
	if u := rs.authenticator.UserByID(subject); u != nil {
		return Author{AccountID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Color: u.Color, Avatar: u.Avatar}
	}
	return Author{AccountID: subject, DisplayName: subject, Color: auth.ColorForUsername(subject)}
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// documentsByPath maps the paths of all documents to them
func (rs *RestService) documentsByPath() map[string]*wiki.Document {
	out := map[string]*wiki.Document{}
	for s := range rs.treeManager.Root().Walk() {
		for _, d := range s.Documents {
			out[d.RelPath] = d
		}
	}
	return out
}

// pinsOf lists the pins of an account. Pins of documents that do not exist are left out: they
// come back when the document does.
func (rs *RestService) pinsOf(accountID string) (*PinsResponse, error) {
	family, personal, err := rs.sync.Activity().Pins(accountID)
	if err != nil {
		return nil, err
	}
	docs := rs.documentsByPath()
	convert := func(pins []activity.Pin) []PinResponse {
		out := []PinResponse{}
		for _, p := range pins {
			d := docs[p.Path]
			if d == nil {
				continue
			}
			out = append(out, PinResponse{DocumentID: d.ID, Path: d.RelPath, Name: d.Name, Title: d.Title,
				PinnedBy: rs.author(p.PinnedBy), PinnedAt: formatTime(p.PinnedAt)})
		}
		return out
	}
	return &PinsResponse{Family: convert(family), Personal: convert(personal)}, nil
}

// GET /pins/
func (rs *RestService) getPins(c *echo.Context) error {
	pins, err := rs.pinsOf(UserFromContext(c).ID)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	return c.JSONPretty(http.StatusOK, pins, jsonIndent)
}

// pinOwner is the owner of a pin list: the account, or the family
func pinOwner(user *auth.User, family bool) string {
	if family {
		return activity.Family
	}
	return user.ID
}

// setPin pins (add) or unpins a document in the personal pins of an account or the family
// pins, and tells the clients. The caller checks who may.
func (rs *RestService) setPin(user *auth.User, d *wiki.Document, family bool, add bool) error {
	var (
		changed bool
		err     error
	)
	if add {
		changed, err = rs.sync.Activity().AddPin(pinOwner(user, family), d.RelPath, user.ID)
	} else {
		changed, err = rs.sync.Activity().RemovePin(pinOwner(user, family), d.RelPath)
	}
	if err == nil && changed {
		rs.sync.PinsChanged(family, user.ID)
	}
	return err
}

// orderPins orders the personal pins of an account or the family pins by paths, and tells the
// clients. The caller checks who may.
func (rs *RestService) orderPins(user *auth.User, family bool, paths []string) error {
	changed, err := rs.sync.Activity().ReorderPins(pinOwner(user, family), paths)
	if err == nil && changed {
		rs.sync.PinsChanged(family, user.ID)
	}
	return err
}

// changePin answers PUT and DELETE of /pins/family/{documentId}/ and /pins/personal/{documentId}/
func (rs *RestService) changePin(family bool, add bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		user := UserFromContext(c)
		if family && !user.CanWrite() {
			return apiError(c, http.StatusForbidden, CodeForbidden, "only editors and admins may change the family pins", nil)
		}
		id := c.Param(urlParamID)
		d := rs.treeManager.GetDocument(id)
		if d == nil {
			return rs.ReturnNotFound(c, id)
		}
		if err := rs.setPin(user, d, family, add); err != nil {
			return rs.ReturnError(c, err)
		}
		return rs.getPins(c)
	}
}

// changePinOrder answers PUT /pins/family/order/ and /pins/personal/order/
func (rs *RestService) changePinOrder(family bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		user := UserFromContext(c)
		if family && !user.CanWrite() {
			return apiError(c, http.StatusForbidden, CodeForbidden, "only editors and admins may change the family pins", nil)
		}
		r := new(PinOrderRequest)
		if err := c.Bind(r); err != nil {
			return apiError(c, http.StatusBadRequest, CodeBadRequest, "the body must be {\"documentIds\": [\"…\"]}", nil)
		}
		paths := make([]string, 0, len(r.DocumentIDs))
		for _, id := range r.DocumentIDs {
			if d := rs.treeManager.GetDocument(id); d != nil {
				paths = append(paths, d.RelPath)
			}
		}
		if err := rs.orderPins(user, family, paths); err != nil {
			return rs.ReturnError(c, err)
		}
		return rs.getPins(c)
	}
}

// GET /feed/
func (rs *RestService) getFeed(c *echo.Context) error {
	limit := feedDefaultLimit
	if v := c.QueryParam("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > feedMaxLimit {
			return apiError(c, http.StatusBadRequest, CodeBadRequest, "limit must be a number from 1 to 200", nil)
		}
		limit = n
	}
	filter, err := rs.feedFilter(c)
	if err != nil {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, err.Error(), nil)
	}
	out, err := rs.feed(c.QueryParam("before"), limit, filter)
	if errors.Is(err, activity.ErrInvalidCursor) {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "invalid cursor", nil)
	}
	if err != nil {
		return rs.ReturnError(c, err)
	}
	return c.JSONPretty(http.StatusOK, out, jsonIndent)
}

// feedFilter reads the filters of GET /feed/: kind (comma separated or repeated), itemType,
// exists=true, author (me, others, external; comma separated or repeated) and hidden=include.
// Entries outside the feed audience of the account are left out without hidden=include.
func (rs *RestService) feedFilter(c *echo.Context) (activity.FeedFilter, error) {
	var filter activity.FeedFilter
	switch v := c.QueryParam("hidden"); v {
	case "", "exclude", "include":
		if u := UserFromContext(c); u != nil {
			rs.feedAudienceFilter(&filter, u, v == "include")
		}
	default:
		return filter, fmt.Errorf("hidden must be include or exclude")
	}
	for _, kind := range queryList(c, "kind") {
		switch kind {
		case activity.KindEdited, activity.KindCreated, activity.KindMoved, activity.KindDeleted:
			filter.Kinds = append(filter.Kinds, kind)
		default:
			return filter, fmt.Errorf("kind must be edited, created, moved or deleted")
		}
	}
	switch v := c.QueryParam("itemType"); v {
	case "", wiki.TypeDocument, wiki.TypeSection:
		filter.ItemType = v
	default:
		return filter, fmt.Errorf("itemType must be document or section")
	}
	existing := false
	switch v := c.QueryParam("exists"); v {
	case "", "false":
	case "true":
		existing = true
	default:
		return filter, fmt.Errorf("exists must be true or false")
	}
	authors := map[string]bool{}
	for _, a := range queryList(c, "author") {
		if a != "me" && a != "others" && a != "external" {
			return filter, fmt.Errorf("author must be me, others or external")
		}
		authors[a] = true
	}
	var me string
	if u := UserFromContext(c); u != nil {
		me = u.ID
	}
	var docs map[string]*wiki.Document
	var sections map[string]bool
	if existing {
		docs = rs.documentsByPath()
		sections = rs.sectionPaths()
	}
	if existing || len(authors) > 0 {
		filter.Keep = func(e activity.Entry) bool {
			if existing && !rs.feedEntryExists(e, docs, sections) {
				return false
			}
			return len(authors) == 0 || feedAuthorMatches(e.Authors, me, authors)
		}
	}
	return filter, nil
}

// queryList returns the values of a query parameter that is comma separated, repeated or both
func queryList(c *echo.Context, name string) []string {
	var out []string
	for _, v := range c.QueryParams()[name] {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// feedEntryExists reports whether the item of an entry is in the tree now. A deleted entry never
// is, and a move is checked at its new path.
func (rs *RestService) feedEntryExists(e activity.Entry, docs map[string]*wiki.Document, sections map[string]bool) bool {
	if e.Kind == activity.KindDeleted {
		return false
	}
	if e.ItemType == wiki.TypeDocument {
		return docs[e.Path] != nil
	}
	return sections[e.Path]
}

// feedAuthorMatches reports whether one of the authors of an entry is of a wanted class: "me" is
// the requesting account, "external" the pseudo users of changes on disk and by the server,
// "others" every other account
func feedAuthorMatches(authors []string, me string, wanted map[string]bool) bool {
	for _, a := range authors {
		class := "others"
		switch a {
		case collab.ActorUserDisk, collab.ActorUserServer:
			class = "external"
		case me:
			class = "me"
		}
		if wanted[class] {
			return true
		}
	}
	return false
}

// sectionPaths is the set of the paths of all sections
func (rs *RestService) sectionPaths() map[string]bool {
	out := map[string]bool{}
	for s := range rs.treeManager.Root().Walk() {
		out[s.RelPath] = true
	}
	return out
}

// feed returns the entries of the change feed before a cursor ("" for the newest)
func (rs *RestService) feed(before string, limit int, filter activity.FeedFilter) (*FeedResponse, error) {
	entries, next, err := rs.sync.Activity().Feed(before, limit, filter)
	if err != nil {
		return nil, err
	}
	docs := rs.documentsByPath()
	authors := map[string]Author{}
	out := &FeedResponse{Entries: make([]FeedEntryResponse, 0, len(entries))}
	for _, e := range entries {
		r := FeedEntryResponse{ID: strconv.FormatInt(e.ID, 10), Time: formatTime(e.Time), Kind: e.Kind, ItemType: e.ItemType,
			Path: e.Path, OldPath: e.OldPath, Authors: make([]Author, 0, len(e.Authors)), Summary: e.Summary, Hidden: e.Hidden}
		if d := docs[e.Path]; d != nil && e.ItemType == wiki.TypeDocument {
			r.DocumentID = d.ID
			r.Title = &d.Title
		}
		for _, a := range e.Authors {
			info, ok := authors[a]
			if !ok {
				info = rs.author(a)
				authors[a] = info
			}
			r.Authors = append(r.Authors, info)
		}
		out.Entries = append(out.Entries, r)
	}
	if next != "" {
		out.Next = &next
	}
	return out, nil
}

// relOf returns the path of an item relative to the docs folder, "" if it is outside
func (rs *RestService) relOf(absPath string) string {
	rel, err := filepath.Rel(rs.treeManager.RootPath(), absPath)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// itemCreated adds a created document or section to the feed
func (rs *RestService) itemCreated(c *echo.Context, itemType string, absPath string) {
	rs.itemCreatedBy(UserFromContext(c).ID, itemType, absPath)
}

// itemCreatedBy adds a new document or section of an account to the feed
func (rs *RestService) itemCreatedBy(accountID string, itemType string, absPath string) {
	if rel := rs.relOf(absPath); rel != "" {
		rs.sync.Activity().RecordItem(activity.KindCreated, itemType, rel, "", accountID)
	}
}

// itemDeletedBy adds a document or section an account deleted to the feed and removes its pins
func (rs *RestService) itemDeletedBy(accountID string, itemType string, absPath string) {
	rel := rs.relOf(absPath)
	if rel == "" || itemType == wiki.TypeResource {
		return
	}
	if itemType == wiki.TypeSection {
		rs.recordSectionDelete(rel, accountID)
	} else {
		rs.sync.Activity().RecordItem(activity.KindDeleted, itemType, rel, "", accountID)
	}
	if err := rs.sync.Activity().DeleteSeen(rel); err != nil {
		log.Printf("Unable to forget what was seen of %s: %v", rel, err)
	}
	changes, err := rs.sync.Activity().DeletePins(rel)
	if err != nil {
		log.Printf("Unable to remove the pins of %s: %v", rel, err)
	}
	rs.pinsChanged(changes)
}

// itemMoved adds a move to the feed and moves the pins
func (rs *RestService) itemMoved(m *collab.CompletedMove) {
	if m.ItemType == wiki.TypeResource {
		return
	}
	author := ""
	if m.User != nil {
		author = m.User.ID
	}
	if m.ItemType == wiki.TypeSection {
		rs.recordSectionMove(m.OldRel, m.NewRel, author)
	} else {
		rs.sync.Activity().RecordItem(activity.KindMoved, m.ItemType, m.NewRel, m.OldRel, author)
	}
	if err := rs.sync.Activity().MoveSeen(m.OldRel, m.NewRel); err != nil {
		log.Printf("Unable to move what was seen of %s: %v", m.OldRel, err)
	}
	changes, err := rs.sync.Activity().MovePins(m.OldRel, m.NewRel)
	if err != nil {
		log.Printf("Unable to move the pins of %s: %v", m.OldRel, err)
	}
	rs.pinsChanged(changes)
}

func (rs *RestService) pinsChanged(changes activity.PinChanges) {
	if !changes.Empty() {
		rs.sync.PinsChanged(changes.Family, changes.Accounts...)
	}
}

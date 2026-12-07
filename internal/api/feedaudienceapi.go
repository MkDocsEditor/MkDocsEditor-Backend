package api

import (
	"cmp"
	"log"
	"net/http"
	"slices"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/activity"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
)

const (
	// FeatureFeedAudience means sections can have a feed audience, see docs/dashboard.md
	FeatureFeedAudience = "feed-audience"
	// FeatureFeedAudienceDocuments means documents can have a feed audience of their own too
	FeatureFeedAudienceDocuments = "feed-audience-documents"
)

type (
	// FeedAudienceResponse is the feed audience of a section
	FeedAudienceResponse struct {
		SectionID  string   `json:"sectionId"`
		Path       string   `json:"path"`
		Everyone   bool     `json:"everyone"`
		AccountIDs []string `json:"accountIds"`
	}

	// DocumentFeedAudienceResponse is the feed audience of a document
	DocumentFeedAudienceResponse struct {
		DocumentID string   `json:"documentId"`
		Path       string   `json:"path"`
		Everyone   bool     `json:"everyone"`
		AccountIDs []string `json:"accountIds"`
	}

	// FeedAudiencesResponse is the answer of GET /feed/audiences/ and of the changes
	FeedAudiencesResponse struct {
		// Audiences are the sections with a setting of their own
		Audiences []FeedAudienceResponse `json:"audiences"`
		// Documents are the documents with a setting of their own
		Documents []DocumentFeedAudienceResponse `json:"documents"`
		// Accounts are those an audience can have, for editors and admins; empty for readers
		Accounts []Author `json:"accounts"`
	}

	// FeedAudienceRequest is the body of PUT /section/{id}/feed-audience/ and
	// /document/{id}/feed-audience/: everyone, or the accounts, an empty list for nobody
	FeedAudienceRequest struct {
		Everyone   bool     `json:"everyone"`
		AccountIDs []string `json:"accountIds"`
	}
)

// feedAudienceAccount reports whether an account counts in a feed audience: unknown and deleted
// accounts do not
func (rs *RestService) feedAudienceAccount(id string) bool {
	u := rs.authenticator.UserByID(id)
	return u != nil && u.Status != auth.StatusDeleted
}

// GET /feed/audiences/
func (rs *RestService) getFeedAudiences(c *echo.Context) error {
	audiences, err := rs.sync.Activity().FeedAudiences()
	if err != nil {
		return rs.ReturnError(c, err)
	}
	sections := map[string]string{}
	documents := map[string]string{}
	for s := range rs.treeManager.Root().Walk() {
		sections[s.RelPath] = s.ID
		for _, d := range s.Documents {
			documents[d.RelPath] = d.ID
		}
	}
	out := FeedAudiencesResponse{Audiences: []FeedAudienceResponse{}, Documents: []DocumentFeedAudienceResponse{}, Accounts: []Author{}}
	for _, a := range audiences {
		byPath := sections
		if a.ItemType == wiki.TypeDocument {
			byPath = documents
		}
		id, ok := byPath[a.Path]
		if !ok {
			// the item went away outside the app
			continue
		}
		accountIDs := []string{}
		for _, accountID := range a.AccountIDs {
			if rs.feedAudienceAccount(accountID) {
				accountIDs = append(accountIDs, accountID)
			}
		}
		// as the feed counts it: an empty list is nobody, but a list without anyone left is
		// everyone
		everyone := a.Everyone || (len(a.AccountIDs) > 0 && len(accountIDs) == 0)
		if a.ItemType == wiki.TypeDocument {
			out.Documents = append(out.Documents, DocumentFeedAudienceResponse{DocumentID: id, Path: a.Path, Everyone: everyone, AccountIDs: accountIDs})
		} else {
			out.Audiences = append(out.Audiences, FeedAudienceResponse{SectionID: id, Path: a.Path, Everyone: everyone, AccountIDs: accountIDs})
		}
	}
	if UserFromContext(c).CanWrite() {
		for _, u := range rs.authenticator.Users() {
			if u.Status == auth.StatusActive && !u.Kiosk {
				out.Accounts = append(out.Accounts, Author{AccountID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Color: u.Color, Avatar: u.Avatar})
			}
		}
		slices.SortFunc(out.Accounts, func(a, b Author) int {
			return cmp.Or(cmp.Compare(a.DisplayName, b.DisplayName), cmp.Compare(a.AccountID, b.AccountID))
		})
	}
	return c.JSONPretty(http.StatusOK, out, jsonIndent)
}

// changeFeedAudience answers PUT (set) and DELETE (inherit again) of /section/{id}/feed-audience/
// and /document/{id}/feed-audience/
func (rs *RestService) changeFeedAudience(itemType string, set bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if !UserFromContext(c).CanWrite() {
			return apiError(c, http.StatusForbidden, CodeForbidden, "only editors and admins may change who sees the feed of a "+itemType, nil)
		}
		// a move or delete of the item must not run between finding its path and the write
		rs.sectionTreeMu.Lock()
		defer rs.sectionTreeMu.Unlock()
		id := c.Param(urlParamID)
		rel := rs.feedAudiencePath(itemType, id)
		if rel == "" {
			return rs.ReturnNotFound(c, id)
		}
		store := rs.sync.Activity()
		var changed bool
		var err error
		if set {
			r := new(FeedAudienceRequest)
			if err = c.Bind(r); err != nil {
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "the body must be {\"everyone\": true} or {\"accountIds\": [\"…\"]}", nil)
			}
			ids := slices.DeleteFunc(slices.Clone(r.AccountIDs), func(id string) bool { return !rs.feedAudienceAccount(id) })
			switch {
			case r.Everyone && len(r.AccountIDs) > 0:
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "either everyone or accountIds", nil)
			case !r.Everyone && r.AccountIDs == nil:
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "the body must be {\"everyone\": true} or {\"accountIds\": [\"…\"]}, [] for nobody; DELETE inherits again", nil)
			case len(r.AccountIDs) > 0 && len(ids) == 0:
				// unknown accounts would otherwise turn into nobody
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "none of the accountIds is an account", nil)
			}
			changed, err = store.SetItemFeedAudience(itemType, rel, r.Everyone, ids)
		} else {
			changed, err = store.RemoveItemFeedAudience(itemType, rel)
		}
		if err != nil {
			return rs.ReturnError(c, err)
		}
		if changed {
			rs.sync.FeedAudiencesChanged()
		}
		return rs.getFeedAudiences(c)
	}
}

// feedAudiencePath returns the path of the section or document with the id, "" if there is none
func (rs *RestService) feedAudiencePath(itemType string, id string) string {
	if itemType == wiki.TypeDocument {
		if d := rs.treeManager.GetDocument(id); d != nil {
			return d.RelPath
		}
		return ""
	}
	if s := rs.treeManager.GetSection(id); s != nil {
		return s.RelPath
	}
	return ""
}

// recordItemMove records the move of a section or document in the feed and moves its feed
// audiences, in one transaction
func (rs *RestService) recordItemMove(itemType string, oldRel string, newRel string, author string) {
	moved, err := rs.sync.Activity().RecordItemMove(itemType, oldRel, newRel, author)
	if err != nil {
		log.Printf("Unable to record the move of %s in the feed: %v", oldRel, err)
	}
	if moved {
		rs.sync.FeedAudiencesChanged()
	}
}

// recordItemDelete records the deletion of a section or document in the feed and keeps its feed
// audiences for its older entries, in one transaction
func (rs *RestService) recordItemDelete(itemType string, rel string, author string) {
	had, err := rs.sync.Activity().RecordItemDelete(itemType, rel, author)
	if err != nil {
		log.Printf("Unable to record the deletion of %s in the feed: %v", rel, err)
	}
	if had {
		rs.sync.FeedAudiencesChanged()
	}
}

// feedAudienceFilter sets the audience filter of the feed for an account. Without
// authentication everyone is the same anonymous user, so nothing is hidden.
func (rs *RestService) feedAudienceFilter(filter *activity.FeedFilter, viewer *auth.User, includeHidden bool) {
	if viewer.ID == auth.AnonymousID {
		return
	}
	filter.Viewer = viewer.ID
	filter.IncludeHidden = includeHidden
	filter.AccountCounts = rs.feedAudienceAccount
}

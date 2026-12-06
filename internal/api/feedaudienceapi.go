package api

import (
	"cmp"
	"log"
	"net/http"
	"slices"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/activity"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/labstack/echo/v5"
)

// FeatureFeedAudience means sections can have a feed audience, see docs/dashboard.md
const FeatureFeedAudience = "feed-audience"

type (
	// FeedAudienceResponse is the feed audience of a section
	FeedAudienceResponse struct {
		SectionID  string   `json:"sectionId"`
		Path       string   `json:"path"`
		Everyone   bool     `json:"everyone"`
		AccountIDs []string `json:"accountIds"`
	}

	// FeedAudiencesResponse is the answer of GET /feed/audiences/ and of the changes
	FeedAudiencesResponse struct {
		// Audiences are the sections with a setting of their own
		Audiences []FeedAudienceResponse `json:"audiences"`
		// Accounts are those an audience can have, for editors and admins; empty for readers
		Accounts []Author `json:"accounts"`
	}

	// FeedAudienceRequest is the body of PUT /section/{id}/feed-audience/: everyone, or at
	// least one account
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
	for s := range rs.treeManager.Root().Walk() {
		sections[s.RelPath] = s.ID
	}
	out := FeedAudiencesResponse{Audiences: []FeedAudienceResponse{}, Accounts: []Author{}}
	for _, a := range audiences {
		id, ok := sections[a.Path]
		if !ok {
			// the section went away outside the app
			continue
		}
		r := FeedAudienceResponse{SectionID: id, Path: a.Path, Everyone: a.Everyone, AccountIDs: []string{}}
		for _, accountID := range a.AccountIDs {
			if rs.feedAudienceAccount(accountID) {
				r.AccountIDs = append(r.AccountIDs, accountID)
			}
		}
		// as the feed counts it: without anyone left it is everyone
		r.Everyone = r.Everyone || len(r.AccountIDs) == 0
		out.Audiences = append(out.Audiences, r)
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
func (rs *RestService) changeFeedAudience(set bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if !UserFromContext(c).CanWrite() {
			return apiError(c, http.StatusForbidden, CodeForbidden, "only editors and admins may change who sees the feed of a section", nil)
		}
		// a move or delete of the section must not run between finding its path and the write
		rs.sectionTreeMu.Lock()
		defer rs.sectionTreeMu.Unlock()
		id := c.Param(urlParamID)
		section := rs.treeManager.GetSection(id)
		if section == nil {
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
			case !r.Everyone && len(ids) == 0:
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "accountIds needs at least one account; everyone: true opens the section up, DELETE inherits again", nil)
			}
			changed, err = store.SetFeedAudience(section.RelPath, r.Everyone, ids)
		} else {
			changed, err = store.RemoveFeedAudience(section.RelPath)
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

// recordSectionMove records the move of a section in the feed and moves its feed audiences, in
// one transaction
func (rs *RestService) recordSectionMove(oldRel string, newRel string, author string) {
	moved, err := rs.sync.Activity().RecordSectionMove(oldRel, newRel, author)
	if err != nil {
		log.Printf("Unable to record the move of %s in the feed: %v", oldRel, err)
	}
	if moved {
		rs.sync.FeedAudiencesChanged()
	}
}

// recordSectionDelete records the deletion of a section in the feed and keeps its feed audiences
// for its older entries, in one transaction
func (rs *RestService) recordSectionDelete(rel string, author string) {
	had, err := rs.sync.Activity().RecordSectionDelete(rel, author)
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

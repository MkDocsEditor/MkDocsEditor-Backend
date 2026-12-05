package api

import (
	"net/http"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/activity"
	"github.com/labstack/echo/v5"
)

const (
	// FeatureSearchHistory means the server keeps the search history of each account, see
	// docs/search-history.md
	FeatureSearchHistory = "search-history"

	// searchHistoryMaxChanges is the most uses and the most deletions one sync may carry
	searchHistoryMaxChanges = 500
)

type (
	// SearchHistoryEntry is a search term and when it was last used
	SearchHistoryEntry struct {
		Term   string `json:"term"`
		UsedAt string `json:"usedAt"`
	}

	// SearchHistoryDeletion is a search term a device removed from the history, and when
	SearchHistoryDeletion struct {
		Term      string `json:"term"`
		DeletedAt string `json:"deletedAt"`
	}

	// SearchHistorySyncRequest is the body of POST /search-history/sync/: the changes a device
	// made since its last sync
	SearchHistorySyncRequest struct {
		Entries []SearchHistoryEntry    `json:"entries"`
		Deleted []SearchHistoryDeletion `json:"deleted"`
		// ClearedAt is when the device cleared the whole history, empty for no clear
		ClearedAt string `json:"clearedAt"`
	}

	// SearchHistoryResponse is the search history of an account, the last used term first
	SearchHistoryResponse struct {
		Entries []SearchHistoryEntry `json:"entries"`
	}
)

// parseClientTime reads a time a device sent, RFC 3339. It is required: a time the server
// filled in would change with every resend of the same change.
func parseClientTime(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, value)
	return t, err == nil
}

// searchHistoryOf answers the search history of an account
func (rs *RestService) searchHistoryOf(c *echo.Context, accountID string) error {
	terms, err := rs.sync.Activity().SearchHistory(accountID)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	resp := SearchHistoryResponse{Entries: make([]SearchHistoryEntry, 0, len(terms))}
	for _, t := range terms {
		resp.Entries = append(resp.Entries, SearchHistoryEntry{Term: t.Term, UsedAt: formatTime(t.At)})
	}
	return c.JSONPretty(http.StatusOK, resp, jsonIndent)
}

// getSearchHistory answers GET /search-history/
func (rs *RestService) getSearchHistory(c *echo.Context) error {
	return rs.searchHistoryOf(c, UserFromContext(c).ID)
}

// syncSearchHistory answers POST /search-history/sync/: it merges the changes of a device and
// answers the whole history
func (rs *RestService) syncSearchHistory(c *echo.Context) error {
	r := new(SearchHistorySyncRequest)
	if err := c.Bind(r); err != nil {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "the body must be {\"entries\": [{\"term\": \"…\", \"usedAt\": \"…\"}], \"deleted\": [{\"term\": \"…\", \"deletedAt\": \"…\"}], \"clearedAt\": \"…\"}", nil)
	}
	if len(r.Entries) > searchHistoryMaxChanges || len(r.Deleted) > searchHistoryMaxChanges {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "at most 500 entries and 500 deletions per sync", nil)
	}
	var changes activity.SearchHistoryChanges
	badTime := func() error {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "usedAt and deletedAt are required, times are RFC 3339, for example 2026-12-05T14:08:55Z", nil)
	}
	for _, e := range r.Entries {
		at, ok := parseClientTime(e.UsedAt)
		if !ok {
			return badTime()
		}
		changes.Used = append(changes.Used, activity.SearchTerm{Term: e.Term, At: at})
	}
	for _, d := range r.Deleted {
		at, ok := parseClientTime(d.DeletedAt)
		if !ok {
			return badTime()
		}
		changes.Deleted = append(changes.Deleted, activity.SearchTerm{Term: d.Term, At: at})
	}
	if r.ClearedAt != "" {
		at, ok := parseClientTime(r.ClearedAt)
		if !ok {
			return badTime()
		}
		changes.ClearedAt = at
	}

	accountID := UserFromContext(c).ID
	changed, err := rs.sync.Activity().MergeSearchHistory(accountID, changes)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	if changed {
		rs.sync.SearchHistoryChanged(accountID)
	}
	return rs.searchHistoryOf(c, accountID)
}

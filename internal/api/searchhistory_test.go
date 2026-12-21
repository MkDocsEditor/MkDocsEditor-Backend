package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
)

func (e *syncEnv) syncSearchHistory(user string, body string, wantStatus int) string {
	e.t.Helper()
	rec := e.doBody(http.MethodPost, "/search-history/sync/", user, body)
	if rec.Code != wantStatus {
		e.t.Fatalf("sync as %s: %d %s", user, rec.Code, rec.Body.String())
	}
	if wantStatus != http.StatusOK {
		return ""
	}
	return searchTermsOf(e.t, rec.bytes())
}

func searchTermsOf(t *testing.T, body []byte) string {
	t.Helper()
	var resp SearchHistoryResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	var terms []string
	for _, entry := range resp.Entries {
		if _, err := time.Parse(time.RFC3339Nano, entry.UsedAt); err != nil {
			t.Fatalf("usedAt %q: %v", entry.UsedAt, err)
		}
		terms = append(terms, entry.Term)
	}
	return strings.Join(terms, ",")
}

func TestSearchHistorySync(t *testing.T) {
	e := newSyncEnv(t)
	carolEvents := dialEvents(t, e, "carol", false)
	bobEvents := dialEvents(t, e, "bob", false)
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }

	// readers have a search history too
	got := e.syncSearchHistory("carol", `{"entries": [{"term": "monitor's back", "usedAt": "`+ago(time.Hour)+`"}, {"term": "ugreen", "usedAt": "`+ago(30*time.Minute)+`"}, {"term": "fresh", "usedAt": "`+ago(time.Second)+`"}]}`, http.StatusOK)
	if got != "fresh,ugreen,monitor's back" {
		t.Fatalf("history of carol = %q", got)
	}
	eventually(t, "search-history-changed for carol", func() bool {
		return carolEvents.count(collab.MsgSearchHistoryChanged) == 1
	})

	// an offline device sends its changes later: a deletion and an older use of a deleted term
	// computed once: RFC 3339 has seconds, so a second call could give a newer time
	vesaUsedAt := ago(2 * time.Hour)
	got = e.syncSearchHistory("carol", `{"deleted": [{"term": "UGREEN", "deletedAt": "`+ago(time.Minute)+`"}],
		"entries": [{"term": "ugreen", "usedAt": "`+ago(time.Hour)+`"}, {"term": "vesa", "usedAt": "`+vesaUsedAt+`"}]}`, http.StatusOK)
	if got != "fresh,monitor's back,vesa" {
		t.Fatalf("after the offline device = %q", got)
	}
	// the same again changes nothing and sends no event
	e.syncSearchHistory("carol", `{"entries": [{"term": "vesa", "usedAt": "`+vesaUsedAt+`"}]}`, http.StatusOK)

	rec := e.do(http.MethodGet, "/search-history/", "carol")
	if rec.Code != http.StatusOK || searchTermsOf(t, rec.bytes()) != "fresh,monitor's back,vesa" {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	// the history belongs to the account
	if rec := e.do(http.MethodGet, "/search-history/", "bob"); searchTermsOf(t, rec.bytes()) != "" {
		t.Errorf("bob sees %s", rec.Body.String())
	}

	// clearing
	if got = e.syncSearchHistory("carol", `{"clearedAt": "`+ago(-time.Minute)+`"}`, http.StatusOK); got != "" {
		t.Fatalf("after the clear = %q", got)
	}
	eventually(t, "search-history-changed after the clear", func() bool {
		return carolEvents.count(collab.MsgSearchHistoryChanged) == 3
	})
	if n := bobEvents.count(collab.MsgSearchHistoryChanged); n != 0 {
		t.Errorf("bob got %d events of carol's history", n)
	}

	// read tokens may sync, like they set what an account saw
	token := e.appToken("carol", "reader", auth.ScopeRead)
	if r := e.doToken(http.MethodPost, "/search-history/sync/", token, map[string]any{"entries": []map[string]string{{"term": "token", "usedAt": ago(0)}}}); r.Code != http.StatusOK {
		t.Fatalf("read token: %d %s", r.Code, r.Body.String())
	}

	e.syncSearchHistory("carol", `{"entries": [{"term": "x", "usedAt": "yesterday"}]}`, http.StatusBadRequest)
	// the time is required: one filled in by the server would change with every resend
	e.syncSearchHistory("carol", `{"entries": [{"term": "x"}]}`, http.StatusBadRequest)
	e.syncSearchHistory("carol", `{"deleted": [{"term": "x", "deletedAt": ""}]}`, http.StatusBadRequest)
	e.syncSearchHistory("carol", `not json`, http.StatusBadRequest)
}

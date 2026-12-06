package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// feedAudiences sends a request to the feed audience endpoints and reads the answer
func (e *syncEnv) feedAudiences(method string, path string, user string, body string, wantStatus int) *FeedAudiencesResponse {
	e.t.Helper()
	rec := e.doBody(method, path, user, body)
	if rec.Code != wantStatus {
		e.t.Fatalf("%s %s as %s: %d %s", method, path, user, rec.Code, rec.Body.String())
	}
	if wantStatus != http.StatusOK {
		if wantStatus == http.StatusForbidden && !strings.Contains(rec.Body.String(), `"`+CodeForbidden+`"`) {
			e.t.Errorf("403 without the code forbidden: %s", rec.Body.String())
		}
		return nil
	}
	var out FeedAudiencesResponse
	if err := json.Unmarshal(rec.bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return &out
}

// feedPaths lists the kind and path of the feed entries, oldest first, hidden ones with a "~"
func (e *syncEnv) feedPaths(user string, query string) string {
	e.t.Helper()
	entries := e.feed(user, query).Entries
	var out []string
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		s := entry.Kind + " " + entry.Path
		if entry.Hidden {
			s = "~" + s
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func (e *syncEnv) mustCreate(kind string, parent string, name string) {
	e.t.Helper()
	if rec := e.doBody(http.MethodPost, "/"+kind+"/", "bob", `{"parent":"`+parent+`","name":"`+name+`"}`); rec.Code != http.StatusOK {
		e.t.Fatalf("create %s %s: %d %s", kind, name, rec.Code, rec.Body.String())
	}
}

func TestFeedAudience(t *testing.T) {
	e := newSyncEnv(t)
	bob := e.authn.UserByUsername("bob").ID
	carolEvents := dialEvents(t, e, "carol", false)

	e.mustCreate("section", "root", "private")
	private := e.docID("private")
	e.mustCreate("document", private, "todo")
	e.mustCreate("section", private, "shared")
	e.mustCreate("document", e.docID("private/shared"), "list")

	// readers may not set it, and get no accounts to pick from
	e.feedAudiences(http.MethodPut, "/section/"+private+"/feed-audience/", "carol", `{"accountIds":["`+bob+`"]}`, http.StatusForbidden)
	if got := e.feedAudiences(http.MethodGet, "/feed/audiences/", "carol", "", http.StatusOK); len(got.Audiences) != 0 || got.Accounts == nil || len(got.Accounts) != 0 {
		t.Errorf("carol: %+v", got)
	}
	for _, body := range []string{`{}`, `{"accountIds":[]}`, `{"accountIds":["nobody"]}`, `{"everyone":true,"accountIds":["` + bob + `"]}`, `x`} {
		e.feedAudiences(http.MethodPut, "/section/"+private+"/feed-audience/", "bob", body, http.StatusBadRequest)
	}
	e.feedAudiences(http.MethodPut, "/section/nope/feed-audience/", "bob", `{"everyone":true}`, http.StatusNotFound)
	// an audience whose accounts are all deleted is answered as everyone
	alice := e.authn.UserByUsername("alice").ID
	e.feedAudiences(http.MethodPut, "/section/"+e.docID("private/shared")+"/feed-audience/", "bob", `{"accountIds":["`+alice+`"]}`, http.StatusOK)
	if _, err := e.ss.Activity().SetFeedAudience("private/shared", false, []string{"gone"}); err != nil {
		t.Fatal(err)
	}
	if got := e.feedAudiences(http.MethodGet, "/feed/audiences/", "carol", "", http.StatusOK); len(got.Audiences) != 1 ||
		!got.Audiences[0].Everyone || len(got.Audiences[0].AccountIDs) != 0 {
		t.Errorf("normalized: %+v", got.Audiences)
	}
	e.feedAudiences(http.MethodDelete, "/section/"+e.docID("private/shared")+"/feed-audience/", "bob", "", http.StatusOK)
	// a token with the scope read may not set it, even of an editor
	if r := e.doToken(http.MethodPut, "/section/"+private+"/feed-audience/", e.appToken("bob", "reader", auth.ScopeRead),
		map[string]any{"everyone": true}); r.Code != http.StatusForbidden {
		t.Errorf("read token: %d %s", r.Code, r.Body.String())
	}

	// an editor hides the section from everyone but himself; unknown ids are dropped
	got := e.feedAudiences(http.MethodPut, "/section/"+private+"/feed-audience/", "bob", `{"accountIds":["`+bob+`","nobody"]}`, http.StatusOK)
	if len(got.Audiences) != 1 || got.Audiences[0].SectionID != private || got.Audiences[0].Path != "private" || got.Audiences[0].Everyone ||
		strings.Join(got.Audiences[0].AccountIDs, ",") != bob || len(got.Accounts) != 3 {
		t.Fatalf("after the PUT: %+v", got)
	}
	// and opens a subsection up again
	e.feedAudiences(http.MethodPut, "/section/"+e.docID("private/shared")+"/feed-audience/", "bob", `{"everyone":true}`, http.StatusOK)
	eventually(t, "feed-audiences-changed", func() bool { return carolEvents.count(collab.MsgFeedAudiencesChanged) == 4 })

	all := "created private, created private/todo.md, created private/shared, created private/shared/list.md"
	if got := e.feedPaths("bob", ""); got != all {
		t.Errorf("bob sees %s", got)
	}
	if got := e.feedPaths("carol", ""); got != "created private/shared, created private/shared/list.md" {
		t.Errorf("carol sees %s", got)
	}
	if got := e.feedPaths("carol", "?hidden=include"); got != "~created private, ~created private/todo.md, created private/shared, created private/shared/list.md" {
		t.Errorf("carol with hidden=include sees %s", got)
	}
	// the filter applies before the page is cut
	if page := e.feed("carol", "?limit=1"); len(page.Entries) != 1 || page.Entries[0].Path != "private/shared/list.md" || page.Next == nil {
		t.Errorf("carol's first page: %+v", page)
	} else if rest := e.feed("carol", "?limit=5&before="+*page.Next); len(rest.Entries) != 1 || rest.Entries[0].Path != "private/shared" || rest.Next != nil {
		t.Errorf("carol's second page: %+v", rest)
	}
	if rec := e.do(http.MethodGet, "/feed/?hidden=x", "carol"); rec.Code != http.StatusBadRequest {
		t.Errorf("hidden=x: %d", rec.Code)
	}

	// the section is renamed: the setting follows, the older entries stay hidden
	e.postMove("bob", collab.MoveRequest{Type: wiki.TypeSection, ID: private, Name: "mine"})
	mine := e.docID("mine")
	if got := e.feedAudiences(http.MethodGet, "/feed/audiences/", "carol", "", http.StatusOK); len(got.Audiences) != 2 ||
		got.Audiences[0].Path != "mine" || got.Audiences[0].SectionID != mine || got.Audiences[1].Path != "mine/shared" {
		t.Fatalf("after the move: %+v", got.Audiences)
	}
	if got := e.feedPaths("carol", ""); got != "created private/shared, created private/shared/list.md" {
		t.Errorf("carol after the move: %s", got)
	}
	// a page moved out is public now, a page moved in shows its move
	e.postMove("bob", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("mine/todo.md"), Parent: wiki.RootSectionID})
	e.postMove("bob", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("index.md"), Parent: mine})
	e.ss.Activity().Wait()
	if got := e.feedPaths("carol", ""); got != "created private/todo.md, created private/shared, created private/shared/list.md, moved todo.md, moved mine/index.md" {
		t.Errorf("carol after the page moves: %s", got)
	}

	// DELETE: the subsection inherits again
	e.feedAudiences(http.MethodDelete, "/section/"+e.docID("mine/shared")+"/feed-audience/", "bob", "", http.StatusOK)
	if got := e.feedPaths("carol", ""); got != "created private/todo.md, moved todo.md, moved mine/index.md" {
		t.Errorf("carol after the DELETE: %s", got)
	}

	// the section is deleted: its history stays hidden, a new section at its path is not
	if rec := e.do(http.MethodDelete, "/section/"+mine+"/?force=true", "bob"); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	e.mustCreate("section", "root", "mine")
	if got := e.feedAudiences(http.MethodGet, "/feed/audiences/", "bob", "", http.StatusOK); len(got.Audiences) != 0 {
		t.Errorf("audiences after the delete: %+v", got.Audiences)
	}
	eventually(t, "the deletion in the feed", func() bool {
		return strings.HasSuffix(e.feedPaths("bob", ""), "deleted mine, created mine")
	})
	if got := e.feedPaths("carol", ""); got != "created private/todo.md, moved todo.md, moved mine/index.md, created mine" {
		t.Errorf("carol after the delete: %s", got)
	}

	// MCP: the agent of carol sees her feed
	s := e.mcpSession(e.appToken("carol", "claude", auth.ScopeRead))
	if out, failed := callTool(t, s, "recent_changes", map[string]any{}); failed || strings.Contains(out, "mine/shared") || strings.Contains(out, "hidden folder") {
		t.Errorf("recent_changes = %s", out)
	}
	if out, failed := callTool(t, s, "recent_changes", map[string]any{"includeHidden": true}); failed ||
		!strings.Contains(out, "created section private/shared by bob (hidden folder)") || !strings.Contains(out, "deleted section mine by bob (hidden folder)") {
		t.Errorf("recent_changes with includeHidden = %s", out)
	}
}

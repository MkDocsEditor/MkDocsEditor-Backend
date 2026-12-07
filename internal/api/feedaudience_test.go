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
	for _, body := range []string{`{}`, `{"accountIds":["nobody"]}`, `{"everyone":true,"accountIds":["` + bob + `"]}`, `x`} {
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
	if out, failed := callTool(t, s, "recent_changes", map[string]any{}); failed || strings.Contains(out, "mine/shared") || strings.Contains(out, "hidden from feed") {
		t.Errorf("recent_changes = %s", out)
	}
	if out, failed := callTool(t, s, "recent_changes", map[string]any{"includeHidden": true}); failed ||
		!strings.Contains(out, "created section private/shared by bob (hidden from feed)") || !strings.Contains(out, "deleted section mine by bob (hidden from feed)") {
		t.Errorf("recent_changes with includeHidden = %s", out)
	}
}

func TestFeedAudienceDocuments(t *testing.T) {
	e := newSyncEnv(t)
	bob := e.authn.UserByUsername("bob").ID
	carolEvents := dialEvents(t, e, "carol", false)

	e.mustCreate("section", "root", "team")
	team := e.docID("team")
	e.mustCreate("document", team, "plan")
	e.mustCreate("document", team, "notes")
	e.mustCreate("document", "root", "open")
	e.mustCreate("section", "root", "box")
	e.mustCreate("document", e.docID("box"), "item")
	plan := e.docID("team/plan.md")

	// the rules of the section endpoints
	e.feedAudiences(http.MethodPut, "/document/"+plan+"/feed-audience/", "carol", `{"everyone":true}`, http.StatusForbidden)
	e.feedAudiences(http.MethodPut, "/document/"+plan+"/feed-audience/", "bob", `{"accountIds":["nobody"]}`, http.StatusBadRequest)
	e.feedAudiences(http.MethodPut, "/document/nope/feed-audience/", "bob", `{"everyone":true}`, http.StatusNotFound)
	// a section id is no document id
	e.feedAudiences(http.MethodPut, "/document/"+team+"/feed-audience/", "bob", `{"everyone":true}`, http.StatusNotFound)

	// a page's own setting wins over its section's, both ways
	e.feedAudiences(http.MethodPut, "/section/"+team+"/feed-audience/", "bob", `{"accountIds":["`+bob+`"]}`, http.StatusOK)
	e.feedAudiences(http.MethodPut, "/document/"+plan+"/feed-audience/", "bob", `{"everyone":true}`, http.StatusOK)
	e.feedAudiences(http.MethodPut, "/document/"+e.docID("open.md")+"/feed-audience/", "bob", `{"accountIds":["`+bob+`"]}`, http.StatusOK)
	got := e.feedAudiences(http.MethodPut, "/document/"+e.docID("box/item.md")+"/feed-audience/", "bob", `{"accountIds":["`+bob+`","nobody"]}`, http.StatusOK)
	if len(got.Audiences) != 1 || got.Audiences[0].Path != "team" || len(got.Documents) != 3 ||
		got.Documents[0].Path != "box/item.md" || got.Documents[0].DocumentID != e.docID("box/item.md") || strings.Join(got.Documents[0].AccountIDs, ",") != bob ||
		got.Documents[1].Path != "open.md" || got.Documents[2].Path != "team/plan.md" || !got.Documents[2].Everyone {
		t.Fatalf("after the PUTs: %+v", got)
	}
	eventually(t, "feed-audiences-changed", func() bool { return carolEvents.count(collab.MsgFeedAudiencesChanged) == 4 })
	if got := e.feedPaths("carol", "?hidden=include"); got != "~created team, created team/plan.md, ~created team/notes.md, ~created open.md, created box, ~created box/item.md" {
		t.Errorf("carol sees %s", got)
	}

	// DELETE: the page inherits its section's setting again
	e.feedAudiences(http.MethodDelete, "/document/"+plan+"/feed-audience/", "bob", "", http.StatusOK)
	if got := e.feedPaths("carol", ""); got != "created box" {
		t.Errorf("carol after the DELETE: %s", got)
	}

	// a rename of the page and a move of its section carry the setting
	e.postMove("bob", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("open.md"), Name: "secret"})
	e.postMove("bob", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("box"), Name: "crate"})
	got = e.feedAudiences(http.MethodGet, "/feed/audiences/", "carol", "", http.StatusOK)
	if len(got.Documents) != 2 || got.Documents[0].Path != "crate/item.md" || got.Documents[0].DocumentID != e.docID("crate/item.md") ||
		got.Documents[1].Path != "secret.md" || got.Documents[1].DocumentID != e.docID("secret.md") {
		t.Fatalf("after the moves: %+v", got.Documents)
	}
	if got := e.feedPaths("carol", ""); got != "created box, moved crate" {
		t.Errorf("carol after the moves: %s", got)
	}

	// deleting the page ends its setting: a new page at its path starts as everyone
	if rec := e.do(http.MethodDelete, "/document/"+e.docID("crate/item.md")+"/", "bob"); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	e.mustCreate("document", e.docID("crate"), "item")
	if got := e.feedAudiences(http.MethodGet, "/feed/audiences/", "bob", "", http.StatusOK); len(got.Documents) != 1 || got.Documents[0].Path != "secret.md" {
		t.Errorf("documents after the delete: %+v", got.Documents)
	}
	eventually(t, "the deletion in the feed", func() bool {
		return strings.HasSuffix(e.feedPaths("bob", ""), "deleted crate/item.md, created crate/item.md")
	})
	if got := e.feedPaths("carol", ""); got != "created box, moved crate, created crate/item.md" {
		t.Errorf("carol after the delete: %s", got)
	}

	// nobody: an empty list hides the entries from every account, also the one who set it. The
	// deleted page keeps the setting it had then.
	e.feedAudiences(http.MethodPut, "/document/"+e.docID("team/notes.md")+"/feed-audience/", "bob", `{"accountIds":[]}`, http.StatusOK)
	got = e.feedAudiences(http.MethodPut, "/section/"+e.docID("crate")+"/feed-audience/", "bob", `{"accountIds":[]}`, http.StatusOK)
	if len(got.Audiences) != 2 || got.Audiences[0].Path != "crate" || got.Audiences[0].Everyone || got.Audiences[0].AccountIDs == nil || len(got.Audiences[0].AccountIDs) != 0 ||
		len(got.Documents) != 2 || got.Documents[1].Path != "team/notes.md" || got.Documents[1].Everyone || len(got.Documents[1].AccountIDs) != 0 {
		t.Fatalf("nobody: %+v", got)
	}
	if got := e.feedPaths("bob", ""); strings.Contains(got, "notes") || strings.Contains(got, "moved crate") || strings.Contains(got, "created crate") ||
		!strings.Contains(got, "created team/plan.md") {
		t.Errorf("bob with nobody: %s", got)
	}
	if got := e.feedPaths("bob", "?hidden=include"); !strings.Contains(got, "~created team/notes.md") || !strings.HasSuffix(got, "~moved crate, deleted crate/item.md, ~created crate/item.md") {
		t.Errorf("bob with nobody and hidden=include: %s", got)
	}

	// a page whose accounts are all deleted reads as everyone, and its entries show
	if _, err := e.ss.Activity().SetItemFeedAudience(wiki.TypeDocument, "team/plan.md", false, []string{"gone"}); err != nil {
		t.Fatal(err)
	}
	got = e.feedAudiences(http.MethodGet, "/feed/audiences/", "carol", "", http.StatusOK)
	if len(got.Documents) != 3 || got.Documents[2].Path != "team/plan.md" || !got.Documents[2].Everyone || len(got.Documents[2].AccountIDs) != 0 {
		t.Errorf("all accounts gone: %+v", got.Documents)
	}
	if got := e.feedPaths("carol", ""); !strings.Contains(got, "created team/plan.md") {
		t.Errorf("carol with the accounts gone: %s", got)
	}
	// everyone with an empty list is everyone
	got = e.feedAudiences(http.MethodPut, "/document/"+e.docID("team/notes.md")+"/feed-audience/", "bob", `{"everyone":true,"accountIds":[]}`, http.StatusOK)
	if got.Documents[1].Path != "team/notes.md" || !got.Documents[1].Everyone {
		t.Errorf("everyone with []: %+v", got.Documents)
	}
}

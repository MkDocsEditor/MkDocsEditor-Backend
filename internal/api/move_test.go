package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
)

// moveRequest posts a move and decodes the answer
func (e *restTestEnv) move(req collab.MoveRequest, wantStatus int) (*collab.MoveResult, map[string]any) {
	e.t.Helper()
	rec := e.doJSON(http.MethodPost, "/move/", req)
	if rec.Code != wantStatus {
		e.t.Fatalf("move %+v: %d %s", req, rec.Code, rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		var errBody map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &errBody)
		return nil, errBody
	}
	var result collab.MoveResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		e.t.Fatal(err)
	}
	return &result, nil
}

func (e *restTestEnv) read(rel string) string {
	e.t.Helper()
	data, err := os.ReadFile(filepath.Join(e.tm.RootPath(), filepath.FromSlash(rel)))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

func TestMoveSection(t *testing.T) {
	e := newRestTestEnv(t, withReferenceWiki(t))
	rec := e.doJSON(http.MethodPost, "/section/", NewItemRequest{Parent: wiki.RootSectionID, Name: "Handbuch"})
	expectStatus(t, rec, http.StatusOK)
	handbuch := decode[wiki.Section](t, rec)
	guide := wikitest.FindSection(e.tm.Root(), "guide")
	oldSetupID := e.docID("guide/setup.md")
	configBefore, _ := os.ReadFile(filepath.Join(e.project, "mkdocs.yml"))

	// the preview changes nothing
	preview, _ := e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: handbuch.ID, DryRun: true}, http.StatusOK)
	if !preview.DryRun || preview.Item != nil || preview.OldPath != "guide" || preview.NewPath != "Handbuch/guide" || preview.NewID != e.docID("Handbuch/guide") {
		t.Errorf("preview: %+v", preview)
	}
	if len(preview.Moved) != 3 || preview.Moved[0].OldPath != "guide" || preview.Moved[1].NewPath != "Handbuch/guide/image.png" ||
		preview.Moved[2].OldID != oldSetupID || preview.Moved[2].NewID != e.docID("Handbuch/guide/setup.md") {
		t.Errorf("moved: %+v", preview.Moved)
	}
	if len(preview.Documents) != 2 {
		t.Fatalf("documents: %+v", preview.Documents)
	}
	setup, index := preview.Documents[0], preview.Documents[1]
	if setup.Path != "guide/setup.md" || setup.NewPath != "Handbuch/guide/setup.md" || len(setup.Edits) != 2 ||
		setup.Edits[0] != (references.LineEdit{Line: 3, Before: "Zurück zur [Startseite](../index.md).", After: "Zurück zur [Startseite](../../index.md)."}) ||
		setup.Edits[1].After != "<img src=\"../../img/Strand%20(2).png\" alt=\"Strand\">" {
		t.Errorf("setup: %+v", setup)
	}
	if index.Path != "index.md" || len(index.Edits) != 1 || index.Edits[0].After != "- [Einrichtung](Handbuch/guide/setup.md#install)" {
		t.Errorf("index: %+v", index)
	}
	if len(preview.Config) != 1 || preview.Config[0].After != "    - Einrichtung: Handbuch/guide/setup.md" {
		t.Errorf("config: %+v", preview.Config)
	}
	if _, err := os.Stat(filepath.Join(e.tm.RootPath(), "guide")); err != nil {
		t.Error("the preview moved the section")
	}
	if configAfter, _ := os.ReadFile(filepath.Join(e.project, "mkdocs.yml")); string(configAfter) != string(configBefore) {
		t.Error("the preview changed mkdocs.yml")
	}

	result, _ := e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: handbuch.ID}, http.StatusOK)
	if result.DryRun || result.Item == nil || len(result.Documents) != 2 || len(result.Config) != 1 {
		t.Fatalf("result: %+v", result)
	}
	if got := e.read("index.md"); !strings.Contains(got, "- [Einrichtung](Handbuch/guide/setup.md#install)\n") {
		t.Errorf("index.md: %s", got)
	}
	got := e.read("Handbuch/guide/setup.md")
	if !strings.Contains(got, "[Startseite](../../index.md)") || !strings.Contains(got, "![Bild](image.png)") ||
		!strings.Contains(got, "[raus](../../x.md)") {
		t.Errorf("setup.md: %s", got)
	}
	if cfg, _ := os.ReadFile(filepath.Join(e.project, "mkdocs.yml")); !strings.Contains(string(cfg), "    - Einrichtung: Handbuch/guide/setup.md\n") {
		t.Errorf("mkdocs.yml: %s", cfg)
	}
	if e.tm.GetDocument(e.docID("Handbuch/guide/setup.md")) == nil || e.tm.GetSection(guide.ID) != nil {
		t.Error("tree not updated")
	}
	// the index sees the new links: nothing is broken that was not broken before
	var broken BrokenReferences
	e.getJSON("/references/broken/", &broken)
	if len(broken.Broken) != 2 {
		t.Errorf("broken after the move: %+v", broken.Broken)
	}

	// old ids redirect
	rec = e.do(http.MethodGet, "/document/"+oldSetupID+"/", nil, "")
	expectStatus(t, rec, http.StatusNotFound)
	notFound := decode[ErrorResult](t, rec)
	if moved, _ := notFound.Details["movedTo"].(map[string]any); moved["path"] != "Handbuch/guide/setup.md" {
		t.Errorf("404 details: %+v", notFound.Details)
	}
	var movedResp MovedResponse
	e.getJSON("/moved/"+oldSetupID+"/", &movedResp)
	if movedResp.OldID != oldSetupID || movedResp.Type != wiki.TypeDocument || movedResp.Item.ID != e.docID("Handbuch/guide/setup.md") || movedResp.MovedAt.IsZero() {
		t.Errorf("moved: %+v", movedResp)
	}
	expectStatus(t, e.do(http.MethodGet, "/moved/"+e.docID("index.md")+"/", nil, ""), http.StatusNotFound)
	expectStatus(t, e.do(http.MethodGet, "/moved/unknown/", nil, ""), http.StatusNotFound)

	// a second move of the section: the old id follows the chain
	e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: result.NewID, Parent: wiki.RootSectionID, Name: "Anleitung"}, http.StatusOK)
	e.getJSON("/moved/"+oldSetupID+"/", &movedResp)
	if movedResp.Item.Path != "Anleitung/setup.md" {
		t.Errorf("after the second move: %+v", movedResp.Item)
	}
	if got := e.read("Anleitung/setup.md"); !strings.Contains(got, "[Startseite](../index.md)") {
		t.Errorf("setup.md after the second move: %s", got)
	}
}

func TestMovedList(t *testing.T) {
	e := newRestTestEnv(t, withReferenceWiki(t), withTestUsers(t))
	guide := wikitest.FindSection(e.tm.Root(), "guide")
	oldSetupID := e.docID("guide/setup.md")
	indexID := e.docID("index.md")

	e.user, e.pass = "anna", "pw-anna"
	e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: wiki.RootSectionID, Name: "Anleitung"}, http.StatusOK)
	newSetupID := e.docID("Anleitung/setup.md")

	// readers may look up too; current, unknown and repeated ids are left out or answered once
	e.user, e.pass = "kid", "pw-kid"
	var list MovedListResponse
	e.getJSON("/moved/?id="+oldSetupID+"&id="+indexID+"&id=unknown&id="+guide.ID+"&id="+oldSetupID, &list)
	if len(list.Moved) != 2 {
		t.Fatalf("moved: %+v", list.Moved)
	}
	document, section := list.Moved[0], list.Moved[1]
	if document.OldID != oldSetupID || document.Type != wiki.TypeDocument || document.Item.ID != newSetupID || document.MovedAt.IsZero() {
		t.Errorf("document: %+v", document)
	}
	if section.OldID != guide.ID || section.Type != wiki.TypeSection {
		t.Errorf("section: %+v", section)
	}

	// the same answer as the lookup of one id
	var single MovedResponse
	e.getJSON("/moved/"+oldSetupID+"/", &single)
	if single.Item.ID != document.Item.ID || !single.MovedAt.Equal(document.MovedAt) {
		t.Errorf("single: %+v, list: %+v", single, document)
	}

	// nothing moved, or no ids: an empty list, not null
	for _, path := range []string{"/moved/?id=" + indexID, "/moved/"} {
		rec := e.do(http.MethodGet, path, nil, "")
		expectStatus(t, rec, http.StatusOK)
		if !strings.Contains(rec.Body.String(), `"moved": []`) {
			t.Errorf("%s: %s", path, rec.Body.String())
		}
	}

	// the limit
	full := "/moved/?id=x" + strings.Repeat("&id=x", maxMovedLookupIDs-1)
	expectStatus(t, e.do(http.MethodGet, full, nil, ""), http.StatusOK)
	rec := e.do(http.MethodGet, full+"&id=x", nil, "")
	expectStatus(t, rec, http.StatusBadRequest)
	tooMany := decode[ErrorResult](t, rec)
	if tooMany.Code != CodeBadRequest || tooMany.Details["reason"] != "too-many-ids" || tooMany.Details["maxIds"] != float64(maxMovedLookupIDs) {
		t.Errorf("too many: %+v", tooMany)
	}

	// not without an account
	e.user, e.pass = "", ""
	expectStatus(t, e.do(http.MethodGet, "/moved/?id="+oldSetupID, nil, ""), http.StatusUnauthorized)
}

func TestMoveValidation(t *testing.T) {
	e := newRestTestEnv(t, withReferenceWiki(t))
	root := e.tm.Root()
	guide := wikitest.FindSection(root, "guide")
	rezepte := wikitest.FindSection(root, "rezepte")
	sub := decode[wiki.Section](t, e.doJSON(http.MethodPost, "/section/", NewItemRequest{Parent: guide.ID, Name: "sub"}))
	logo := wikitest.FindResource(root, "logo.png")

	reason := func(body map[string]any) any {
		details, _ := body["details"].(map[string]any)
		return details["reason"]
	}
	for _, tt := range []struct {
		name   string
		req    collab.MoveRequest
		status int
		reason string
	}{
		{"root", collab.MoveRequest{Type: wiki.TypeSection, ID: wiki.RootSectionID, Parent: guide.ID}, http.StatusBadRequest, collab.MoveReasonRoot},
		{"into itself", collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: guide.ID}, http.StatusBadRequest, collab.MoveReasonIntoItself},
		{"into a subsection", collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: sub.ID}, http.StatusBadRequest, collab.MoveReasonIntoItself},
		{"no change", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("index.md"), Parent: wiki.RootSectionID}, http.StatusBadRequest, collab.MoveReasonNoChange},
		{"invalid name", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("index.md"), Name: "../x"}, http.StatusBadRequest, collab.MoveReasonInvalidName},
		{"hidden name", collab.MoveRequest{Type: wiki.TypeResource, ID: logo.ID, Name: ".logo.png"}, http.StatusBadRequest, collab.MoveReasonInvalidName},
		{"blacklisted", collab.MoveRequest{Type: wiki.TypeSection, ID: sub.ID, Parent: wiki.RootSectionID, Name: "blacklisted"}, http.StatusBadRequest, collab.MoveReasonBlacklisted},
		{"extra_css", collab.MoveRequest{Type: wiki.TypeResource, ID: logo.ID, Parent: e.tm.GenerateID(filepath.Join(e.tm.RootPath(), "stylesheets")), Name: "extra.css"}, http.StatusBadRequest, collab.MoveReasonBlacklisted},
		{"invalid type", collab.MoveRequest{Type: "folder", ID: guide.ID}, http.StatusBadRequest, collab.MoveReasonInvalidType},
		{"exists", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("rezepte/index.md"), Parent: wiki.RootSectionID}, http.StatusConflict, collab.MoveReasonExists},
		{"unknown item", collab.MoveRequest{Type: wiki.TypeDocument, ID: "nope", Parent: wiki.RootSectionID}, http.StatusNotFound, ""},
		{"unknown parent", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("index.md"), Parent: "nope"}, http.StatusNotFound, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, body := e.move(tt.req, tt.status)
			if tt.reason != "" && reason(body) != tt.reason {
				t.Errorf("reason %v, want %s", reason(body), tt.reason)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(rezepte.Path, "index.md")); err != nil {
		t.Error("a rejected move changed something")
	}

	// readers may not move, not even as a preview
	r := newRestTestEnv(t, withReferenceWiki(t), withTestUsers(t))
	r.user, r.pass = "kid", "pw-kid"
	expectStatus(t, r.doJSON(http.MethodPost, "/move/", collab.MoveRequest{Type: wiki.TypeDocument, ID: r.docID("index.md"), Name: "x", DryRun: true}), http.StatusForbidden)
	r.user, r.pass = "anna", "pw-anna"
	expectStatus(t, r.doJSON(http.MethodPost, "/move/", collab.MoveRequest{Type: wiki.TypeDocument, ID: r.docID("index.md"), Name: "x", DryRun: true}), http.StatusOK)
}

func TestRenameRewritesReferences(t *testing.T) {
	e := newRestTestEnv(t, withReferenceWiki(t))
	logo := wikitest.FindResource(e.tm.Root(), "logo.png")
	rec := e.doJSON(http.MethodPut, "/resource/"+logo.ID+"/", RenameRequest{Name: "Logo groß.png"})
	expectStatus(t, rec, http.StatusOK)
	if r := decode[wiki.Resource](t, rec); r.Name != "Logo groß.png" || r.RelPath != "img/Logo groß.png" {
		t.Errorf("renamed: %+v", r)
	}
	if got := e.read("index.md"); !strings.Contains(got, "![Logo](img/Logo%20groß.png)") {
		t.Errorf("index.md: %s", got)
	}
	if got := e.read("rezepte/Käsekuchen.md"); !strings.Contains(got, "[bild]: ../img/Logo%20groß.png\n") {
		t.Errorf("Käsekuchen.md: %s", got)
	}

	// renaming a document to its own name answers the document, as before
	id := e.docID("rezepte/Käsekuchen.md")
	expectStatus(t, e.doJSON(http.MethodPut, "/document/"+id+"/", RenameRequest{Name: "Käsekuchen"}), http.StatusOK)

	// updateReferences: false only moves
	off := false
	e.move(collab.MoveRequest{Type: wiki.TypeDocument, ID: id, Name: "Torte", UpdateReferences: &off}, http.StatusOK)
	if got := e.read("rezepte/index.md"); !strings.Contains(got, "[Käsekuchen](Käsekuchen.md)") {
		t.Errorf("rezepte/index.md: %s", got)
	}

	// audit log
	events, _, err := e.rs.authenticator.AuditLog(auth.AuditQuery{Type: auth.AuditItemRenamed})
	if err != nil || len(events) != 2 || events[1].Details["oldPath"] != "img/logo.png" || events[1].Details["documents"] != float64(2) {
		t.Errorf("audit: %v %+v", err, events)
	}
}

func TestBrokenReferenceMovedTo(t *testing.T) {
	e := newRestTestEnv(t, withReferenceWiki(t))
	e.move(collab.MoveRequest{Type: wiki.TypeResource, ID: wikitest.FindResource(e.tm.Root(), "logo.png").ID, Name: "Logo.png"}, http.StatusOK)
	// a link to the old path that arrives on disk (git pull) is reported with the item now
	if err := os.WriteFile(filepath.Join(e.tm.RootPath(), "reference", "api.md"), []byte("# API\n![alt](../img/logo.png)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	var broken BrokenReferences
	e.getJSON("/references/broken/", &broken)
	var found *BrokenReference
	for _, b := range broken.Broken {
		if b.Source.Path == "reference/api.md" {
			found = b
		}
	}
	if found == nil || found.MovedTo == nil || found.MovedTo.Path != "img/Logo.png" || found.SuggestedDestination != "../img/Logo.png" {
		t.Fatalf("broken: %+v", found)
	}
}

// The path history answers the newest move away from a path, and nothing once the item of that
// move is back at the path
func TestPathHistoryMovedFrom(t *testing.T) {
	e := newRestTestEnv(t)
	if _, ok := e.rs.sync.MovedFrom("guide"); ok {
		t.Fatal("nothing moved yet")
	}
	guide := wikitest.FindSection(e.tm.Root(), "guide")
	e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: guide.ID, Parent: wiki.RootSectionID, Name: "a"}, http.StatusOK)
	if item, ok := e.rs.sync.MovedFrom("guide"); !ok || item.Path != "a" || item.Type != wiki.TypeSection {
		t.Fatalf("after the first move: %+v %v", item, ok)
	}
	if item, ok := e.rs.sync.MovedFrom("guide/setup.md"); !ok || item.Path != "a/setup.md" {
		t.Errorf("a document below the moved folder: %+v %v", item, ok)
	}

	// a new folder at the old path moves away too: the newest move wins
	second := decode[wiki.Section](t, e.doJSON(http.MethodPost, "/section/", NewItemRequest{Parent: wiki.RootSectionID, Name: "guide"}))
	e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: second.ID, Parent: wiki.RootSectionID, Name: "b"}, http.StatusOK)
	item, ok := e.rs.sync.MovedFrom("guide")
	if !ok || item.Path != "b" {
		t.Fatalf("after the second move: %+v %v", item, ok)
	}

	// that folder comes back to the old path
	e.move(collab.MoveRequest{Type: wiki.TypeSection, ID: item.ID, Parent: wiki.RootSectionID, Name: "guide"}, http.StatusOK)
	if item, ok := e.rs.sync.MovedFrom("guide"); ok {
		t.Errorf("the item is back at its old path, got %+v", item)
	}
}

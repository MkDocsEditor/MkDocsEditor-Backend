package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
)

type (
	// MovedResponse is the answer of GET /moved/{id}/
	MovedResponse struct {
		OldID   string              `json:"oldId"`
		Type    string              `json:"type"`
		Item    *references.ItemRef `json:"item"`
		MovedAt time.Time           `json:"movedAt"`
	}

	// MovedListResponse is the answer of GET /moved/?id=…&id=…
	MovedListResponse struct {
		Moved []*MovedResponse `json:"moved"`
	}
)

// maxMovedLookupIDs is the limit of ids in one GET /moved/ request. At 20 digits per id the
// request line stays below the 8 KiB that common reverse proxies allow.
const maxMovedLookupIDs = 200

// POST /move/
func (rs *RestService) postMove(c *echo.Context) error {
	req := new(collab.MoveRequest)
	if err := c.Bind(req); err != nil {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "invalid JSON", nil)
	}
	result, err := rs.performMove(c, req)
	if err != nil {
		return rs.moveFailed(c, req.ID, err)
	}
	return c.JSONPretty(http.StatusOK, result, jsonIndent)
}

// moveFailed answers a failed move
func (rs *RestService) moveFailed(c *echo.Context, id string, err error) error {
	var me *collab.MoveError
	switch {
	case errors.As(err, &me):
		switch me.Kind {
		case collab.MoveNotFound:
			return rs.ReturnNotFound(c, id)
		case collab.MoveConflict:
			return apiError(c, http.StatusConflict, CodeConflict, me.Message, me.Details)
		}
		return apiError(c, http.StatusBadRequest, CodeBadRequest, me.Message, me.Details)
	case errors.Is(err, wiki.ErrNotFound):
		return rs.ReturnNotFound(c, id)
	}
	log.Printf("Move of %s failed: %v", id, err)
	return apiError(c, http.StatusInternalServerError, CodeInternal, "the move failed and was undone", nil)
}

// renameViaMove renames an item in place with reference rewriting and answers the renamed
// item, like the rename endpoints always did
func (rs *RestService) renameViaMove(c *echo.Context, itemType string, name string) error {
	id := c.Param(urlParamID)
	lookup := references.NewTreeLookup(rs.treeManager.Root())
	item := lookup.Item(id)
	if item == nil || item.Type != itemType {
		return rs.ReturnNotFound(c, id)
	}
	currentName := path.Base(item.Path)
	if itemType == wiki.TypeDocument {
		currentName = strings.TrimSuffix(currentName, wiki.MarkdownFileExtension)
	}
	if name == currentName {
		return rs.describeItem(itemType)(c)
	}
	result, err := rs.performMove(c, &collab.MoveRequest{Type: itemType, ID: id, Name: name})
	if err != nil {
		return rs.moveFailed(c, id, err)
	}
	return c.JSONPretty(http.StatusOK, result.Item, jsonIndent)
}

// performMove runs a move and, unless it is a dry run, commits and audits it
func (rs *RestService) performMove(c *echo.Context, req *collab.MoveRequest) (*collab.MoveResult, error) {
	return rs.performMoveAs(UserFromContext(c), requestInfo(c), req)
}

// performMoveAs runs a move of a user and, unless it is a dry run, commits and audits it
func (rs *RestService) performMoveAs(user *auth.User, info auth.RequestInfo, req *collab.MoveRequest) (*collab.MoveResult, error) {
	if req.DryRun {
		result, _, err := rs.sync.Move(req, user)
		return result, err
	}
	results, err := rs.performMovesAs(user, info, []*collab.MoveRequest{req})
	if len(results) == 0 {
		return nil, err
	}
	return results[0], err
}

// performMovesAs runs several moves one after the other and commits them together: a commit
// costs far more than a move (several git processes and fsyncs, seconds on a network disk),
// and one commit per move made a batch of 12 files take a minute. When a move fails, the ones
// before it stay, are committed, and the error is returned with their results.
func (rs *RestService) performMovesAs(user *auth.User, info auth.RequestInfo, reqs []*collab.MoveRequest) ([]*collab.MoveResult, error) {
	rs.sectionTreeMu.Lock()
	defer rs.sectionTreeMu.Unlock()
	var results []*collab.MoveResult
	var completed []*collab.CompletedMove
	configChanged := false
	var moveErr error
	start := time.Now()
	for _, req := range reqs {
		result, c, err := rs.sync.Move(req, user)
		if err != nil {
			moveErr = err
			break
		}
		if c == nil {
			continue
		}
		results = append(results, result)
		completed = append(completed, c)
		configChanged = configChanged || len(result.Config) > 0
	}
	if len(completed) > 0 {
		moved := time.Now()
		commit := rs.commitMoves(completed, configChanged)
		committed := time.Now()
		for i, m := range completed {
			results[i].Commit = commit
			rs.auditMove(info, m, results[i])
			rs.itemMoved(m)
		}
		// where the time of a move goes: the engine, the git commit, or the audit log and feed
		log.Printf("Moved %d items in %s: move %s, commit %s, audit and feed %s", len(completed),
			time.Since(start).Round(time.Millisecond), moved.Sub(start).Round(time.Millisecond),
			committed.Sub(moved).Round(time.Millisecond), time.Since(committed).Round(time.Millisecond))
	}
	return results, moveErr
}

// commitMoves commits moves with the rewritten documents and mkdocs.yml. One move gets a
// message of its own, several share one that lists them.
func (rs *RestService) commitMoves(moves []*collab.CompletedMove, configChanged bool) string {
	if len(moves) == 1 {
		return rs.commitMove(moves[0], configChanged)
	}
	if rs.git == nil {
		return ""
	}
	seen := map[string]bool{}
	var paths, changed, lines []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, m := range moves {
		add(m.OldRel)
		add(m.NewRel)
		lines = append(lines, m.OldRel+" -> "+m.NewRel)
		for _, p := range m.ChangedPaths {
			if !seen[p] {
				changed = append(changed, p)
			}
			add(p)
		}
	}
	sort.Strings(changed)
	if configChanged {
		if rel, err := filepath.Rel(rs.treeManager.RootPath(), rs.treeManager.ConfigFile()); err == nil {
			add(filepath.ToSlash(rel))
			changed = append(changed, filepath.Base(rel))
		}
	}
	body := strings.Join(lines, "\n")
	if len(changed) > 0 {
		body += fmt.Sprintf("\n\nUpdate references in %d documents:\n- %s", len(changed), strings.Join(changed, "\n- "))
	}
	subject := fmt.Sprintf("Move %d items", len(moves))
	if moves[0].ItemType == wiki.TypeResource {
		subject = fmt.Sprintf("Move %d files to %s", len(moves), path.Dir(moves[0].NewRel))
	}
	return rs.git.CommitTreeChangeWithBody(moves[0].User, subject, body, paths...)
}

// commitMove commits the move with the rewritten documents and mkdocs.yml
func (rs *RestService) commitMove(m *collab.CompletedMove, configChanged bool) string {
	if rs.git == nil {
		return ""
	}
	verb := "Move"
	if m.Rename {
		verb = "Rename"
	}
	paths := []string{m.OldRel, m.NewRel}
	var listed []string
	for _, p := range m.ChangedPaths {
		paths = append(paths, p)
		listed = append(listed, p)
	}
	sort.Strings(listed)
	if configChanged {
		if rel, err := filepath.Rel(rs.treeManager.RootPath(), rs.treeManager.ConfigFile()); err == nil {
			paths = append(paths, filepath.ToSlash(rel))
			listed = append(listed, filepath.Base(rel))
		}
	}
	body := ""
	if len(listed) > 0 {
		noun := "documents"
		if len(m.ChangedPaths) == 1 {
			noun = "document"
		}
		body = fmt.Sprintf("Update references in %d %s:\n- %s", len(m.ChangedPaths), noun, strings.Join(listed, "\n- "))
	}
	return rs.git.CommitTreeChangeWithBody(m.User, fmt.Sprintf("%s %s to %s", verb, m.OldRel, m.NewRel), body, paths...)
}

// auditMove writes the audit log entry of a move
func (rs *RestService) auditMove(info auth.RequestInfo, m *collab.CompletedMove, result *collab.MoveResult) {
	eventType := auth.AuditItemMoved
	if m.Rename {
		eventType = auth.AuditItemRenamed
	}
	actorID := ""
	if m.User != nil {
		actorID = m.User.ID
	}
	rs.authenticator.Audit(auth.AuditEvent{Type: eventType, ActorID: actorID, IP: info.IP, UserAgent: info.UserAgent,
		Details: map[string]any{
			"type":      m.ItemType,
			"oldPath":   m.OldRel,
			"newPath":   m.NewRel,
			"items":     len(result.Moved),
			"documents": len(result.Documents),
		}})
}

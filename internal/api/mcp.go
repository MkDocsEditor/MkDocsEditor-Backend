package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The MCP server at /mcp: tools for LLM agents, thin wrappers over the content API. It speaks
// the streamable HTTP transport without sessions and authenticates like every other route,
// usually with an app token. See docs/mcp.md.

// EndpointPathMCP is the path of the MCP server, below APIPrefix
const EndpointPathMCP = "/mcp/"

const mcpInstructions = `A family wiki of markdown pages (MkDocs). Find pages with search or list_tree,
read_document before changing a page, then change it with edit_document (preferred) or
write_document. People may edit the same page at the same time: changes merge, so keep edits small.
changes_since shows what people changed since you last read a page; read_history lists its commits.
read_resource shows the images and other files pages link to; download_resource gets a file unchanged.
list_tree with files lists them; upload_resource adds or replaces one. link_to gives the right relative link.
To show a person a page, give them its url from the results (url, or the page url of list_tree);
add ?line=12 to open it at that line. Links inside pages stay relative (link_to).`

// mcpCaller is who calls a tool: the user and the app token of the HTTP request
type mcpCaller struct {
	user  *auth.User
	token *auth.AppToken
	info  auth.RequestInfo
	// baseURL is the backend URL, for the upload URLs
	baseURL string
}

type mcpCallerKey struct{}

// agent returns who changes content with a tool call
func (c *mcpCaller) agent() collab.Agent {
	agent := collab.Agent{AccountID: c.user.ID}
	if c.token != nil {
		agent.TokenID, agent.TokenName = c.token.ID, c.token.Name
	}
	return agent
}

// rateKey is the key of the content write limit: per app token, else per account
func (c *mcpCaller) rateKey() string {
	if c.token != nil {
		return "token:" + c.token.ID
	}
	return contentWriteRateKeyPrefix + c.user.ID
}

// newMCPHandler returns the echo handler of the MCP server. The SDK handler gets a server per
// request with the tools the caller may use.
func (rs *RestService) newMCPHandler() echo.HandlerFunc {
	schemas := mcp.NewSchemaCache()
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		caller, _ := r.Context().Value(mcpCallerKey{}).(*mcpCaller)
		if caller == nil {
			return nil
		}
		return rs.newMCPServer(caller, schemas)
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// every request is authenticated, and behind the reverse proxy requests come from
		// localhost with the public host name
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxContentRequestBytes,
	})
	return func(c *echo.Context) error {
		caller := &mcpCaller{user: UserFromContext(c), token: AppTokenFromContext(c), info: requestInfo(c), baseURL: rs.backendURL(c)}
		req := c.Request()
		handler.ServeHTTP(c.Response(), req.WithContext(context.WithValue(req.Context(), mcpCallerKey{}, caller)))
		return nil
	}
}

// newMCPServer creates the MCP server of a caller: the read tools, and the write tools if the
// caller may change content (role editor or admin, app token with the scope write)
func (rs *RestService) newMCPServer(caller *mcpCaller, schemas *mcp.SchemaCache) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "mkdocseditor", Title: "MkDocsEditor wiki"},
		&mcp.ServerOptions{Instructions: mcpInstructions, SchemaCache: schemas})
	tools := &mcpTools{rs: rs, caller: caller}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(server, &mcp.Tool{Name: "search", Annotations: readOnly, Description: "Full text search over all pages. " +
		"Every word must match (case-insensitive) in the text, title or path. Returns paths, titles and matching lines."}, tools.search)
	mcp.AddTool(server, &mcp.Tool{Name: "list_tree", Annotations: readOnly, Description: "List the pages (path and title), " +
		"optionally only those below a section path. With files, also the sections and the files that are no pages " +
		"(images, scripts, PDFs) with size and type. With meta, also the tags, status and description of each page; " +
		"with tag, only the pages with that tag."}, tools.listTree)
	mcp.AddTool(server, &mcp.Tool{Name: "read_wiki_config", Annotations: readOnly, Description: "Read the settings of " +
		"mkdocs.yml that decide how pages render: site name, theme and its features, plugins and markdown extensions " +
		"(like admonition or pymdownx.tabbed). Check it before you use syntax an extension provides."}, tools.readWikiConfig)
	mcp.AddTool(server, &mcp.Tool{Name: "read_document", Annotations: readOnly, Description: "Read a page: its markdown and its revision. " +
		"Read before you change a page. Next time, changes_since shows what people changed since. The header lists who " +
		"has the page open and where they are."}, tools.readDocument)
	mcp.AddTool(server, &mcp.Tool{Name: "read_presence", Annotations: readOnly, Description: readPresenceDescription}, tools.readPresence)
	mcp.AddTool(server, &mcp.Tool{Name: "wait_for_change", Annotations: readOnly, Description: waitForChangeDescription}, tools.waitForChange)
	mcp.AddTool(server, &mcp.Tool{Name: "get_backlinks", Annotations: readOnly, Description: "List the pages that link to a page."}, tools.getBacklinks)
	mcp.AddTool(server, &mcp.Tool{Name: "read_resource", Annotations: readOnly, Description: "Read a file of the wiki that " +
		"is no page, like an image a page links to: images come back as images, text files as text. Give its path " +
		"relative to the wiki root, or the link destination with the page as document. For images it also says " +
		"what the original file holds beyond the scaled picture."}, tools.readResource)
	mcp.AddTool(server, &mcp.Tool{Name: "download_resource", Annotations: readOnly, Description: "Get a file of the wiki " +
		"unchanged, as an embedded resource your client saves to a file: for the full resolution of an image, data " +
		"embedded in it (like the raw values of a thermal camera), or files read_resource cannot show."}, tools.downloadResource)
	mcp.AddTool(server, &mcp.Tool{Name: "changes_since", Annotations: readOnly, Description: "What people changed on a page since you " +
		"last read or wrote it (or since a revision), as a diff with who changed it."}, tools.changesSince)
	if rs.git != nil {
		mcp.AddTool(server, &mcp.Tool{Name: "read_history", Annotations: readOnly, Description: "List the commits of a page, newest " +
			"first: who, when, agents, lines changed and headings."}, tools.readHistory)
		mcp.AddTool(server, &mcp.Tool{Name: "read_revision", Annotations: readOnly, Description: "Read a page as it was at a commit " +
			"from read_history."}, tools.readRevision)
	}
	tools.registerTreeTools(server, readOnly, caller.user.CanWrite())
	tools.registerPinTools(server, readOnly, caller.user.CanWrite())
	notDestructive := false
	mcp.AddTool(server, &mcp.Tool{Name: "point_at", Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
		Description: "Show the people who have a page open where you are: moves your cursor and selection (select, a " +
			"text that occurs once) or your cursor and view (heading, the text of a heading), or removes them (clear). " +
			"Changes no text. People who follow you are taken there. Only works while someone has the page open."}, tools.pointAt)
	if !caller.user.CanWrite() {
		return server
	}
	mcp.AddTool(server, &mcp.Tool{Name: "edit_document", Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
		Description: "Change a page by replacing text. Each old must match the page exactly once, including whitespace; " +
			"add surrounding lines to make it unique. Edits apply in order, all or none. Pass the revision from read_document " +
			"as baseRevision. Prefer this over write_document. " + mcpLiveHint}, tools.editDocument)
	mcp.AddTool(server, &mcp.Tool{Name: "write_document", Description: "Replace the whole markdown of a page. baseRevision " +
		"(from read_document) is required; changes others made since are kept. Use edit_document for partial changes. " +
		mcpLiveHint}, tools.writeDocument)
	mcp.AddTool(server, &mcp.Tool{Name: "create_document", Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
		Description: "Create a page in a section (a folder path, empty for the top level), optionally with content. " +
			"A new page starts with front matter that has its title (the name); content without its own front matter follows it. " +
			"The answer has its url, to link the page for a person."}, tools.createDocument)
	mcp.AddTool(server, &mcp.Tool{Name: "move_document", Description: "Move or rename a page. Links to it in other pages are " +
		"updated. Give the target section path, the new name (without .md), or both."}, tools.moveDocument)
	if rs.git != nil && caller.token != nil {
		mcp.AddTool(server, &mcp.Tool{Name: "revert_change", Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
			Description: "Undo a commit you made with this app token (from read_history); later edits stay. " +
				"Commits of others cannot be reverted."}, tools.revertChange)
	}
	return server
}

// mcpTools are the tool handlers of one caller
type mcpTools struct {
	rs     *RestService
	caller *mcpCaller
}

type (
	mcpDocumentRef struct {
		Document string `json:"document" jsonschema:"page path relative to the wiki root, like guide/setup.md, or the page id"`
	}

	mcpSearchInput struct {
		Query string `json:"query" jsonschema:"words to search for"`
		Limit int    `json:"limit,omitempty" jsonschema:"maximum number of results, 1 to 100, default 20"`
	}

	mcpListInput struct {
		Section string `json:"section,omitempty" jsonschema:"only pages below this section path, like guide"`
		Files   bool   `json:"files,omitempty" jsonschema:"also list the sections and the files that are no pages"`
		Meta    bool   `json:"meta,omitempty" jsonschema:"also the front matter of each page: tags, status and description"`
		Tag     string `json:"tag,omitempty" jsonschema:"only pages with this tag of their front matter"`
	}

	mcpEditInput struct {
		Document     string            `json:"document" jsonschema:"page path relative to the wiki root, like guide/setup.md, or the page id"`
		Edits        []collab.TextEdit `json:"edits" jsonschema:"replacements: old must occur exactly once, new replaces it"`
		BaseRevision string            `json:"baseRevision,omitempty" jsonschema:"revision from read_document the edits refer to"`
		Live         bool              `json:"live,omitempty" jsonschema:"show the inserted text as typed to the people who have the page open (see viewers)"`
	}

	mcpWriteInput struct {
		Document     string `json:"document" jsonschema:"page path relative to the wiki root, like guide/setup.md, or the page id"`
		Content      string `json:"content" jsonschema:"the complete new markdown"`
		BaseRevision string `json:"baseRevision" jsonschema:"revision from read_document the content is based on"`
		Live         bool   `json:"live,omitempty" jsonschema:"show the inserted text as typed to the people who have the page open (see viewers)"`
	}

	mcpCreateInput struct {
		Section string `json:"section" jsonschema:"section path for the page, empty for the top level"`
		Name    string `json:"name" jsonschema:"file name of the page without .md"`
		Content string `json:"content,omitempty" jsonschema:"markdown of the new page"`
	}

	mcpMoveInput struct {
		Document string `json:"document" jsonschema:"page path relative to the wiki root, like guide/setup.md, or the page id"`
		Section  string `json:"section,omitempty" jsonschema:"target section path, empty to stay in the section; / for the top level"`
		Name     string `json:"name,omitempty" jsonschema:"new file name without .md, empty to keep the name"`
	}

	mcpRevision struct {
		Path     string `json:"path"`
		URL      string `json:"url,omitempty"`
		Revision string `json:"revision"`
		// Viewers are the people who have the page open, see docs/mcp.md section 4
		Viewers []string `json:"viewers"`
	}

	mcpCreated struct {
		ID       string `json:"id"`
		Path     string `json:"path"`
		URL      string `json:"url,omitempty"`
		Revision string `json:"revision"`
	}

	mcpMoved struct {
		OldPath string `json:"oldPath"`
		NewPath string `json:"newPath"`
		ID      string `json:"id"`
		URL     string `json:"url,omitempty"`
		// UpdatedDocuments is the number of pages whose links were updated
		UpdatedDocuments int `json:"updatedDocuments"`
	}

	mcpMovedMany struct {
		Moved []mcpMoved `json:"moved"`
		// UpdatedDocuments is the number of different pages whose links were updated
		UpdatedDocuments int `json:"updatedDocuments"`
	}

	mcpBacklink struct {
		Path string `json:"path"`
		URL  string `json:"url,omitempty"`
		Line int    `json:"line"`
		Link string `json:"link"`
	}

	mcpBacklinks struct {
		Backlinks []mcpBacklink `json:"backlinks"`
	}
)

// document finds a page by path (with or without .md, with or without a leading slash) or id
func (t *mcpTools) document(ref string) (*wiki.Document, error) {
	ref = strings.TrimSpace(ref)
	tm := t.rs.treeManager
	if d := tm.GetDocument(ref); d != nil {
		return d, nil
	}
	rel := strings.Trim(ref, "/")
	if !strings.HasSuffix(rel, wiki.MarkdownFileExtension) {
		rel += wiki.MarkdownFileExtension
	}
	if rel != wiki.MarkdownFileExtension && path.Clean(rel) == rel {
		if d := tm.GetDocument(tm.IDOfRelPath(rel)); d != nil {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no page %q: use search or list_tree to find the path", ref)
}

// section finds a section by path ("" and "/" are the top level) or id
func (t *mcpTools) section(ref string) (*wiki.Section, error) {
	tm := t.rs.treeManager
	ref = strings.TrimSpace(ref)
	if s := tm.GetSection(ref); s != nil && ref != "" {
		return s, nil
	}
	rel := strings.Trim(ref, "/")
	if rel == "" || path.Clean(rel) == rel {
		if s := tm.GetSection(tm.IDOfRelPath(rel)); s != nil {
			return s, nil
		}
	}
	return nil, fmt.Errorf("no section %q: use list_tree to see the sections", ref)
}

// allowWrite applies the rate limit of content changes
func (t *mcpTools) allowWrite() error {
	if err := t.rs.authenticator.AllowContentWrite(t.caller.rateKey(), t.caller.info.IP); err != nil {
		var rl *auth.RateLimitError
		if errors.As(err, &rl) {
			return fmt.Errorf("too many changes, retry in %d seconds", rl.Seconds())
		}
		return err
	}
	return nil
}

// contentToolError turns an error of a content change into a message for the agent
func contentToolError(err error) error {
	switch {
	case errors.Is(err, collab.ErrUnknownRevision):
		return errors.New("the page does not know this revision any more: read_document again and redo the change")
	case errors.Is(err, collab.ErrInvalidRevision):
		return errors.New("invalid baseRevision: pass the revision read_document returned")
	}
	return err
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

func (t *mcpTools) search(_ context.Context, _ *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, *SearchResponse, error) {
	q := strings.TrimSpace(in.Query)
	if q == "" || len([]rune(q)) > maxSearchQueryRunes {
		return nil, nil, errors.New("query must have 1 to 200 characters")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	out := t.rs.search(q, min(limit, maxSearchLimit))
	for _, r := range out.Results {
		r.URL = t.webURL("document", r.ID)
	}
	return nil, out, nil
}

func (t *mcpTools) listTree(_ context.Context, _ *mcp.CallToolRequest, in mcpListInput) (*mcp.CallToolResult, any, error) {
	root := t.rs.treeManager.Root()
	if strings.Trim(in.Section, "/") != "" {
		s, err := t.section(in.Section)
		if err != nil {
			return nil, nil, err
		}
		root = s
	}
	// with a web client, the id of each item and the pattern of its url: a url in each line
	// would make the list a lot longer
	withURL := t.rs.authenticator.ClientURL() != ""
	id := func(id string) string {
		if withURL {
			return "\t" + id
		}
		return ""
	}
	var lines, sections, files []string
	for s := range root.Walk() {
		if s != root || s.RelPath != "" {
			sections = append(sections, s.RelPath+"/"+id(s.ID))
		}
		for _, d := range s.Documents {
			if in.Tag != "" && !slices.Contains(d.Meta.Tags, in.Tag) {
				continue
			}
			line := d.RelPath + id(d.ID) + "\t" + d.Title
			if in.Meta {
				line += "\t" + formatPageMeta(d.Meta)
			}
			lines = append(lines, line)
		}
		for _, r := range s.Resources {
			files = append(files, fmt.Sprintf("%s%s\t%s\t%s", r.RelPath, id(r.ID), formatBytes(int(r.Filesize)), r.MimeType))
		}
	}
	sort.Strings(lines)
	out := "no pages"
	if len(lines) > 0 {
		header := "path\ttitle"
		if withURL {
			header = "page url: " + urlPattern(t.rs.authenticator.ClientURL(), "document") + "\npath\tid\ttitle"
		}
		if in.Meta {
			header += "\tmeta"
		}
		out = header + "\n" + strings.Join(lines, "\n")
	}
	if in.Files {
		sort.Strings(sections)
		sort.Strings(files)
		out += "\n\nsections:"
		if withURL {
			out += " (path, id; url " + urlPattern(t.rs.authenticator.ClientURL(), "section") + ")"
		}
		out += "\n" + strings.Join(sections, "\n")
		if len(sections) == 0 {
			out += "none"
		}
		if withURL {
			out += "\n\nfiles (path, id, size, type; url " + urlPattern(t.rs.authenticator.ClientURL(), "resource") + "):\n"
		} else {
			out += "\n\nfiles (path, size, type):\n"
		}
		out += strings.Join(files, "\n")
		if len(files) == 0 {
			out += "none"
		}
	}
	return text(out), nil, nil
}

func (t *mcpTools) readDocument(_ context.Context, _ *mcp.CallToolRequest, in mcpDocumentRef) (*mcp.CallToolResult, any, error) {
	d, err := t.document(in.Document)
	if err != nil {
		return nil, nil, err
	}
	// with viewers, the text their positions refer to, so that both are of one revision
	content, revision, positions, open, err := t.viewerPositions(d)
	if err != nil {
		return nil, nil, err
	}
	if !open {
		if content, revision, err = t.rs.sync.ReadContent(d); err != nil {
			return nil, nil, err
		}
	}
	t.markSeen(d, revision, &content)
	var block strings.Builder
	for _, v := range positions {
		block.WriteString(formatViewerLine(v) + "\n")
	}
	return text(fmt.Sprintf("path: %s\n%stitle: %s\nrevision: %s\nviewers: %s\n%s---\n%s", d.RelPath, urlLine(t.documentURL(d)),
		d.Title, revision, formatViewers(t.viewers(d)), block.String(), content)), nil, nil
}

func (t *mcpTools) getBacklinks(_ context.Context, _ *mcp.CallToolRequest, in mcpDocumentRef) (*mcp.CallToolResult, *mcpBacklinks, error) {
	d, err := t.document(in.Document)
	if err != nil {
		return nil, nil, err
	}
	out := &mcpBacklinks{Backlinks: []mcpBacklink{}}
	for _, b := range t.rs.documentBacklinks(d).Backlinks {
		out.Backlinks = append(out.Backlinks, mcpBacklink{Path: b.Source.Path, URL: t.webURL("document", b.Source.ID), Line: b.Line, Link: b.Destination})
	}
	return nil, out, nil
}

func (t *mcpTools) editDocument(_ context.Context, _ *mcp.CallToolRequest, in mcpEditInput) (*mcp.CallToolResult, *mcpRevision, error) {
	d, err := t.document(in.Document)
	if err != nil {
		return nil, nil, err
	}
	if len(in.Edits) == 0 || len(in.Edits) > maxEditsPerRequest {
		return nil, nil, errors.New("edits must have 1 to 100 entries")
	}
	if err = t.checkLive(in.Live); err != nil {
		return nil, nil, err
	}
	if err = t.allowWrite(); err != nil {
		return nil, nil, err
	}
	_, before, _ := t.rs.sync.ReadContent(d)
	revision, err := t.rs.sync.ApplyEdits(d, in.Edits, in.BaseRevision, t.caller.agent(), collab.EditOptions{Live: in.Live})
	if err != nil {
		return nil, nil, contentToolError(err)
	}
	t.advanceSeen(d, before, revision)
	return nil, &mcpRevision{Path: d.RelPath, URL: t.documentURL(d), Revision: revision, Viewers: t.viewers(d)}, nil
}

func (t *mcpTools) writeDocument(_ context.Context, _ *mcp.CallToolRequest, in mcpWriteInput) (*mcp.CallToolResult, *mcpRevision, error) {
	d, err := t.document(in.Document)
	if err != nil {
		return nil, nil, err
	}
	if in.BaseRevision == "" {
		return nil, nil, errors.New("baseRevision is required: read_document first")
	}
	if err = t.checkLive(in.Live); err != nil {
		return nil, nil, err
	}
	if err = t.allowWrite(); err != nil {
		return nil, nil, err
	}
	_, before, _ := t.rs.sync.ReadContent(d)
	revision, err := t.rs.sync.WriteContent(d, in.Content, in.BaseRevision, t.caller.agent(), collab.EditOptions{Live: in.Live})
	if err != nil {
		return nil, nil, contentToolError(err)
	}
	t.advanceSeen(d, before, revision)
	return nil, &mcpRevision{Path: d.RelPath, URL: t.documentURL(d), Revision: revision, Viewers: t.viewers(d)}, nil
}

func (t *mcpTools) createDocument(_ context.Context, _ *mcp.CallToolRequest, in mcpCreateInput) (*mcp.CallToolResult, *mcpCreated, error) {
	s, err := t.section(in.Section)
	if err != nil {
		return nil, nil, err
	}
	if err = t.allowWrite(); err != nil {
		return nil, nil, err
	}
	d, err := t.rs.createDocumentAs(t.caller.user, s.ID, strings.TrimSuffix(strings.TrimSpace(in.Name), wiki.MarkdownFileExtension))
	if err != nil {
		return nil, nil, err
	}
	initial, revision, err := t.rs.sync.ReadContent(d)
	if err != nil {
		return nil, nil, err
	}
	if in.Content != "" {
		content := in.Content
		// the new page starts with front matter that has the title: keep it unless the content has its own
		if !strings.HasPrefix(content, "---\n") && !strings.HasPrefix(content, "---\r\n") {
			content = initial + content
		}
		if revision, err = t.rs.sync.WriteContent(d, content, revision, t.caller.agent(), collab.EditOptions{}); err != nil {
			return nil, nil, fmt.Errorf("the page %s was created, but writing its content failed: %w", d.RelPath, err)
		}
	}
	t.markSeen(d, revision, nil)
	return nil, &mcpCreated{ID: d.ID, Path: d.RelPath, URL: t.documentURL(d), Revision: revision}, nil
}

func (t *mcpTools) moveDocument(_ context.Context, _ *mcp.CallToolRequest, in mcpMoveInput) (*mcp.CallToolResult, *mcpMoved, error) {
	d, err := t.document(in.Document)
	if err != nil {
		return nil, nil, err
	}
	req := &collab.MoveRequest{Type: wiki.TypeDocument, ID: d.ID, Name: strings.TrimSuffix(strings.TrimSpace(in.Name), wiki.MarkdownFileExtension)}
	if in.Section != "" {
		s, err := t.section(in.Section)
		if err != nil {
			return nil, nil, err
		}
		req.Parent = s.ID
	}
	if req.Parent == "" && req.Name == "" {
		return nil, nil, errors.New("give a target section, a new name, or both")
	}
	if err = t.allowWrite(); err != nil {
		return nil, nil, err
	}
	result, err := t.rs.performMoveAs(t.caller.user, t.caller.info, req)
	if err != nil {
		var me *collab.MoveError
		if errors.As(err, &me) {
			return nil, nil, errors.New(me.Message)
		}
		return nil, nil, err
	}
	return nil, &mcpMoved{OldPath: result.OldPath, NewPath: result.NewPath, ID: result.NewID, URL: t.webURL("document", result.NewID),
		UpdatedDocuments: len(result.Documents)}, nil
}

// Package api is the REST API and the websocket endpoints of the backend: routes, authentication
// middleware and the HTTP handlers on top of the other packages. See openapi-description.yaml.
package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitremote"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/modelrender"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/push"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"gopkg.in/yaml.v3"
)

const (
	urlParamParentID = "parentID"
	urlParamID       = "id"
	urlParamName     = "name"
	urlParamRevision = "revision"
	jsonIndent       = "  "

	EndpointPathAlive = "/alive/"

	// multipartHeadroom is what POST /resource/ may send beyond server.maxUploadBytes, for
	// the multipart framing
	multipartHeadroom = 1 << 20

	// APIPrefix is the path every route is served under, see docs/sync-protocol.md. Route
	// paths in this package are written without it.
	APIPrefix = "/api"
)

type (
	ErrorResult struct {
		Name    string         `json:"name"`
		Code    string         `json:"code,omitempty"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	}

	// NewItemRequest is the body of POST /section/ and POST /document/. form and xml bodies
	// are bound too, for older clients.
	NewItemRequest struct {
		Parent string `json:"parent" xml:"parent" form:"parent"`
		Name   string `json:"name" xml:"name" form:"name"`
	}

	// RenameRequest is the body of the rename endpoints
	RenameRequest struct {
		Name string `json:"name" xml:"name" form:"name"`
	}
)

type RestService struct {
	// sectionTreeMu is held by moves and deletes until their feed entries and the feed
	// audiences are written, and by changes of a feed audience, so those never see a section
	// path that is about to change
	sectionTreeMu sync.Mutex
	// historySummaries caches the summaries of commits, see history.go
	historySummaries summaryCache
	// mcpWaits counts the running wait_for_change calls per caller, see mcpwait.go
	mcpWaits       waitCounter
	echoRest       *echo.Echo
	httpServer     *http.Server
	server         configuration.ServerConfiguration
	allowedOrigins []string
	trustedProxies []*net.IPNet
	authenticator  *auth.Service
	treeManager    *wiki.TreeManager
	sync           *collab.SyncServer
	git            *gitstore.Committer
	gitRemote      *gitremote.Manager
	gitRemoteFlows gitRemoteFlows
	push           *push.Notifier
	refs           *references.ReferenceIndex
	// knownRoutes are the route patterns, the only values of the metrics label "route"
	knownRoutes map[string]struct{}
	// thumbnailSlots limits concurrent image decoding
	thumbnailSlots chan struct{}
	// models renders .scad files and model thumbnails, see docs/models.md
	models *modelrender.Renderer
	// uploads are the open one-time upload URLs of agents
	uploads uploadTickets
	// reservations are the files clients registered before sending them, see
	// docs/offline-resources.md
	reservations *reservations.Manager
}

func NewRestService(
	server configuration.ServerConfiguration,
	treeManager *wiki.TreeManager,
	syncServer *collab.SyncServer,
	authenticator *auth.Service,
) (*RestService, error) {
	trusted, err := ParseTrustedProxies(server.TrustedProxies)
	if err != nil {
		log.Printf("Ignoring server.trustedProxies: %v", err)
	}
	maxUpload := server.MaxUploadBytes
	if maxUpload <= 0 {
		maxUpload = defaultMaxUploadBytes
	}
	res, err := reservations.Open(syncServer.StateDir(), treeManager, syncServer, reservations.Config{
		MaxUploadBytes:  maxUpload,
		MaxPendingBytes: server.Reservations.MaxPendingBytes,
		MaxPending:      server.Reservations.MaxPending,
		MaxPages:        server.Reservations.MaxPages,
		PendingDays:     server.Reservations.PendingDays,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to open the reservations: %w", err)
	}
	// creations through the tree manager and moves refuse the paths of files on their way
	treeManager.SetReservedPaths(res.ReservedFor)
	syncServer.SetReservations(res)
	rs := &RestService{
		reservations:   res,
		server:         server,
		treeManager:    treeManager,
		sync:           syncServer,
		authenticator:  authenticator,
		allowedOrigins: server.CORS.AllowedOrigins,
		trustedProxies: trusted,
		refs:           references.NewReferenceIndex(treeManager, syncServer),
		thumbnailSlots: make(chan struct{}, maxConcurrentThumbnails),
		models:         modelrender.New(server.Models, treeManager.RootPath(), syncServer.StateDir()),
	}
	treeManager.AddTreeChangeListener(func(_, newTree *wiki.Section) {
		rs.pruneThumbnails(newTree)
		rs.models.TreeChanged(newTree)
	})
	// the resources say whether models get thumbnails and STL renders, and their revision
	treeManager.SetModelPreviews(rs.models.Previews(), rs.models.Revision)
	// a render newer than the tree (import(), library files) rebuilds it, with tree-changed
	rs.models.OnStaleRevision(treeManager.CreateItemTree)
	rs.watchQRCodes()
	rs.echoRest = rs.createRestService()
	rs.httpServer = &http.Server{
		Addr:    net.JoinHostPort(rs.server.Host, strconv.Itoa(rs.server.Port)),
		Handler: rs.echoRest,
		// a client that never finishes its headers does not keep a connection forever
		ReadHeaderTimeout: 30 * time.Second,
	}
	return rs, nil
}

// SetGitCommitter makes tree changes over REST commit to git. Call it before Start.
func (rs *RestService) SetGitCommitter(c *gitstore.Committer) {
	rs.git = c
}

// commitTree commits a tree change of the requesting user, if git is enabled.
// format gets the paths relative to the docs folder.
func (rs *RestService) commitTree(c *echo.Context, format string, absPaths ...string) {
	rs.commitTreeAs(UserFromContext(c), format, absPaths...)
}

// commitTreeAs commits a tree change of a user, if git is enabled
func (rs *RestService) commitTreeAs(user *auth.User, format string, absPaths ...string) {
	if rs.git == nil {
		return
	}
	rels := make([]string, 0, len(absPaths))
	args := make([]any, 0, len(absPaths))
	for _, p := range absPaths {
		rel, err := filepath.Rel(rs.treeManager.RootPath(), p)
		if err != nil || !filepath.IsLocal(rel) {
			log.Printf("Not committing %s: outside the docs folder", p)
			return
		}
		rel = filepath.ToSlash(rel)
		rels = append(rels, rel)
		args = append(args, rel)
	}
	rs.git.CommitTreeChange(user, fmt.Sprintf(format, args...), rels...)
}

// unescapePathParams decodes percent-encoded path parameters. Echo matches routes on the raw
// path when it contains escapes, so "Strand%20(2).png" would otherwise arrive as is.
func unescapePathParams(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		values := c.PathValues()
		decoded := make(echo.PathValues, len(values))
		for i, v := range values {
			d, err := url.PathUnescape(v.Value)
			if err != nil {
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "invalid percent-encoding in the path", nil)
			}
			decoded[i] = echo.PathValue{Name: v.Name, Value: d}
		}
		c.SetPathValues(decoded)
		return next(c)
	}
}

func (rs *RestService) createRestService() *echo.Echo {
	echoRest := echo.New()
	echoRest.IPExtractor = rs.ipExtractor()
	defaultErrorHandler := echo.DefaultHTTPErrorHandler(false)
	echoRest.HTTPErrorHandler = func(c *echo.Context, err error) {
		if errors.Is(err, errResponded) {
			return
		}
		defaultErrorHandler(c, err)
	}

	// Root level middleware
	echoRest.Pre(stripAPIPrefix)
	echoRest.Pre(middleware.AddTrailingSlash())

	echoRest.Use(rs.httpMetrics)
	echoRest.Use(middleware.SecureWithConfig(middleware.SecureConfig{
		XSSProtection:         "0",
		ContentTypeNosniff:    "nosniff",
		XFrameOptions:         "DENY",
		ContentSecurityPolicy: "default-src 'none'; frame-ancestors 'none'",
		ReferrerPolicy:        "no-referrer",
	}))
	echoRest.Use(rs.securityHeaders)

	echoRest.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		Skipper:     isAliveCheck,
		LogMethod:   true,
		LogURIPath:  true,
		LogStatus:   true,
		LogLatency:  true,
		HandleError: true,
		LogValuesFunc: func(c *echo.Context, v middleware.RequestLoggerValues) error {
			// a page of the protected site asks once per file
			if c.Path() == EndpointPathForward && v.Status == http.StatusOK {
				return nil
			}
			if v.Error != nil && !errors.Is(v.Error, errResponded) {
				log.Printf("%s %s %d %v error=%v", v.Method, v.URIPath, v.Status, v.Latency, v.Error)
			} else {
				log.Printf("%s %s %d %v", v.Method, v.URIPath, v.Status, v.Latency)
			}
			return nil
		},
	}))
	echoRest.Use(middleware.Recover())

	echoRest.Use(middleware.CORSWithConfig(corsConfig(rs.server.CORS)))

	// global auth
	echoRest.Use(rs.authMiddleware)
	echoRest.Use(unescapePathParams)

	rs.registerAuthRoutes(echoRest)
	rs.registerAccountRoutes(echoRest)
	rs.registerAdminRoutes(echoRest)
	rs.registerKioskRoutes(echoRest)
	rs.registerContentRoutes(echoRest)
	rs.registerReservationRoutes(echoRest)
	rs.registerOAuthRoutes(echoRest)
	rs.knownRoutes = knownRoutesOf(echoRest)

	return echoRest
}

// registerAuthRoutes adds login, sessions, links and the public server information
func (rs *RestService) registerAuthRoutes(echoRest *echo.Echo) {
	echoRest.GET("/auth/status/", rs.authStatus)
	echoRest.POST("/auth/login/", rs.login)
	echoRest.POST("/auth/login/second-factor/", rs.loginSecondFactor)
	echoRest.POST("/auth/reauth/", rs.reauth)
	echoRest.POST("/auth/reauth/passkey/begin/", rs.reauthPasskeyBegin)
	echoRest.POST("/auth/reauth/passkey/finish/", rs.reauthPasskeyFinish)
	echoRest.POST("/auth/passkey/login/begin/", rs.passkeyLoginBegin)
	echoRest.POST("/auth/passkey/login/finish/", rs.passkeyLoginFinish)
	echoRest.POST("/auth/link/passkey/begin/", rs.linkPasskeyBegin)
	echoRest.POST("/auth/link/passkey/finish/", rs.linkPasskeyFinish)
	echoRest.GET("/.well-known/assetlinks.json/", rs.assetLinks)
	echoRest.POST("/auth/logout/", rs.logout)
	echoRest.POST("/auth/link/inspect/", rs.inspectLink)
	echoRest.POST("/auth/link/redeem/", rs.redeemLink)
	echoRest.POST("/auth/device-link/redeem/", rs.redeemDeviceLink)
	echoRest.GET("/server-info/", rs.serverInfo)
	echoRest.GET(EndpointPathWhoAmI, rs.whoAmI)
	echoRest.POST(EndpointPathWsTicket, rs.issueWsTicket)
}

// registerAccountRoutes adds the endpoints of the current user
func (rs *RestService) registerAccountRoutes(echoRest *echo.Echo) {
	echoRest.GET("/account/", rs.getAccount)
	echoRest.PATCH("/account/", rs.updateAccount)
	echoRest.PUT("/account/avatar/", rs.putAccountAvatar)
	echoRest.DELETE("/account/avatar/", rs.deleteAccountAvatar)
	echoRest.PUT("/account/password/", rs.changePassword)
	echoRest.DELETE("/account/password/", rs.removePassword)
	echoRest.POST("/account/totp/", rs.beginTOTP)
	echoRest.POST("/account/totp/confirm/", rs.confirmTOTP)
	echoRest.DELETE("/account/totp/", rs.disableTOTP)
	echoRest.POST("/account/recovery-codes/", rs.regenerateRecoveryCodes)
	echoRest.GET("/account/passkeys/", rs.listPasskeys)
	echoRest.POST("/account/passkeys/begin/", rs.addPasskeyBegin)
	echoRest.POST("/account/passkeys/finish/", rs.addPasskeyFinish)
	echoRest.PATCH("/account/passkeys/:"+urlParamID+"/", rs.renamePasskey)
	echoRest.DELETE("/account/passkeys/:"+urlParamID+"/", rs.deletePasskey)
	echoRest.GET("/account/tokens/", rs.listAppTokens)
	echoRest.POST("/account/tokens/", rs.createAppToken)
	echoRest.PATCH("/account/tokens/:"+urlParamID+"/", rs.updateAppToken)
	echoRest.DELETE("/account/tokens/:"+urlParamID+"/", rs.revokeAppToken)
	echoRest.GET("/account/device-links/", rs.listDeviceLinks)
	echoRest.POST("/account/device-links/", rs.createDeviceLink)
	echoRest.GET("/account/device-links/:"+urlParamID+"/", rs.getDeviceLink)
	echoRest.DELETE("/account/device-links/:"+urlParamID+"/", rs.revokeDeviceLink)
	echoRest.GET("/account/sessions/", rs.accountSessions)
	echoRest.DELETE("/account/sessions/:"+urlParamID+"/", rs.revokeAccountSession)
	echoRest.POST("/account/sessions/revoke-others/", rs.revokeOtherSessions)
}

// registerAdminRoutes adds the admin API
func (rs *RestService) registerAdminRoutes(echoRest *echo.Echo) {
	echoRest.GET("/admin/invites/", rs.listInvites)
	echoRest.POST("/admin/invites/", rs.createInvite)
	echoRest.DELETE("/admin/invites/:"+urlParamID+"/", rs.revokeInvite)
	echoRest.GET("/admin/users/", rs.adminListUsers)
	echoRest.PATCH("/admin/users/:"+urlParamID+"/", rs.adminUpdateUser)
	echoRest.DELETE("/admin/users/:"+urlParamID+"/", rs.adminDeleteUser)
	echoRest.PUT("/admin/users/:"+urlParamID+"/avatar/", rs.adminPutAvatar)
	echoRest.DELETE("/admin/users/:"+urlParamID+"/avatar/", rs.adminDeleteAvatar)
	echoRest.GET("/admin/users/:"+urlParamID+"/sessions/", rs.adminUserSessions)
	echoRest.POST("/admin/users/:"+urlParamID+"/sessions/revoke/", rs.adminRevokeUserSessions)
	echoRest.POST("/admin/users/:"+urlParamID+"/reset-link/", rs.adminCreateResetLink)
	echoRest.DELETE("/admin/sessions/:"+urlParamID+"/", rs.adminRevokeSession)
	echoRest.GET("/admin/reset-links/", rs.adminListResetLinks)
	echoRest.DELETE("/admin/reset-links/:"+urlParamID+"/", rs.adminRevokeResetLink)
	echoRest.POST("/auth/access-requests/", rs.createAccessRequest)
	echoRest.POST("/auth/access-requests/status/", rs.accessRequestStatus)
	echoRest.GET("/admin/access-requests/", rs.adminAccessRequests)
	echoRest.POST("/admin/access-requests/:"+urlParamID+"/approve/", rs.adminApproveAccessRequest)
	echoRest.POST("/admin/access-requests/:"+urlParamID+"/reject/", rs.adminRejectAccessRequest)
	echoRest.GET("/admin/settings/", rs.adminSettings)
	echoRest.PATCH("/admin/settings/", rs.adminUpdateSettings)
	echoRest.GET("/admin/audit/", rs.adminAudit)
	echoRest.GET("/admin/git-remote/", rs.getGitRemote)
	echoRest.DELETE("/admin/git-remote/", rs.deleteGitRemote)
	echoRest.POST("/admin/git-remote/connect/", rs.connectGitRemote)
	echoRest.GET(EndpointPathGitRemoteCallback, rs.gitRemoteCallback)
}

// registerContentRoutes adds the endpoints of the wiki content
func (rs *RestService) registerContentRoutes(echoRest *echo.Echo) {
	echoRest.GET("/actors/", rs.getActors)
	echoRest.GET("/avatars/:"+urlParamID+"/:"+urlParamAvatar+"/", rs.getAvatar)
	echoRest.GET("/events/ws/", rs.handleEventsWebsocket)
	echoRest.GET(EndpointPathAlive, rs.isAlive)
	echoRest.GET("/references/broken/", rs.getBrokenReferences)
	echoRest.GET("/references/unused-resources/", rs.getUnusedResources)
	echoRest.GET("/references/resources/", rs.getLinkedResources)
	echoRest.GET("/link/", rs.getLink)
	echoRest.POST("/move/", rs.postMove)
	echoRest.GET("/moved/", rs.getMovedList)
	echoRest.GET("/moved/:"+urlParamID+"/", rs.getMoved)
	echoRest.GET("/pins/", rs.getPins)
	echoRest.GET("/search-history/", rs.getSearchHistory)
	echoRest.POST("/search-history/sync/", rs.syncSearchHistory)
	echoRest.PUT("/pins/family/order/", rs.changePinOrder(true))
	echoRest.PUT("/pins/personal/order/", rs.changePinOrder(false))
	echoRest.PUT("/pins/family/:"+urlParamID+"/", rs.changePin(true, true))
	echoRest.DELETE("/pins/family/:"+urlParamID+"/", rs.changePin(true, false))
	echoRest.PUT("/pins/personal/:"+urlParamID+"/", rs.changePin(false, true))
	echoRest.DELETE("/pins/personal/:"+urlParamID+"/", rs.changePin(false, false))
	echoRest.GET("/feed/", rs.getFeed)
	echoRest.GET("/feed/audiences/", rs.getFeedAudiences)
	echoRest.GET("/push/subscriptions/", rs.getPushSubscriptions)
	echoRest.POST("/push/subscriptions/", rs.postPushSubscription)
	echoRest.DELETE("/push/subscriptions/", rs.deletePushSubscription)
	echoRest.GET(EndpointPathForward, rs.forwardAuth)
	echoRest.GET("/qr/", rs.getQRCodes)
	echoRest.GET("/qr/:"+urlParamKey+"/", rs.getQRCode)
	echoRest.GET("/search/", rs.getSearch)
	mcpHandler := rs.newMCPHandler()
	echoRest.GET(EndpointPathMCP, mcpHandler)
	echoRest.POST(EndpointPathMCP, mcpHandler)
	echoRest.DELETE(EndpointPathMCP, mcpHandler)
	echoRest.PUT(EndpointPathUpload+":"+urlParamToken+"/", rs.putUpload)

	groupMkDocs := echoRest.Group("/mkdocs")
	groupSections := echoRest.Group("/section")
	groupDocuments := echoRest.Group("/document")
	groupResources := echoRest.Group("/resource")

	groupMkDocs.GET("/config/", rs.getMkDocsConfig)
	echoRest.GET("/wiki/config/", rs.getWikiConfig)

	groupSections.GET("/", rs.getTree)
	groupSections.GET("/:"+urlParamID+"/", rs.describeItem(wiki.TypeSection))
	groupSections.GET("/:"+urlParamID+"/backlinks/", rs.getSectionBacklinks)
	groupSections.POST("/", rs.createSection)
	groupSections.PUT("/:"+urlParamID+"/", rs.renameItem(wiki.TypeSection))
	groupSections.DELETE("/:"+urlParamID+"/", rs.deleteItem(wiki.TypeSection))
	groupSections.PUT("/:"+urlParamID+"/feed-audience/", rs.changeFeedAudience(wiki.TypeSection, true))
	groupSections.DELETE("/:"+urlParamID+"/feed-audience/", rs.changeFeedAudience(wiki.TypeSection, false))

	groupDocuments.GET("/:"+urlParamID+"/", rs.describeItem(wiki.TypeDocument))
	groupDocuments.PUT("/:"+urlParamID+"/feed-audience/", rs.changeFeedAudience(wiki.TypeDocument, true))
	groupDocuments.DELETE("/:"+urlParamID+"/feed-audience/", rs.changeFeedAudience(wiki.TypeDocument, false))
	groupDocuments.GET("/:"+urlParamID+"/ws/", rs.handleWebsocket)
	groupDocuments.GET("/:"+urlParamID+"/content/", rs.getDocumentContent)
	groupDocuments.PUT("/:"+urlParamID+"/content/", rs.putDocumentContent)
	groupDocuments.POST("/:"+urlParamID+"/edits/", rs.postDocumentEdits)
	groupDocuments.GET("/:"+urlParamID+"/references/", rs.getDocumentReferences)
	groupDocuments.GET("/:"+urlParamID+"/backlinks/", rs.getDocumentBacklinks)
	groupDocuments.GET("/:"+urlParamID+"/authorship/", rs.getDocumentAuthorship)
	groupDocuments.GET("/:"+urlParamID+"/history/", rs.getDocumentHistory)
	groupDocuments.GET("/:"+urlParamID+"/changes/", rs.getDocumentChanges)
	groupDocuments.PUT("/:"+urlParamID+"/seen/", rs.putDocumentSeen)
	groupDocuments.GET("/:"+urlParamID+"/history/diff/", rs.getDocumentRevisionDiff)
	groupDocuments.GET("/:"+urlParamID+"/history/:"+urlParamRevision+"/content/", rs.getDocumentRevisionContent)
	groupDocuments.POST("/:"+urlParamID+"/history/:"+urlParamRevision+"/restore/", rs.restoreDocumentRevision)
	groupDocuments.GET("/:"+urlParamID+"/history/:"+urlParamRevision+"/revert/", rs.checkDocumentRevert)
	groupDocuments.POST("/:"+urlParamID+"/history/:"+urlParamRevision+"/revert/", rs.revertDocumentRevision)
	groupDocuments.GET("/:"+urlParamID+"/blame/", rs.getDocumentBlame)
	groupDocuments.POST("/", rs.createDocument)
	groupDocuments.PUT("/:"+urlParamID+"/", rs.renameItem(wiki.TypeDocument))
	groupDocuments.DELETE("/:"+urlParamID+"/", rs.deleteItem(wiki.TypeDocument))

	groupResources.GET("/:"+urlParamID+"/", rs.describeItem(wiki.TypeResource))
	groupResources.GET("/:"+urlParamID+"/content/", rs.getResourceContent)
	groupResources.GET("/:"+urlParamID+"/backlinks/", rs.getResourceBacklinks)
	groupResources.GET("/:"+urlParamID+"/thumbnail/", rs.getResourceThumbnail)
	groupResources.GET("/:"+urlParamID+"/model/", rs.getResourceModel)
	groupResources.POST("/:"+urlParamParentID+"/:"+urlParamName+"/", rs.uploadNewResource)
	groupResources.PUT("/:"+urlParamID+"/", rs.renameItem(wiki.TypeResource))
	groupResources.DELETE("/:"+urlParamID+"/", rs.deleteItem(wiki.TypeResource))
}

// corsConfig builds the CORS configuration. With explicit origins, credentials are allowed,
// so browsers may send the Authorization header from those origins.
func corsConfig(conf configuration.CorsConfiguration) middleware.CORSConfig {
	c := middleware.CORSConfig{
		AllowOrigins: []string{"*"},
		AllowMethods: conf.AllowedMethods,
		AllowHeaders: []string{
			echo.HeaderAuthorization, echo.HeaderContentType, echo.HeaderAccept, "X-Requested-With", "Content-Range", headerIfMatch,
		},
		ExposeHeaders: []string{echo.HeaderContentDisposition, "Retry-After", headerETag, headerReservationReceived, headerReservationReason},
		MaxAge:        3600,
	}
	if len(c.AllowMethods) == 0 {
		c.AllowMethods = []string{http.MethodHead, http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodPost, http.MethodDelete}
	}
	if len(conf.AllowedOrigins) > 0 {
		c.AllowOrigins = conf.AllowedOrigins
		c.AllowCredentials = true
	}
	return c
}

// Start the REST service. It returns after Shutdown, or with the error if serving fails.
func (rs *RestService) Start() error {
	rs.refs.Warm()
	// resources may have changed while the server was not running
	go rs.pruneThumbnails(rs.treeManager.Root())
	log.Printf("Serving the API at http://%s", rs.httpServer.Addr)
	err := rs.httpServer.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops the REST service gracefully
func (rs *RestService) Shutdown(ctx context.Context) {
	rs.models.Close()
	if err := rs.httpServer.Shutdown(ctx); err != nil {
		log.Printf("Shutdown: %v", err)
	}
	rs.reservations.Close()
}

// Close releases what the service holds without a running HTTP server (tests)
func (rs *RestService) Close() {
	rs.models.Close()
	rs.reservations.Close()
}

// returns an empty "ok" answer
func (rs *RestService) isAlive(c *echo.Context) error {
	return c.NoContent(http.StatusOK)
}

// GET /wiki/config/: the renderer settings of mkdocs.yml without secrets
func (rs *RestService) getWikiConfig(c *echo.Context) error {
	config, err := wiki.ReadWikiConfig(rs.treeManager.ConfigFile())
	if err != nil {
		log.Printf("Unable to read the wiki config: %v", err)
		return apiError(c, http.StatusInternalServerError, CodeInternal, "mkdocs.yml cannot be read", nil)
	}
	return c.JSONPretty(http.StatusOK, config, jsonIndent)
}

func (rs *RestService) getMkDocsConfig(c *echo.Context) error {
	data, err := os.ReadFile(rs.treeManager.ConfigFile())
	if err != nil {
		return rs.ReturnError(c, err)
	}

	var config map[string]any
	if err = yaml.Unmarshal(data, &config); err != nil {
		return rs.ReturnError(c, err)
	}
	return c.JSONPretty(http.StatusOK, config, jsonIndent)
}

// returns the complete file tree
func (rs *RestService) getTree(c *echo.Context) error {
	return c.JSONPretty(http.StatusOK, rs.treeManager.Root(), jsonIndent)
}

// describeItem returns the description of a single item of the given type (if found)
func (rs *RestService) describeItem(itemType string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id := c.Param(urlParamID)
		var result any
		switch itemType {
		case wiki.TypeSection:
			if s := rs.treeManager.GetSection(id); s != nil {
				result = s
			}
		case wiki.TypeDocument:
			if d := rs.treeManager.GetDocument(id); d != nil {
				result = d
			}
		case wiki.TypeResource:
			if r := rs.treeManager.GetResource(id); r != nil {
				result = r
			}
		}
		if result == nil {
			return rs.ReturnNotFound(c, id)
		}
		return c.JSONPretty(http.StatusOK, result, jsonIndent)
	}
}

// bindItemRequest reads a new item request and checks that the parent section exists. It answers
// the request itself on failure, see errResponded.
func (rs *RestService) bindItemRequest(c *echo.Context) (*NewItemRequest, error) {
	r := new(NewItemRequest)
	if err := c.Bind(r); err != nil {
		return nil, responded(rs.ReturnError(c, err))
	}
	if rs.treeManager.GetSection(r.Parent) == nil {
		return nil, responded(rs.ReturnNotFound(c, r.Parent))
	}
	return r, nil
}

// creates a new section with the given data
func (rs *RestService) createSection(c *echo.Context) error {
	r, err := rs.bindItemRequest(c)
	if err != nil {
		return err
	}
	section, err := rs.treeManager.CreateSection(r.Parent, r.Name)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	rs.itemCreated(c, wiki.TypeSection, section.Path)
	return c.JSONPretty(http.StatusOK, section, jsonIndent)
}

// creates a new document with the given data
func (rs *RestService) createDocument(c *echo.Context) error {
	r, err := rs.bindItemRequest(c)
	if err != nil {
		return err
	}
	document, err := rs.createDocumentAs(UserFromContext(c), r.Parent, r.Name)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	return c.JSONPretty(http.StatusOK, document, jsonIndent)
}

// createDocumentAs creates a document for a user, commits it and adds it to the feed
func (rs *RestService) createDocumentAs(user *auth.User, parentID string, name string) (*wiki.Document, error) {
	document, err := rs.treeManager.CreateDocument(parentID, name)
	if err != nil {
		return nil, err
	}
	rs.commitTreeAs(user, "Create %s", document.Path)
	rs.itemCreatedBy(user.ID, wiki.TypeDocument, document.Path)
	return document, nil
}

// renameItem renames an item of the given type, with reference rewriting (see docs/references.md)
func (rs *RestService) renameItem(itemType string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		r := new(RenameRequest)
		if err := c.Bind(r); err != nil {
			return rs.ReturnError(c, err)
		}
		return rs.renameViaMove(c, itemType, r.Name)
	}
}

// deleteItem deletes an item of the given type.
// Documents (or sections containing documents) with connected clients are only deleted with ?force=true.
func (rs *RestService) deleteItem(itemType string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id := c.Param(urlParamID)
		want, err := parseIfMatch(c.Request().Header.Get(headerIfMatch))
		if err != nil {
			return apiError(c, http.StatusBadRequest, CodeBadRequest, err.Error(), nil)
		}
		var check func(string) error
		if want != "" {
			if itemType != wiki.TypeResource {
				return apiError(c, http.StatusBadRequest, CodeBadRequest, "If-Match is only supported for files", nil)
			}
			check = rs.resourceVersionCheck(id, want)
		}
		_, err = rs.deleteItemAs(UserFromContext(c), id, itemType, c.QueryParam("force") == "true", check)
		var changed *versionChangedError
		if errors.As(err, &changed) {
			return apiError(c, http.StatusPreconditionFailed, CodePreconditionFailed, changed.Error(), map[string]any{"sha256": changed.current})
		}
		if errors.Is(err, collab.ErrDocumentInUse) {
			return apiError(c, http.StatusConflict, CodeConflict, err.Error()+" (use ?force=true to delete anyway)", nil)
		}
		if errors.Is(err, wiki.ErrNotFound) {
			return rs.ReturnNotFound(c, id)
		}
		if err != nil {
			return rs.ReturnError(c, err)
		}
		return c.NoContent(http.StatusOK)
	}
}

// deleteItemAs deletes an item of a user, commits it and adds it to the feed. It returns the
// path of the deleted item; wiki.ErrNotFound if there is no such item. check (nil for none) is
// the condition of DeleteItemIf.
func (rs *RestService) deleteItemAs(user *auth.User, id string, itemType string, force bool, check func(string) error) (string, error) {
	rs.sectionTreeMu.Lock()
	defer rs.sectionTreeMu.Unlock()
	path := rs.treeManager.ItemPath(id, itemType)
	if path == "" {
		return "", wiki.ErrNotFound
	}
	var success bool
	err := rs.sync.DeleteItem(path, force, func() (err error) {
		success, err = rs.treeManager.DeleteItemIf(id, itemType, check)
		return err
	})
	if err != nil {
		return "", err
	}
	if !success {
		return "", wiki.ErrNotFound
	}
	rs.commitTreeAs(user, "Delete %s", path)
	rs.itemDeletedBy(user.ID, itemType, path)
	return path, nil
}

// returns the content of a single resource with the given id (if found)
func (rs *RestService) getResourceContent(c *echo.Context) error {
	id := c.Param(urlParamID)

	d := rs.treeManager.GetResource(id)
	if d == nil {
		return rs.ReturnNotFound(c, id)
	}
	// the name lets a browser save the file under its own name, also from a tab that shows it
	c.Response().Header().Set(echo.HeaderContentDisposition, inlineDisposition(filepath.Base(d.Path)))
	// echo serves files from a fs.FS, which takes no absolute paths
	return c.FileFS(filepath.Base(d.Path), os.DirFS(filepath.Dir(d.Path)))
}

// inlineDisposition is the Content-Disposition value that shows a file in the browser and names it
// when saved (RFC 6266): filename is an ASCII fallback, filename* has the real name (RFC 8187).
func inlineDisposition(name string) string {
	var fallback strings.Builder
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' {
			r = '_'
		}
		fallback.WriteRune(r)
	}
	var encoded strings.Builder
	for _, b := range []byte(name) {
		if b < 0x80 && (b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || strings.IndexByte("!#$&+-.^_`|~", b) >= 0) {
			encoded.WriteByte(b)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", b)
		}
	}
	return `inline; filename="` + fallback.String() + `"; filename*=UTF-8''` + encoded.String()
}

// uploads a new resource file.
// The content is taken from the multipart form field "file", either as a file part (binary safe)
// or, for older clients, as a plain form value.
func (rs *RestService) uploadNewResource(c *echo.Context) error {
	parentID := c.Param(urlParamParentID)
	name := c.Param(urlParamName)

	// the multipart framing needs a little more than the file
	limit := rs.maxUploadBytes()
	req := c.Request()
	req.Body = http.MaxBytesReader(c.Response(), req.Body, limit+multipartHeadroom)
	tooLarge := func() error {
		return apiError(c, http.StatusRequestEntityTooLarge, CodePayloadTooLarge, "the file is too large", map[string]any{"maxBytes": limit})
	}

	var content io.Reader
	fileHeader, ferr := c.FormFile("file")
	if maxErr := (*http.MaxBytesError)(nil); errors.As(ferr, &maxErr) {
		return tooLarge()
	}
	if ferr == nil && fileHeader.Size > limit {
		return tooLarge()
	}
	if ferr == nil {
		src, err := fileHeader.Open()
		if err != nil {
			return rs.ReturnError(c, err)
		}
		defer func() { _ = src.Close() }()
		content = src
	} else if value := c.FormValue("file"); value != "" {
		content = strings.NewReader(value)
	} else {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "missing multipart form field 'file'", nil)
	}

	resource, err := rs.treeManager.CreateResource(parentID, name, content)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	rs.commitTree(c, "Upload %s", resource.Path)

	return c.JSONPretty(http.StatusOK, resource, jsonIndent)
}

// bindErrorMessage describes an error of c.Bind. The detail, like the position of a JSON syntax
// error, is in the wrapped error.
func bindErrorMessage(err *echo.HTTPError) string {
	msg := err.Message
	if msg == "" {
		msg = http.StatusText(err.Code)
	}
	if inner := err.Unwrap(); inner != nil {
		msg += ": " + inner.Error()
	}
	return msg
}

// ReturnError writes an error response. Known errors are mapped to matching status codes. The
// text of other errors can name server paths, so it is only logged.
func (rs *RestService) ReturnError(c *echo.Context, e error) error {
	var httpErr *echo.HTTPError
	var existsErr *wiki.ExistsError
	switch {
	case errors.Is(e, wiki.ErrInvalidName):
		return apiError(c, http.StatusBadRequest, CodeBadRequest, e.Error(), nil)
	case errors.As(e, &existsErr):
		return apiError(c, http.StatusConflict, CodeConflict, e.Error(), existsDetails(existsErr.Path, existsErr.Reserved))
	case errors.Is(e, wiki.ErrAlreadyExists):
		return apiError(c, http.StatusConflict, CodeConflict, e.Error(), nil)
	case errors.Is(e, wiki.ErrNotFound):
		return notFoundError(c, e.Error())
	case errors.As(e, &httpErr) && httpErr.Code < http.StatusInternalServerError:
		// c.Bind failed: a malformed body or an unsupported content type
		return apiError(c, httpErr.Code, CodeBadRequest, bindErrorMessage(httpErr), nil)
	}
	log.Printf("%s %s: %v", c.Request().Method, c.Request().URL.Path, e)
	return c.JSONPretty(http.StatusInternalServerError, &ErrorResult{Name: "Unknown Error", Code: CodeInternal, Message: "internal error"}, jsonIndent)
}

// existsDetails are the details of a 409 for a taken path; reserved is set when a file on its
// way to the server holds the path, see docs/offline-resources.md section 9
func existsDetails(relPath string, reserved bool) map[string]any {
	details := map[string]any{"reason": collab.MoveReasonExists, "path": relPath}
	if reserved {
		details["reserved"] = true
	}
	return details
}

// notFoundError writes a 404 response
func notFoundError(c *echo.Context, message string) error {
	return c.JSONPretty(http.StatusNotFound, &ErrorResult{Name: "Not found", Code: CodeNotFound, Message: message}, jsonIndent)
}

// return a "not found" message. For an old id of a moved item, details.movedTo names the item now.
func (rs *RestService) ReturnNotFound(c *echo.Context, id string) (err error) {
	result := &ErrorResult{
		Name:    "Not found",
		Code:    CodeNotFound,
		Message: "No item with id '" + id + "' found",
	}
	if references.NewTreeLookup(rs.treeManager.Root()).Item(id) == nil {
		if item, _, ok := rs.sync.ResolveRedirect(id, ""); ok {
			result.Details = map[string]any{"movedTo": item}
		}
	}
	return c.JSONPretty(http.StatusNotFound, result, jsonIndent)
}

// GET /moved/:id/: where the item with an old id is now
func (rs *RestService) getMoved(c *echo.Context) error {
	id := c.Param(urlParamID)
	moved := rs.movedItem(references.NewTreeLookup(rs.treeManager.Root()), id)
	if moved == nil {
		return apiError(c, http.StatusNotFound, CodeNotFound, "No moved item with id '"+id+"'", nil)
	}
	return c.JSONPretty(http.StatusOK, moved, jsonIndent)
}

// GET /moved/?id=…&id=…: GET /moved/:id/ for several ids in one request. Ids that have not
// moved are left out of the answer.
func (rs *RestService) getMovedList(c *echo.Context) error {
	ids := c.QueryParams()["id"]
	if len(ids) > maxMovedLookupIDs {
		return apiError(c, http.StatusBadRequest, CodeBadRequest, "too many ids", map[string]any{
			"reason": "too-many-ids", "maxIds": maxMovedLookupIDs})
	}
	lookup := references.NewTreeLookup(rs.treeManager.Root())
	result := &MovedListResponse{Moved: []*MovedResponse{}}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if moved := rs.movedItem(lookup, id); moved != nil {
			result.Moved = append(result.Moved, moved)
		}
	}
	return c.JSONPretty(http.StatusOK, result, jsonIndent)
}

// movedItem returns where the item with an old id is now, or nil if the id names an existing
// item or has no redirect to an existing item
func (rs *RestService) movedItem(lookup *references.TreeLookup, id string) *MovedResponse {
	if lookup.Item(id) != nil {
		return nil
	}
	item, entry, ok := rs.sync.ResolveRedirectIn(lookup, id, "")
	if !ok {
		return nil
	}
	return &MovedResponse{OldID: id, Type: item.Type, Item: item, MovedAt: entry.Time}
}

// returns the per-character authorship of a document
func (rs *RestService) getDocumentAuthorship(c *echo.Context) error {
	id := c.Param(urlParamID)
	d := rs.treeManager.GetDocument(id)
	if d == nil {
		return rs.ReturnNotFound(c, id)
	}
	result, err := rs.sync.Authorship(d)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	return c.JSONPretty(http.StatusOK, result, jsonIndent)
}

// returns the actor map (Automerge actor id -> user)
func (rs *RestService) getActors(c *echo.Context) error {
	return c.JSONPretty(http.StatusOK, rs.sync.Actors(), jsonIndent)
}

func (rs *RestService) handleEventsWebsocket(c *echo.Context) error {
	return rs.sync.HandleEventsWebsocket(c.Response(), c.Request(), UserFromContext(c), sessionIDFromContext(c))
}

func (rs *RestService) handleWebsocket(c *echo.Context) error {
	err := rs.sync.HandleWebsocket(c.Response(), c.Request(), UserFromContext(c), sessionIDFromContext(c), c.Param(urlParamID))
	if errors.Is(err, wiki.ErrNotFound) {
		return echo.ErrNotFound
	}
	return err
}

// stripAPIPrefix serves the routes under APIPrefix: it removes the prefix before routing, and
// answers every other path with 404. The OAuth metadata is also served at the root, where
// clients look for it.
func stripAPIPrefix(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		req := c.Request()
		if isRootWellKnownPath(req.URL.Path) {
			return next(c)
		}
		p, ok := cutAPIPrefix(req.URL.Path)
		if !ok {
			c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
			return apiError(c, http.StatusNotFound, CodeNotFound, "the API is under "+APIPrefix+"/", nil)
		}
		req.URL.Path = p
		if req.URL.RawPath != "" {
			req.URL.RawPath, _ = cutAPIPrefix(req.URL.RawPath)
		}
		return next(c)
	}
}

func cutAPIPrefix(p string) (string, bool) {
	rest, ok := strings.CutPrefix(p, APIPrefix)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return "", false
	}
	if rest == "" {
		rest = "/"
	}
	return rest, true
}

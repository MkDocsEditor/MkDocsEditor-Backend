package api

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/modelrender"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/labstack/echo/v5"
)

// Features of GET /server-info/, see docs/models.md
const (
	// FeatureModels means model rendering is on: GET /resource/{id}/model/ and thumbnails of
	// .stl files
	FeatureModels = "models"
	// FeatureModelsSCAD means .scad files are rendered by OpenSCAD
	FeatureModelsSCAD = "models-scad"
)

// Error codes of model renders, see docs/models.md
const (
	CodeModelRenderFailed  = "model-render-failed"
	CodeModelRenderTimeout = "model-render-timeout"
)

// GET /resource/:id/model/ returns a model as binary or ASCII STL: .stl files as they are,
// .scad files rendered by OpenSCAD
func (rs *RestService) getResourceModel(c *echo.Context) error {
	id := c.Param(urlParamID)
	r := rs.treeManager.GetResource(id)
	if r == nil {
		return rs.ReturnNotFound(c, id)
	}
	if !r.Model {
		return apiError(c, http.StatusNotFound, CodeNotFound, modelrender.ErrUnavailable.Error(), nil)
	}
	if r.MimeType == wiki.MimeTypeSTL {
		// the file itself, with Last-Modified and ranges. The ETag is the modelRevision of the
		// file on disk: that of the tree, unless the tree is behind.
		c.Response().Header().Set(echo.HeaderContentType, wiki.MimeTypeSTL)
		return rs.serveFile(c, r.Path, func(info os.FileInfo) string {
			revision := modelrender.STLRevision(r.RelPath, info)
			rs.models.CheckRevision(r, revision)
			return revision
		})
	}

	m, err := rs.models.SCAD(c.Request().Context(), r)
	if err != nil {
		return rs.modelError(c, err)
	}
	rs.models.CheckRevision(r, m.Key)
	etag := `"` + m.Key + `"`
	c.Response().Header().Set("Cache-Control", "private, no-cache")
	c.Response().Header().Set("ETag", etag)
	if m.Path == "" {
		// a render that could not be cached, at most server.models.maxModelBytes
		if c.Request().Header.Get("If-None-Match") == etag {
			return c.NoContent(http.StatusNotModified)
		}
		return c.Blob(http.StatusOK, wiki.MimeTypeSTL, m.Data)
	}
	// streamed from the cache; ServeContent answers If-None-Match with the ETag set above
	f, err := os.Open(m.Path)
	if err != nil {
		return rs.ReturnError(c, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return rs.ReturnError(c, err)
	}
	// only now: an error answer before is JSON
	c.Response().Header().Set(echo.HeaderContentType, wiki.MimeTypeSTL)
	http.ServeContent(c.Response(), c.Request(), "model.stl", info.ModTime(), f)
	return nil
}

// modelThumbnail answers GET /resource/:id/thumbnail/ for a model
func (rs *RestService) modelThumbnail(c *echo.Context, r *wiki.Resource, size int) error {
	data, key, err := rs.models.PNG(c.Request().Context(), r, size)
	if err != nil {
		return rs.modelError(c, err)
	}
	rs.models.CheckRevision(r, strings.TrimSuffix(key, "-"+strconv.Itoa(size)))
	etag := `"` + key + `"`
	// a .scad thumbnail also changes with the files it includes, so it is checked every time
	c.Response().Header().Set("Cache-Control", "private, no-cache")
	c.Response().Header().Set("ETag", etag)
	if c.Request().Header.Get("If-None-Match") == etag {
		return c.NoContent(http.StatusNotModified)
	}
	return c.Blob(http.StatusOK, "image/png", data)
}

// modelError answers a failed model render
func (rs *RestService) modelError(c *echo.Context, err error) error {
	var failure *modelrender.RenderError
	switch {
	case errors.As(err, &failure) && failure.Timeout:
		return apiError(c, http.StatusUnprocessableEntity, CodeModelRenderTimeout, failure.Message, nil)
	case errors.As(err, &failure):
		return apiError(c, http.StatusUnprocessableEntity, CodeModelRenderFailed, failure.Message, nil)
	case errors.Is(err, modelrender.ErrUnavailable):
		return apiError(c, http.StatusNotFound, CodeNotFound, err.Error(), nil)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// the client is gone, nobody reads this
		return c.NoContent(http.StatusServiceUnavailable)
	}
	return rs.ReturnError(c, err)
}

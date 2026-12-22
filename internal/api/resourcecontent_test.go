package api

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
)

// Tests of the validators of GET /resource/{id}/content/ and of the .stl files of
// GET /resource/{id}/model/

// getFile sends GET /resource/{id}/<what>/ with extra headers
func (e *syncEnv) getFile(id string, what string, header map[string]string) (int, http.Header, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.http.URL+APIPrefix+"/resource/"+id+"/"+what+"/", nil)
	req.Header.Set("Authorization", authHeader(e.t, e.authn, "carol", testPasswords["carol"]))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

// revalidate sends the validators of an answer back, as a browser does
func revalidate(h http.Header) map[string]string {
	out := map[string]string{}
	if v := h.Get("ETag"); v != "" {
		out["If-None-Match"] = v
	}
	if v := h.Get("Last-Modified"); v != "" {
		out["If-Modified-Since"] = v
	}
	return out
}

// Two versions a client writes within one second: the second is sent, not a 304 that leaves the
// browser with the first
func TestResourceContentReplacedWithinASecond(t *testing.T) {
	const rel = "guide/image.png"
	for name, second := range map[string]string{"same size": "version B", "other size": "the version B"} {
		t.Run(name, func(t *testing.T) {
			e := newSyncEnv(t)
			id := e.docID(rel)
			replace := func(data string) {
				t.Helper()
				resID := newReservationID(t)
				item := replaceItem(resID, rel, []byte(data), []byte(e.readFile(rel)))
				if res := e.register("bob", item)[0]; res.State != reservations.StateRegistered || res.Path != rel {
					t.Fatalf("registration = %+v", res.Result)
				}
				e.upload("bob", resID, []byte(data))
			}
			for range 10 {
				// early in a second, so both versions usually fall into it
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
				replace("version A")
				status, first, body := e.getFile(id, "content", nil)
				if status != http.StatusOK || body != "version A" {
					t.Fatalf("first version: %d %q", status, body)
				}
				replace(second)
				status, now, body := e.getFile(id, "content", revalidate(first))
				if first.Get("Last-Modified") != e.lastModified(rel) {
					continue
				}
				if status != http.StatusOK || body != second {
					t.Errorf("second version: %d %q, want %q", status, body, second)
				}
				if status, _, body = e.getFile(id, "content", revalidate(now)); status != http.StatusNotModified || body != "" {
					t.Errorf("unchanged: %d %q", status, body)
				}
				return
			}
			t.Fatal("no two versions within one second")
		})
	}
}

// lastModified is the modification time of a file as an HTTP date
func (e *syncEnv) lastModified(rel string) string {
	e.t.Helper()
	info, err := os.Stat(filepath.Join(e.tm.RootPath(), filepath.FromSlash(rel)))
	if err != nil {
		e.t.Fatal(err)
	}
	return info.ModTime().UTC().Format(http.TimeFormat)
}

// An edit outside the server within the same second, before the tree is built again: the
// answer has the new bytes and another ETag, for content and models, with and without rendering
func TestResourceFileEditedOutside(t *testing.T) {
	for name, c := range map[string]struct {
		what     string
		disabled bool
	}{
		"content":                  {"content", false},
		"model":                    {"model", false},
		"model with rendering off": {"model", true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSyncEnv(t, withModels(t, configuration.ModelsConfiguration{Disabled: c.disabled}))
			const rel = "parts/box.stl"
			id := e.docID(rel)
			abs := filepath.Join(e.tm.RootPath(), filepath.FromSlash(rel))
			second := time.Now().Add(-time.Hour).Truncate(time.Second)
			write := func(data string, at time.Time) {
				t.Helper()
				if err := os.WriteFile(abs, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(abs, at, at); err != nil {
					t.Fatal(err)
				}
			}
			write("solid a\nendsolid a\n", second.Add(time.Millisecond))
			e.tm.CreateItemTree()
			_, first, _ := e.getFile(id, c.what, nil)

			const changed = "solid b\nendsolid b\n"
			write(changed, second.Add(2*time.Millisecond))
			status, now, body := e.getFile(id, c.what, revalidate(first))
			if status != http.StatusOK || body != changed || now.Get("ETag") == first.Get("ETag") {
				t.Errorf("after the edit: %d %q, ETag %s, before %s", status, body, now.Get("ETag"), first.Get("ETag"))
			}
			e.tm.CreateItemTree()
			if status, _, _ = e.getFile(id, c.what, revalidate(now)); status != http.StatusNotModified {
				t.Errorf("unchanged after the tree was built: %d", status)
			}
			// a range of the old version is not continued with bytes of the new one
			for etag, want := range map[string]int{now.Get("ETag"): http.StatusPartialContent, first.Get("ETag"): http.StatusOK} {
				if status, _, _ = e.getFile(id, c.what, map[string]string{"Range": "bytes=6-6", "If-Range": etag}); status != want {
					t.Errorf("If-Range %s: %d, want %d", etag, status, want)
				}
			}
		})
	}
}

// The ETag works through a proxy that compresses (it makes the ETag weak), other origins may
// read it, and ranges, the date alone and a missing file answer as before
func TestResourceContentHeaders(t *testing.T) {
	e := newSyncEnv(t)
	const rel = "guide/image.png"
	id := e.docID(rel)
	full := e.readFile(rel)
	status, h, body := e.getFile(id, "content", map[string]string{"Origin": "https://wiki.example.com", "Accept-Encoding": "gzip"})
	etag := h.Get("ETag")
	if status != http.StatusOK || body != full || len(etag) < 3 || etag[0] != '"' || h.Get("Content-Encoding") != "" ||
		h.Get("Cache-Control") != "no-cache" || h.Get("Last-Modified") != e.lastModified(rel) {
		t.Errorf("answer %d %v", status, h)
	}
	if exposed := h.Get("Access-Control-Expose-Headers"); !strings.Contains(exposed, "ETag") {
		t.Errorf("exposed headers %q", exposed)
	}
	for name, c := range map[string]struct {
		header map[string]string
		status int
		body   string
	}{
		"weak":          {map[string]string{"If-None-Match": "W/" + etag}, http.StatusNotModified, ""},
		"other":         {map[string]string{"If-None-Match": `"other"`}, http.StatusOK, full},
		"date alone":    {map[string]string{"If-Modified-Since": h.Get("Last-Modified")}, http.StatusNotModified, ""},
		"range":         {map[string]string{"Range": "bytes=1-2"}, http.StatusPartialContent, full[1:3]},
		"range of ETag": {map[string]string{"Range": "bytes=1-2", "If-Range": etag}, http.StatusPartialContent, full[1:3]},
	} {
		if status, _, body := e.getFile(id, "content", c.header); status != c.status || body != c.body {
			t.Errorf("%s: %d %q, want %d %q", name, status, body, c.status, c.body)
		}
	}
	if err := os.Remove(filepath.Join(e.tm.RootPath(), filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
	if status, h, _ := e.getFile(id, "content", nil); status != http.StatusNotFound || h.Get("ETag") != "" {
		t.Errorf("deleted outside: %d, ETag %q", status, h.Get("ETag"))
	}
}

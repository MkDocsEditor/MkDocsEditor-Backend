package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
)

// newReservationID makes a reservation id as clients do: a random UUID v4 in canonical form
func newReservationID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fileItem is the registration of a file with its bytes
func fileItem(id string, path string, data []byte, documents ...reservations.DocumentLink) reservations.Item {
	return reservations.Item{ReservationID: id, Type: wiki.TypeResource, Path: path, SHA256: sha256Hex(data),
		Size: int64(len(data)), MimeType: "image/png", Mode: reservations.ModeCreate, Documents: documents}
}

// register sends POST /reservations/ and returns the results; the status must be 200
func (e *syncEnv) register(user string, items ...reservations.Item) []*ReservationResult {
	e.t.Helper()
	rec := e.registerRaw(user, reservations.RegisterRequest{Device: "Pixel 8", Items: items})
	if rec.Code != http.StatusOK {
		e.t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var res ReservationsResponse
	if err := json.Unmarshal(rec.bytes(), &res); err != nil {
		e.t.Fatal(err)
	}
	if len(res.Results) != len(items) {
		e.t.Fatalf("%d results for %d items", len(res.Results), len(items))
	}
	return res.Results
}

func (e *syncEnv) registerRaw(user string, body any) *httpRecorder {
	e.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.doBody(http.MethodPost, "/reservations/", user, string(data))
}

// putContent sends PUT /reservations/{id}/content/; contentRange "" sends the whole file
func (e *syncEnv) putContent(user string, id string, contentRange string, data []byte) (*httpRecorder, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPut, e.http.URL+APIPrefix+"/reservations/"+id+"/content/", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Authorization", authHeader(e.t, e.authn, user, testPasswords[user]))
	if contentRange != "" {
		req.Header.Set("Content-Range", contentRange)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	r := &httpRecorder{Code: resp.StatusCode}
	_, _ = r.Body.ReadFrom(resp.Body)
	return r, resp.Header.Get(headerReservationReceived)
}

// upload sends the whole file of a reservation; it must complete
func (e *syncEnv) upload(user string, id string, data []byte) {
	e.t.Helper()
	if rec, _ := e.putContent(user, id, "", data); rec.Code != http.StatusCreated {
		e.t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
}

// listReservations returns GET /reservations/
func (e *syncEnv) listReservations(user string) []*ReservationEntry {
	e.t.Helper()
	rec := e.doBody(http.MethodGet, "/reservations/", user, "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var list ReservationList
	if err := json.Unmarshal(rec.bytes(), &list); err != nil {
		e.t.Fatal(err)
	}
	return list.Reservations
}

func (e *syncEnv) reservation(user string, id string) *ReservationEntry {
	e.t.Helper()
	for _, r := range e.listReservations(user) {
		if r.ReservationID == id {
			return r
		}
	}
	return nil
}

func (e *syncEnv) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(e.project, "docs", filepath.FromSlash(rel)))
	return err == nil
}

// errorReason returns details.reason of an error answer
func errorReason(t *testing.T, rec *httpRecorder) string {
	t.Helper()
	var er ErrorResult
	if err := json.Unmarshal(rec.bytes(), &er); err != nil {
		t.Fatalf("error answer %q: %v", rec.Body.String(), err)
	}
	reason, _ := er.Details["reason"].(string)
	return reason
}

// existsAnswer checks a 409 exists answer: its details.path, and details.reserved true exactly
// when reserved
func existsAnswer(t *testing.T, what string, rec *httpRecorder, wantPath string, reserved bool) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Errorf("%s = %d %s, want 409", what, rec.Code, rec.Body.String())
		return
	}
	var er ErrorResult
	if err := json.Unmarshal(rec.bytes(), &er); err != nil {
		t.Fatalf("%s: error answer %q: %v", what, rec.Body.String(), err)
	}
	flag, present := er.Details["reserved"]
	if er.Details["reason"] != collab.MoveReasonExists || er.Details["path"] != wantPath ||
		reserved && flag != true || !reserved && present {
		t.Errorf("%s: details %v, want path %s and reserved %v", what, er.Details, wantPath, reserved)
	}
}

// The reservations need a login; the MCP upload URL below /uploads/ still works without one
func TestReservationsNeedLogin(t *testing.T) {
	e := newSyncEnv(t)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequest(method, e.http.URL+APIPrefix+"/reservations/", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s /reservations/ without login = %d, want 401", method, resp.StatusCode)
		}
	}
	// no 401: the secret in the URL is the credential
	req, _ := http.NewRequest(http.MethodPut, e.http.URL+APIPrefix+EndpointPathUpload+"unknown", strings.NewReader("x"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("PUT of an unknown upload URL = %d, want 404", resp.StatusCode)
	}

	// readers see the list, but cannot register
	if list := e.listReservations("carol"); len(list) != 0 {
		t.Errorf("list = %v", list)
	}
	data := []byte("png")
	if rec := e.registerRaw("carol", reservations.RegisterRequest{Items: []reservations.Item{fileItem(newReservationID(t), "a.png", data)}}); rec.Code != http.StatusForbidden {
		t.Errorf("reader registers: %d", rec.Code)
	}
}

// A file in chunks: registered, resumed, done; a lost answer is answered again
func TestReservationChunkedUpload(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{})
	data := bytes.Repeat([]byte("0123456789"), 1000)
	id := newReservationID(t)

	res := e.register("bob", fileItem(id, "garten/bilder/beet-3fa2.png", data))[0]
	if res.State != reservations.StateRegistered || res.Path != "garten/bilder/beet-3fa2.png" || res.Renamed || res.Received == nil || *res.Received != 0 {
		t.Fatalf("registration = %+v", res)
	}
	if res.ID != e.docID("garten/bilder/beet-3fa2.png") {
		t.Errorf("id = %s", res.ID)
	}
	// the missing folders are created at once
	if e.tm.GetSection(e.docID("garten/bilder")) == nil {
		t.Error("the folder garten/bilder is not in the tree")
	}
	// the resource answers 404 until it is done
	if rec := e.doBody(http.MethodGet, "/resource/"+res.ID+"/content/", "bob", ""); rec.Code != http.StatusNotFound {
		t.Errorf("content before done: %d", rec.Code)
	}

	rec, received := e.putContent("bob", id, fmt.Sprintf("bytes 0-3999/%d", len(data)), data[:4000])
	if rec.Code != http.StatusNoContent || received != "4000" {
		t.Fatalf("first chunk: %d %q %s", rec.Code, received, rec.Body.String())
	}
	if r := e.reservation("alice", id); r == nil || r.State != reservations.StateReceiving || r.Received != 4000 || r.Uploader.DisplayName != "bob" || r.Device != "Pixel 8" {
		t.Errorf("list entry = %+v", r)
	}

	// resume: a repeated registration and HEAD tell where to continue
	if res = e.register("bob", fileItem(id, "garten/bilder/beet-3fa2.png", data))[0]; res.Received == nil || *res.Received != 4000 {
		t.Errorf("repeated registration = %+v", res)
	}
	head := e.doBody(http.MethodHead, "/reservations/"+id+"/", "bob", "")
	if head.Code != http.StatusOK {
		t.Errorf("HEAD = %d", head.Code)
	}
	// a chunk that does not start at the offset, another total, bytes beyond the size
	if rec, _ = e.putContent("bob", id, fmt.Sprintf("bytes 0-999/%d", len(data)), data[:1000]); rec.Code != http.StatusConflict || errorReason(t, rec) != reservations.ConflictOffset {
		t.Errorf("wrong offset: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ = e.putContent("bob", id, "bytes 4000-4999/99999", data[4000:5000]); rec.Code != http.StatusConflict || errorReason(t, rec) != reservations.ConflictSize {
		t.Errorf("wrong total: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ = e.putContent("bob", id, fmt.Sprintf("bytes 4000-4999/%d", len(data)), data[4000:6000]); rec.Code != http.StatusConflict {
		t.Errorf("body beyond the range: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ = e.putContent("alice", id, fmt.Sprintf("bytes 5000-5999/%d", len(data)), data[5000:6000]); rec.Code != http.StatusForbidden {
		t.Errorf("PUT of another account: %d", rec.Code)
	}

	// the last chunk: 201 with the resource, committed with the uploader as author
	rec, received = e.putContent("bob", id, fmt.Sprintf("bytes 5000-%d/%d", len(data)-1, len(data)), data[5000:])
	if rec.Code != http.StatusCreated || received != fmt.Sprint(len(data)) {
		t.Fatalf("last chunk: %d %q %s", rec.Code, received, rec.Body.String())
	}
	var resource wiki.Resource
	if err := json.Unmarshal(rec.bytes(), &resource); err != nil || resource.RelPath != "garten/bilder/beet-3fa2.png" || resource.Filesize != int64(len(data)) {
		t.Fatalf("resource = %+v, %v", resource, err)
	}
	if e.readFile("garten/bilder/beet-3fa2.png") != string(data) {
		t.Error("the file content differs")
	}
	if got := e.commits()[0]; got != "Upload garten/bilder/beet-3fa2.png" {
		t.Errorf("commit = %q", got)
	}
	if author := strings.TrimSpace(e.git0("log", "-1", "--format=%an")); author != "bob" {
		t.Errorf("author = %q", author)
	}
	if r := e.reservation("bob", id); r == nil || r.State != reservations.StateDone {
		t.Errorf("list entry after done = %+v", r)
	}

	// a lost answer: the registration and the PUT answer done
	if res = e.register("bob", fileItem(id, "garten/bilder/beet-3fa2.png", data))[0]; res.State != reservations.StateDone || res.Resource == nil || res.ID != resource.ID {
		t.Errorf("registration after done = %+v", res)
	}
	if rec, _ = e.putContent("bob", id, fmt.Sprintf("bytes 5000-%d/%d", len(data)-1, len(data)), data[5000:]); rec.Code != http.StatusOK {
		t.Errorf("PUT after done: %d %s", rec.Code, rec.Body.String())
	}
	// other bytes for a done reservation reject the item; the reservation stays done
	other := fileItem(id, "garten/bilder/beet-3fa2.png", []byte("other"))
	if res := e.register("bob", other)[0]; res.State != reservations.StateRejected || res.Reason != reservations.ReasonChanged {
		t.Errorf("changed bytes after done: %+v", res)
	}
	if r := e.reservation("bob", id); r == nil || r.State != reservations.StateDone {
		t.Errorf("after the changed registration: %+v", r)
	}
}

// The whole file in one request; a wrong sha256 drops the bytes; concurrent PUTs are serialised
func TestReservationHashMismatchAndConcurrentPuts(t *testing.T) {
	e := newSyncEnv(t)
	data := bytes.Repeat([]byte("abc"), 10000)
	id := newReservationID(t)
	e.register("bob", fileItem(id, "x.bin", data))

	wrong := bytes.Repeat([]byte("abx"), 10000)
	rec, received := e.putContent("bob", id, "", wrong)
	if rec.Code != http.StatusUnprocessableEntity || errorReason(t, rec) != reservations.ReasonHashMismatch || received != "0" {
		t.Fatalf("hash mismatch: %d %q %s", rec.Code, received, rec.Body.String())
	}
	if e.exists("x.bin") {
		t.Error("a file with a wrong hash was written")
	}

	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Go(func() {
			r, _ := e.putContent("bob", id, fmt.Sprintf("bytes 0-14999/%d", len(data)), data[:15000])
			codes[i] = r.Code
		})
	}
	wg.Wait()
	slices.Sort(codes)
	if codes[0] != http.StatusNoContent || codes[1] != http.StatusConflict {
		t.Errorf("concurrent PUTs = %v, want one 204 and one 409", codes)
	}
	if rec, _ = e.putContent("bob", id, fmt.Sprintf("bytes 15000-%d/%d", len(data)-1, len(data)), data[15000:]); rec.Code != http.StatusCreated {
		t.Fatalf("last chunk: %d %s", rec.Code, rec.Body.String())
	}
	if e.readFile("x.bin") != string(data) {
		t.Error("content differs")
	}
}

// The same file at the requested path is done at once; another registration of the same bytes
// gets its own name; a taken name gets -2
func TestReservationSameFileAndTakenNames(t *testing.T) {
	e := newSyncEnv(t)
	existing := []byte(e.readFile("guide/image.png"))

	same := e.register("bob", fileItem(newReservationID(t), "guide/image.png", existing))[0]
	if same.State != reservations.StateDone || same.Path != "guide/image.png" || same.Resource == nil || same.Renamed {
		t.Errorf("same file = %+v", same)
	}

	data := []byte("new picture")
	first := e.register("bob", fileItem(newReservationID(t), "guide/pic.png", data))[0]
	second := e.register("alice", fileItem(newReservationID(t), "guide/pic.png", data))[0]
	if first.Path != "guide/pic.png" || second.Path != "guide/pic-2.png" || !second.Renamed {
		t.Errorf("same bytes twice: %s, %s (renamed %v)", first.Path, second.Path, second.Renamed)
	}
	taken := e.register("bob", fileItem(newReservationID(t), "guide/image.png", data))[0]
	if taken.Path != "guide/image-2.png" || !taken.Renamed || taken.State != reservations.StateRegistered {
		t.Errorf("taken name = %+v", taken)
	}
}

// Rejections: names, size, pages, actors, ids and the limits of an account
func TestReservationRejections(t *testing.T) {
	e := newSyncEnv(t, func(c *configuration.Configuration) { c.Server.MaxUploadBytes = 1000 })
	small := []byte("small")
	cases := map[string]string{
		"../outside.png":          reservations.ReasonInvalidName,
		"guide/.hidden.png":       reservations.ReasonInvalidName,
		"guide/page.md":           reservations.ReasonInvalidName,
		"/absolute.png":           reservations.ReasonInvalidName,
		"guide//double.png":       reservations.ReasonInvalidName,
		"blacklisted/x.png":       reservations.ReasonBlocked,
		"stylesheets/extra.css":   reservations.ReasonBlocked,
		"guide/setup.md/x.png":    reservations.ReasonParentIsFile,
		"guide/image.png/x.png":   reservations.ReasonParentIsFile,
		"guide/image.png/a/b.png": reservations.ReasonParentIsFile,
	}
	for p, reason := range cases {
		res := e.register("bob", fileItem(newReservationID(t), p, small))[0]
		if res.State != reservations.StateRejected || res.Reason != reason {
			t.Errorf("%s: %+v, want %s", p, res, reason)
		}
	}
	big := bytes.Repeat([]byte("x"), 1001)
	if res := e.register("bob", fileItem(newReservationID(t), "big.bin", big))[0]; res.Reason != reservations.ReasonTooLarge {
		t.Errorf("too large: %+v", res)
	}

	// a page that does not exist (any more), an actor of another account
	a := newTestClient(t, e, "alice")
	a.connect(e.docID("index.md"))
	page := reservations.DocumentLink{ID: e.docID("index.md"), Epoch: a.epoch, ActorID: a.actorID, Path: "index.md", Destination: "x.png"}
	if res := e.register("bob", fileItem(newReservationID(t), "foreign.png", small, page))[0]; res.Reason != reservations.ReasonForeignActor {
		t.Errorf("foreign actor: %+v", res)
	}
	gone := reservations.DocumentLink{UUID: "0123456789abcdef0123456789abcdef", ActorID: newTestClient(t, e, "bob").actorID}
	if res := e.register("bob", fileItem(newReservationID(t), "orphan.png", small, gone))[0]; res.Reason != reservations.ReasonPageDeleted {
		t.Errorf("page deleted: %+v", res)
	}
	page.ActorID = newTestClient(t, e, "bob").actorID
	if res := e.register("bob", fileItem(newReservationID(t), "linked.png", small, page, gone))[0]; res.State != reservations.StateRegistered {
		t.Errorf("one page exists: %+v", res)
	}

	// a reservation id that is not a canonical UUID: rejected for this item only
	for _, id := range []string{"../../x", "0B6E0000-0000-4000-8000-000000000000", "0b6e00000000400080000000000000000"} {
		res := e.register("alice", fileItem(id, "y.png", small), fileItem(newReservationID(t), "y.png", small))
		if res[0].Reason != reservations.ReasonInvalid || res[0].Field != "reservationId" || res[0].ReservationID != id ||
			res[1].State != reservations.StateRegistered {
			t.Errorf("reservationId %q: %+v %+v", id, res[0], res[1])
		}
		if e.reservation("alice", id) != nil {
			t.Errorf("reservationId %q was stored", id)
		}
	}
	// a page without its state is rejected on its own
	pageItem := reservations.Item{ReservationID: newReservationID(t), Type: wiki.TypeDocument, Path: "new.md"}
	if res := e.register("alice", pageItem)[0]; res.State != reservations.StateRejected || res.Reason != reservations.ReasonInvalidDocument {
		t.Errorf("page without a state: %+v", res)
	}
	// sizes that no file has
	for _, size := range []int64{0, -1, reservations.MaxDeclaredSize + 1} {
		it := fileItem(newReservationID(t), "z.png", small)
		it.Size = size
		if res := e.register("bob", it)[0]; res.State != reservations.StateRejected || res.Reason != reservations.ReasonInvalid || res.Field != "size" {
			t.Errorf("size %d: %+v", size, res)
		}
	}
	// another account's reservation id: rejected for this item only, alice keeps it
	id := newReservationID(t)
	e.register("alice", fileItem(id, "mine.png", small))
	res := e.register("bob", fileItem(id, "mine.png", small), fileItem(newReservationID(t), "other.png", small))
	if res[0].State != reservations.StateRejected || res[0].Reason != reservations.ReasonForeignReservation || res[1].State != reservations.StateRegistered {
		t.Errorf("another account's reservation id: %+v %+v", res[0], res[1])
	}
	if r := e.reservation("alice", id); r == nil || r.Uploader.DisplayName != "alice" || r.State != reservations.StateRegistered {
		t.Errorf("alice's reservation: %+v", r)
	}
	cancel := e.doBody(http.MethodDelete, "/reservations/"+id+"/", "bob", "")
	if cancel.Code != http.StatusForbidden {
		t.Errorf("cancel by another editor: %d", cancel.Code)
	}
}

// The limits of an account count pending registrations by number and bytes, rejected ones by
// number only
func TestReservationQuota(t *testing.T) {
	e := newSyncEnv(t, func(c *configuration.Configuration) {
		c.Server.MaxUploadBytes = 1000
		c.Server.Reservations.MaxPending = 3
		c.Server.Reservations.MaxPendingBytes = 1500
	})
	small := []byte("small")
	e.register("bob", fileItem(newReservationID(t), "b1.png", small))
	e.register("bob", fileItem(newReservationID(t), "../b2.png", small))
	last := newReservationID(t)
	e.register("bob", fileItem(last, "b3.png", small))
	if res := e.register("bob", fileItem(newReservationID(t), "b4.png", small))[0]; res.Reason != reservations.ReasonQuota {
		t.Errorf("over the count: %+v", res)
	}
	// a repeated registration is no new one
	if res := e.register("bob", fileItem(last, "b3.png", small))[0]; res.State != reservations.StateRegistered {
		t.Errorf("repeated: %+v", res)
	}
	// a cancelled one no longer counts
	if rec := e.doBody(http.MethodDelete, "/reservations/"+last+"/", "bob", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	if res := e.register("bob", fileItem(newReservationID(t), "b5.png", small))[0]; res.State != reservations.StateRegistered {
		t.Errorf("after a cancel: %+v", res)
	}

	a1 := newReservationID(t)
	if res := e.register("alice", fileItem(a1, "a1.bin", bytes.Repeat([]byte("a"), 900)))[0]; res.State != reservations.StateRegistered {
		t.Errorf("alice: %+v", res)
	}
	if res := e.register("alice", fileItem(newReservationID(t), "a2.bin", bytes.Repeat([]byte("b"), 900)))[0]; res.Reason != reservations.ReasonQuota {
		t.Errorf("over the bytes: %+v", res)
	}

	// a file that is too large does not lock alice's account out of uploads: rejected
	// registrations hold no bytes, and huge declared sizes cannot add up
	if rec := e.doBody(http.MethodDelete, "/reservations/"+a1+"/", "alice", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	huge := fileItem(newReservationID(t), "video.mp4", small)
	huge.Size = reservations.MaxDeclaredSize
	for range 2 {
		huge.ReservationID = newReservationID(t)
		if res := e.register("alice", huge)[0]; res.Reason != reservations.ReasonTooLarge {
			t.Errorf("huge: %+v", res)
		}
	}
	if res := e.register("alice", fileItem(newReservationID(t), "tiny.png", small))[0]; res.State != reservations.StateRegistered {
		t.Errorf("after too-large rejections: %+v", res)
	}
}

// Pages and folders have their own limit: rejected ones do not use up the file quota, and one
// above the limit is answered quota without a stored row
func TestReservationQuotaPages(t *testing.T) {
	e := newSyncEnv(t, func(c *configuration.Configuration) {
		c.Server.Reservations.MaxPending = 2
		c.Server.Reservations.MaxPages = 4
	})
	hidden := newReservationID(t)
	results := e.register("bob",
		folderItem(newReservationID(t), "neu"),
		pageItem(newReservationID(t), "neu/seite.md", newClientPage(t, "dd04", "x\n")),
		pageItem(hidden, ".versteckt.md", newClientPage(t, "dd04", "x\n")),
		folderItem(newReservationID(t), ".versteckt"))
	for i, want := range []string{reservations.StateDone, reservations.StateDone, reservations.StateRejected, reservations.StateRejected} {
		if results[i].State != want {
			t.Errorf("item %d: %+v", i, results[i])
		}
	}
	// the files still have their quota
	for _, name := range []string{"eins.png", "zwei.png"} {
		if res := e.register("bob", fileItem(newReservationID(t), name, []byte(name)))[0]; res.State != reservations.StateRegistered {
			t.Errorf("%s after two rejected pages: %+v", name, res)
		}
	}
	// a fifth page or folder is above the limit, and stores nothing
	page, folder := newReservationID(t), newReservationID(t)
	results = e.register("bob",
		pageItem(page, "fuenf.md", newClientPage(t, "dd04", "x\n")),
		folderItem(folder, "fuenf"))
	for i, res := range results {
		if res.State != reservations.StateRejected || res.Reason != reservations.ReasonQuota {
			t.Errorf("item %d above the limit: %+v", i, res)
		}
	}
	if e.exists("fuenf.md") || e.exists("fuenf") || e.reservation("bob", page) != nil || e.reservation("bob", folder) != nil {
		t.Error("something stayed of the registrations above the limit")
	}
	// a stored one registered again adds no row
	if res := e.register("bob", pageItem(hidden, ".versteckt.md", newClientPage(t, "dd04", "x\n")))[0]; res.Reason != reservations.ReasonInvalidName {
		t.Errorf("registered again: %+v", res)
	}
	// another account has its own limit
	if res := e.register("alice", folderItem(newReservationID(t), "fuenf"))[0]; res.State != reservations.StateDone {
		t.Errorf("alice: %+v", res)
	}
}

// Another editor cancels a pending file with its sha256: a device that discards the staged
// files of another account (docs/offline-resources.md section 16)
func TestReservationCancelWithFile(t *testing.T) {
	e := newSyncEnv(t)
	data := []byte("alice's staged file")
	id := newReservationID(t)
	e.register("alice", fileItem(id, "guide/staged.png", data))
	cancel := func(user string, query string) int {
		return e.doBody(http.MethodDelete, "/reservations/"+id+"/"+query, user, "").Code
	}
	if code := cancel("bob", ""); code != http.StatusForbidden {
		t.Errorf("without sha256 = %d", code)
	}
	if code := cancel("bob", "?sha256="+sha256Hex([]byte("other"))); code != http.StatusForbidden {
		t.Errorf("another sha256 = %d", code)
	}
	if code := cancel("bob", "?sha256=ABC"); code != http.StatusBadRequest {
		t.Errorf("malformed sha256 = %d", code)
	}
	if code := cancel("carol", "?sha256="+sha256Hex(data)); code != http.StatusForbidden {
		t.Errorf("a reader = %d", code)
	}
	if r := e.reservation("alice", id); r == nil || r.State != reservations.StateRegistered {
		t.Fatalf("before: %+v", r)
	}
	if code := cancel("bob", "?sha256="+sha256Hex(data)); code != http.StatusNoContent {
		t.Errorf("with the sha256 = %d", code)
	}
	if r := e.reservation("alice", id); r == nil || r.State != reservations.StateCancelled {
		t.Errorf("after: %+v", r)
	}
	if e.doBody(http.MethodPost, "/section/", "bob", `{"parent":"`+e.docID("guide")+`","name":"staged.png"}`).Code != http.StatusOK {
		t.Error("the path is still reserved")
	}

	// only pending files: a rejected registration stays for its uploader
	rejected := newReservationID(t)
	if r := e.register("alice", fileItem(rejected, "guide/x.md", data))[0]; r.State != reservations.StateRejected {
		t.Fatalf("register: %+v", r)
	}
	id = rejected
	if code := cancel("bob", "?sha256="+sha256Hex(data)); code != http.StatusForbidden {
		t.Errorf("a rejected registration = %d", code)
	}
}

// A reservation blocks every other way to create something at its path
func TestReservationBlocksCreation(t *testing.T) {
	e := newSyncEnv(t)
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/new.png", []byte("bytes")))
	guide := e.docID("guide")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "new.png")
	_, _ = fw.Write([]byte("other"))
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.http.URL+APIPrefix+"/resource/"+guide+"/new.png/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", authHeader(t, e.authn, "alice", testPasswords["alice"]))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	upload := &httpRecorder{Code: resp.StatusCode}
	_, _ = upload.Body.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	existsAnswer(t, "POST /resource/ at a reserved path", upload, "guide/new.png", true)
	existsAnswer(t, "POST /section/ at a reserved path",
		e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+guide+`","name":"new.png"}`), "guide/new.png", true)
	existsAnswer(t, "POST /document/ at an existing page",
		e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"`+guide+`","name":"setup"}`), "guide/setup.md", false)
	// the folder the registration created was deleted
	e.register("bob", fileItem(newReservationID(t), "guide/seite.md/bild.png", []byte("bytes")))
	if err := os.Remove(filepath.Join(e.project, "docs", "guide", "seite.md")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	existsAnswer(t, "POST /document/ where a pending file needs its folder",
		e.doBody(http.MethodPost, "/document/", "alice", `{"parent":"`+guide+`","name":"seite"}`), "guide/seite.md", true)
	existsAnswer(t, "POST /section/ at an existing file",
		e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+guide+`","name":"image.png"}`), "guide/image.png", false)
	existsAnswer(t, "rename onto a reserved path",
		e.doBody(http.MethodPut, "/resource/"+e.docID("guide/image.png")+"/", "alice", `{"name":"new.png"}`), "guide/new.png", true)
	existsAnswer(t, "move onto an existing file",
		e.doBody(http.MethodPost, "/move/", "alice", `{"type":"resource","id":"`+e.docID("guide/image.png")+`","parent":"`+wiki.RootSectionID+`","name":"index.md"}`), "index.md", false)
	s := e.mcpSession(e.appToken("alice", "claude", auth.ScopeWrite))
	if out, failed := callTool(t, s, "upload_resource", map[string]any{"path": "guide/new.png", "text": "x"}); !failed {
		t.Errorf("MCP upload at a reserved path: %s", out)
	}
	rec := e.doBody(http.MethodPost, "/move/", "alice", `{"type":"resource","id":"`+e.docID("guide/image.png")+`","name":"new.png"}`)
	existsAnswer(t, "move onto a reserved path", rec, "guide/new.png", true)

	// cancelled by an admin: the path is free again
	if rec = e.doBody(http.MethodDelete, "/reservations/"+id+"/", "alice", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	if r := e.reservation("bob", id); r == nil || r.State != reservations.StateCancelled {
		t.Errorf("after cancel: %+v", r)
	}
	if out, failed := callTool(t, s, "upload_resource", map[string]any{"path": "guide/new.png", "text": "x"}); failed {
		t.Errorf("MCP upload after the cancel: %s", out)
	}
	if rec = e.doBody(http.MethodDelete, "/reservations/"+id+"/", "bob", ""); rec.Code != http.StatusNoContent {
		t.Errorf("second cancel: %d", rec.Code)
	}

	// the folder a pending file needs may be created again after someone deleted it
	e.register("bob", fileItem(newReservationID(t), "guide/needed/x.png", []byte("bytes")))
	if err := os.Remove(filepath.Join(e.project, "docs", "guide", "needed")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if rec = e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+guide+`","name":"needed"}`); rec.Code != http.StatusOK {
		t.Errorf("POST /section/ of a needed folder = %d %s", rec.Code, rec.Body.String())
	}

	// a folder may also be moved there, unless something in it lands on the reserved path; a
	// file may not
	e.register("bob", fileItem(newReservationID(t), "neu/image.png", []byte("bytes")))
	if err := os.Remove(filepath.Join(e.project, "docs", "neu")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	move := func(body string) *httpRecorder { return e.doBody(http.MethodPost, "/move/", "alice", body) }
	existsAnswer(t, "a file onto a needed folder",
		move(`{"type":"resource","id":"`+e.docID("guide/image.png")+`","parent":"`+wiki.RootSectionID+`","name":"neu"}`), "neu", true)
	if rec = move(`{"type":"section","id":"` + guide + `","parent":"` + wiki.RootSectionID + `","name":"neu"}`); rec.Code != http.StatusConflict ||
		errorReason(t, rec) != collab.MoveReasonExists || !strings.Contains(rec.Body.String(), "neu/image.png") {
		t.Errorf("a folder whose image lands on the reserved path = %d %s", rec.Code, rec.Body.String())
	}
	if rec = e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"`+wiki.RootSectionID+`","name":"empty"}`); rec.Code != http.StatusOK {
		t.Fatalf("POST /section/: %d", rec.Code)
	}
	if rec = move(`{"type":"section","id":"` + e.docID("empty") + `","parent":"` + wiki.RootSectionID + `","name":"neu"}`); rec.Code != http.StatusOK {
		t.Errorf("a folder onto a needed folder = %d %s", rec.Code, rec.Body.String())
	}

	// nor may a file inside a moved folder take a folder a pending file needs
	e.register("bob", fileItem(newReservationID(t), "x2/image.png/b.jpg", []byte("bytes")))
	if err := os.RemoveAll(filepath.Join(e.project, "docs", "x2")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	if rec = move(`{"type":"section","id":"` + guide + `","parent":"` + wiki.RootSectionID + `","name":"x2"}`); rec.Code != http.StatusConflict ||
		errorReason(t, rec) != collab.MoveReasonExists || !strings.Contains(rec.Body.String(), "x2/image.png is reserved") {
		t.Errorf("a folder whose file lands on a needed folder = %d %s", rec.Code, rec.Body.String())
	}
}

// A folder move takes the reservations along: new path and id, a redirect, an event
func TestReservationMovesWithItsFolder(t *testing.T) {
	e := newSyncEnv(t)
	events := dialEvents(t, e, "alice", false)
	data := []byte("moving picture")
	id := newReservationID(t)
	res := e.register("bob", fileItem(id, "guide/pics/a.png", data))[0]
	eventually(t, "reservations-changed", func() bool { return events.count(collab.MsgReservationsChanged) > 0 })
	before := events.count(collab.MsgReservationsChanged)

	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	r := e.reservation("bob", id)
	if r == nil || r.Path != "Handbuch/pics/a.png" || r.ID != e.docID("Handbuch/pics/a.png") {
		t.Fatalf("after the move: %+v", r)
	}
	eventually(t, "reservations-changed after the move", func() bool { return events.count(collab.MsgReservationsChanged) > before })

	if rec, _ := e.putContent("bob", id, "", data); rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if e.readFile("Handbuch/pics/a.png") != string(data) {
		t.Error("the file is not in the moved folder")
	}
	// the old id redirects to the file now
	rec := e.doBody(http.MethodGet, "/resource/"+res.ID+"/", "bob", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "movedTo") || !strings.Contains(rec.Body.String(), "Handbuch/pics/a.png") {
		t.Errorf("old id: %d %s", rec.Code, rec.Body.String())
	}
}

// A file aimed at a folder that was moved before the registration goes into the moved folder
func TestReservationIntoMovedFolder(t *testing.T) {
	e := newSyncEnv(t)
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	res := e.register("bob", fileItem(newReservationID(t), "guide/offline.png", []byte("offline")))[0]
	if res.Path != "Handbuch/offline.png" || !res.Renamed {
		t.Errorf("registration = %+v", res)
	}
	if e.exists("guide") {
		t.Error("the old folder was created again")
	}
	// a deleted folder is created again
	if rec := e.doBody(http.MethodDelete, "/section/"+e.docID("Handbuch")+"/", "alice", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	res = e.register("bob", fileItem(newReservationID(t), "Handbuch/again.png", []byte("again")))[0]
	if res.Path != "Handbuch/again.png" || !e.exists("Handbuch") {
		t.Errorf("into a deleted folder: %+v", res)
	}
}

// A file that appears at a reserved path outside the server gets the next free name at
// completion; a folder that became a file rejects the upload
func TestReservationCompletionChecksThePathAgain(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{})
	data := []byte("mine")
	id := newReservationID(t)
	e.register("bob", fileItem(id, "guide/late.png", data))
	e.writeFile("guide/late.png", "from git pull")
	rec, _ := e.putContent("bob", id, "", data)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var resource wiki.Resource
	_ = json.Unmarshal(rec.bytes(), &resource)
	if resource.RelPath != "guide/late-2.png" || e.readFile("guide/late.png") != "from git pull" || e.readFile("guide/late-2.png") != "mine" {
		t.Errorf("resource = %+v", resource)
	}
	if r := e.reservation("bob", id); r == nil || r.Path != "guide/late-2.png" {
		t.Errorf("reservation = %+v", r)
	}
	if body := e.git0("log", "-1", "--format=%B"); !strings.Contains(body, "Upload guide/late-2.png") || !strings.Contains(body, "Renamed from guide/late.png") {
		t.Errorf("commit message %q", body)
	}

	id = newReservationID(t)
	e.register("bob", fileItem(id, "neu/x.png", data))
	if err := os.Remove(filepath.Join(e.project, "docs", "neu")); err != nil {
		t.Fatal(err)
	}
	e.writeFile("neu", "a file now")
	rec, _ = e.putContent("bob", id, "", data)
	if rec.Code != http.StatusConflict || errorReason(t, rec) != reservations.ReasonParentIsFile {
		t.Errorf("parent is a file: %d %s", rec.Code, rec.Body.String())
	}
	if r := e.reservation("bob", id); r == nil || r.State != reservations.StateRejected || r.Reason != reservations.ReasonParentIsFile {
		t.Errorf("reservation = %+v", r)
	}
}

// The late fix leaves a link to a reserved path alone, also when the path is the old path of a
// moved item; the broken links mark it as pending
func TestReservationLateFixAndBrokenLinks(t *testing.T) {
	e := newSyncEnv(t)
	b := newTestClient(t, e, "bob")
	b.connect(e.docID("index.md"))
	b.disconnect()

	// Alice renames the image, Bob's new file takes its old path
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeResource, ID: e.docID("guide/image.png"), Name: "renamed.png"})
	data := []byte("bob's new image")
	id := newReservationID(t)
	page := reservations.DocumentLink{ID: e.docID("index.md"), Epoch: b.epoch, ActorID: b.actorID, Path: "index.md", Destination: "guide/image.png"}
	if res := e.register("bob", fileItem(id, "guide/image.png", data, page))[0]; res.Path != "guide/image.png" || res.State != reservations.StateRegistered {
		t.Fatalf("registration = %+v", res)
	}

	b.appendText("Offline: ![Beet](guide/image.png)\n")
	b.connect(e.docID("index.md"))
	want := "# Home\nOffline: ![Beet](guide/image.png)\n"
	eventually(t, "the file", func() bool { return e.readFile("index.md") == want })
	b.settle()
	if got := b.text(); got != want {
		t.Errorf("text = %q, want %q", got, want)
	}

	rec := e.doBody(http.MethodGet, "/references/broken/", "bob", "")
	var broken BrokenReferences
	_ = json.Unmarshal(rec.bytes(), &broken)
	found := false
	for _, r := range broken.Broken {
		if r.Path == "guide/image.png" {
			found = true
			if !r.Pending || r.ReservationState != reservations.StateRegistered || r.MovedTo != nil {
				t.Errorf("broken link = %+v", r.Reference)
			}
		}
	}
	if !found {
		t.Errorf("no broken link to guide/image.png in %s", rec.Body.String())
	}
}

// POST /resource/ refuses files above server.maxUploadBytes
func TestUploadResourceLimit(t *testing.T) {
	e := newSyncEnv(t, func(c *configuration.Configuration) { c.Server.MaxUploadBytes = 1000 })
	post := func(size int) *http.Response {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "f.bin")
		_, _ = fw.Write(bytes.Repeat([]byte("x"), size))
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, e.http.URL+APIPrefix+"/resource/"+wiki.RootSectionID+fmt.Sprintf("/f%d.bin/", size), &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", authHeader(t, e.authn, "bob", testPasswords["bob"]))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for size, want := range map[int]int{1000: http.StatusOK, 1001: http.StatusRequestEntityTooLarge, 3 << 20: http.StatusRequestEntityTooLarge} {
		resp := post(size)
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%d bytes: %d %s", size, resp.StatusCode, b)
		}
		if want == http.StatusRequestEntityTooLarge && !strings.Contains(string(b), `"maxBytes": 1000`) {
			t.Errorf("%d bytes: %s", size, b)
		}
	}
}

// The reservations survive a restart, with their received bytes
func TestReservationSurvivesRestart(t *testing.T) {
	e := newSyncEnv(t)
	data := bytes.Repeat([]byte("r"), 3000)
	id := newReservationID(t)
	e.register("bob", fileItem(id, "restart.bin", data))
	if rec, _ := e.putContent("bob", id, "bytes 0-999/3000", data[:1000]); rec.Code != http.StatusNoContent {
		t.Fatalf("chunk: %d", rec.Code)
	}
	e.restart()
	if r := e.reservation("bob", id); r == nil || r.Received != 1000 || r.State != reservations.StateReceiving {
		t.Fatalf("after restart: %+v", r)
	}
	if rec := e.doBody(http.MethodPost, "/section/", "alice", `{"parent":"root","name":"restart.bin"}`); rec.Code != http.StatusConflict {
		t.Errorf("the path is free after a restart: %d", rec.Code)
	}
	if rec, _ := e.putContent("bob", id, "bytes 1000-2999/3000", data[1000:]); rec.Code != http.StatusCreated {
		t.Errorf("last chunk: %d %s", rec.Code, rec.Body.String())
	}
}

// Moves rewrite links to files that are still on their way like links to files that are there:
// a page moved alone keeps pointing at the pending file, and so do links into a moved folder
func TestMoveRewritesLinksToPendingFiles(t *testing.T) {
	e := newSyncEnv(t)
	e.writeFile("guide/beete.md", "# Beete\n\n![Beet](bilder/x.png)\n")
	e.writeFile("index.md", "# Home\n\n![Beet](guide/bilder/x.png)\n")
	e.tm.CreateItemTree()
	id := newReservationID(t)
	data := []byte("pending picture")
	e.register("bob", fileItem(id, "guide/bilder/x.png", data))

	// the page alone into another folder
	if err := os.MkdirAll(filepath.Join(e.project, "docs", "haus"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeDocument, ID: e.docID("guide/beete.md"), Parent: e.docID("haus")})
	if got, want := e.serverText("haus/beete.md"), "# Beete\n\n![Beet](../guide/bilder/x.png)\n"; got != want {
		t.Errorf("moved page = %q, want %q", got, want)
	}
	if e.exists("haus/bilder") {
		t.Error("a stray folder was created")
	}

	// the folder of the pending file
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	if got, want := e.serverText("index.md"), "# Home\n\n![Beet](Handbuch/bilder/x.png)\n"; got != want {
		t.Errorf("link into the moved folder = %q, want %q", got, want)
	}
	if got, want := e.serverText("haus/beete.md"), "# Beete\n\n![Beet](../Handbuch/bilder/x.png)\n"; got != want {
		t.Errorf("link of the moved page = %q, want %q", got, want)
	}
	e.upload("bob", id, data)
	if e.readFile("Handbuch/bilder/x.png") != string(data) {
		t.Error("the file is not where the links point")
	}
}

// At completion a taken registered name counts on (beet-2.png becomes beet-3.png); a file that
// is already there with the same bytes (a crash after writing) is committed then
func TestReservationCompletionNamesAndCommits(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{})
	e.writeFile("guide/beet.png", "someone else's")
	e.tm.CreateItemTree()
	data := []byte("mine")
	id := newReservationID(t)
	if res := e.register("bob", fileItem(id, "guide/beet.png", data))[0]; res.Path != "guide/beet-2.png" {
		t.Fatalf("registration = %+v", res)
	}
	e.writeFile("guide/beet-2.png", "from git pull")
	e.upload("bob", id, data)
	if r := e.reservation("bob", id); r == nil || r.Path != "guide/beet-3.png" {
		t.Errorf("reservation = %+v", r)
	}

	id = newReservationID(t)
	e.register("bob", fileItem(id, "guide/crash.png", data))
	e.writeFile("guide/crash.png", string(data))
	e.upload("bob", id, data)
	if subject := strings.TrimSpace(e.git0("log", "-1", "--format=%s", "--", "docs/guide/crash.png")); subject != "Upload guide/crash.png" {
		t.Errorf("commit of a file that was there = %q", subject)
	}

	// the folder was moved: the commit says so, not that the name was taken
	e.postMove("alice", collab.MoveRequest{Type: wiki.TypeSection, ID: e.docID("guide"), Parent: wiki.RootSectionID, Name: "Handbuch"})
	id = newReservationID(t)
	e.register("bob", fileItem(id, "guide/moved.png", data))
	e.upload("bob", id, data)
	if body := e.git0("log", "-1", "--format=%B"); !strings.Contains(body, "Requested as guide/moved.png: its folder was moved.") {
		t.Errorf("commit message %q", body)
	}
}

// A malformed item is rejected on its own with invalid and the field, and nothing of it is
// stored: the other items of the call are registered. Only a call with too many items or a body
// that is no JSON answers 400.
func TestReservationInvalidItems(t *testing.T) {
	e := newSyncEnv(t)
	small := []byte("small")
	with := func(f func(it *reservations.Item)) reservations.Item {
		it := fileItem(newReservationID(t), "ok.png", small)
		f(&it)
		return it
	}
	valid := newReservationID(t)
	// registered and pending before; a malformed retry leaves it as it was
	pending := newReservationID(t)
	e.register("bob", fileItem(pending, "wartet.png", small))
	before := e.reservation("bob", pending)
	longID := "a" + strings.Repeat("ü", 100)
	badPage := pageItem(newReservationID(t), "kaputt.md", newClientPage(t, "dd04", "x\n"))
	badPage.Documents = []reservations.DocumentLink{{UUID: "x", ActorID: "not an actor", Path: "index.md", Destination: "y.png"}}
	naming := fileItem(newReservationID(t), "named.png", small, reservations.DocumentLink{UUID: badPage.ReservationID,
		ActorID: newTestClient(t, e, "bob").actorID, Path: "kaputt.md", Destination: "named.png"})
	items := []reservations.Item{
		with(func(it *reservations.Item) { it.Size = 0 }),
		with(func(it *reservations.Item) { it.Path = strings.Repeat("a", 4097) }),
		with(func(it *reservations.Item) { it.MimeType = "image/png\n" }),
		with(func(it *reservations.Item) { it.SHA256 = "ABC" }),
		with(func(it *reservations.Item) { it.Type = "video" }),
		with(func(it *reservations.Item) { it.Mode = "append" }),
		with(func(it *reservations.Item) {
			it.Documents = []reservations.DocumentLink{{UUID: "u", ActorID: "", Path: "index.md", Destination: "ok.png"}}
		}),
		with(func(it *reservations.Item) { it.Base = &reservations.Base{SHA256: strings.Repeat("a", 64)} }),
		with(func(it *reservations.Item) { it.Mode = reservations.ModeReplace }),
		with(func(it *reservations.Item) { it.ReservationID = longID }),
		func() reservations.Item {
			it := fileItem(pending, "anders.png", small)
			it.Size = 0
			return it
		}(),
		badPage,
		naming,
		fileItem(valid, "gut.png", small),
	}
	want := []struct{ reason, field string }{
		{reservations.ReasonInvalid, "size"},
		{reservations.ReasonInvalid, "path"},
		{reservations.ReasonInvalid, "mimeType"},
		{reservations.ReasonInvalid, "sha256"},
		{reservations.ReasonInvalid, "type"},
		{reservations.ReasonInvalid, "mode"},
		{reservations.ReasonInvalid, "documents[0].actorId"},
		{reservations.ReasonInvalid, "base"},
		{reservations.ReasonInvalid, "base.sha256"},
		{reservations.ReasonInvalid, "reservationId"},
		{reservations.ReasonInvalid, "size"},
		{reservations.ReasonInvalid, "documents[0].actorId"},
		{reservations.ReasonPageRejected, ""},
		{"", ""},
	}
	results := e.register("bob", items...)
	for i, r := range results {
		id := items[i].ReservationID
		if id == longID {
			// echoed cut to 64 bytes, at a character
			id = "a" + strings.Repeat("ü", 31)
		}
		if r.Reason != want[i].reason || r.Field != want[i].field || r.ReservationID != id {
			t.Errorf("item %d: %+v, want %s %s", i, r.Result, want[i].reason, want[i].field)
		}
		if want[i].reason == reservations.ReasonInvalid && r.Message == "" {
			t.Errorf("item %d has no message", i)
		}
	}
	if r := e.reservation("bob", pending); r == nil || r.Path != before.Path || r.Size != before.Size ||
		r.State != before.State || !r.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the malformed retry changed the pending reservation: %+v, was %+v", r, before)
	}
	if r := e.reservation("bob", valid); r == nil || r.State != reservations.StateRegistered {
		t.Errorf("the valid item: %+v", r)
	}
	if n := len(e.listReservations("bob")); n != 3 {
		t.Errorf("%d reservations stored, want 3 (wartet.png, the page-rejected file, gut.png)", n)
	}
	if e.exists("kaputt.md") {
		t.Error("the malformed page was created")
	}

	// still 400: too many items, a body that is no JSON, a reservationId twice (a client bug);
	// nothing of the call is registered
	dup := newReservationID(t)
	if rec := e.registerRaw("bob", reservations.RegisterRequest{Items: []reservations.Item{
		fileItem(newReservationID(t), "vorher.png", small), fileItem(dup, "eins.png", small), fileItem(dup, "zwei.png", small),
	}}); rec.Code != http.StatusBadRequest {
		t.Errorf("a reservationId twice: %d", rec.Code)
	}
	if n := len(e.listReservations("bob")); n != 3 {
		t.Errorf("%d reservations stored after the 400", n)
	}
	many := make([]reservations.Item, reservations.MaxItems+1)
	for i := range many {
		many[i] = fileItem(newReservationID(t), "viele.png", small)
	}
	if rec := e.registerRaw("bob", reservations.RegisterRequest{Items: many}); rec.Code != http.StatusBadRequest {
		t.Errorf("too many items: %d", rec.Code)
	}
	if rec := e.doBody(http.MethodPost, "/reservations/", "bob", `{"items": [`); rec.Code != http.StatusBadRequest {
		t.Errorf("no JSON: %d", rec.Code)
	}
}

// Another account's reservation id answers 403 with the reason foreign-reservation on PUT, HEAD
// and DELETE, so the client stages the file again with a new id; it learns nothing of the bytes
func TestReservationForeignID(t *testing.T) {
	e := newSyncEnv(t)
	data := []byte("alice's file")
	id := newReservationID(t)
	e.register("alice", fileItem(id, "alices.png", data))
	if _, err := e.rs.reservations.Receive(e.authn.UserByUsername("alice").ID, id,
		&reservations.Range{First: 0, Last: 3, Total: int64(len(data))}, bytes.NewReader(data[:4])); err != nil {
		t.Fatal(err)
	}

	rec, received := e.putContent("bob", id, "", data)
	if rec.Code != http.StatusForbidden || recDetails(t, rec)["reason"] != reservations.ReasonForeignReservation || received != "" {
		t.Errorf("PUT: %d %s, Reservation-Received %q", rec.Code, rec.Body.String(), received)
	}

	req, _ := http.NewRequest(http.MethodHead, e.http.URL+APIPrefix+"/reservations/"+id+"/", nil)
	req.Header.Set("Authorization", authHeader(t, e.authn, "bob", testPasswords["bob"]))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Reservation-Reason") != reservations.ReasonForeignReservation ||
		resp.Header.Get(headerReservationReceived) != "" {
		t.Errorf("HEAD: %d %v", resp.StatusCode, resp.Header)
	}

	del := e.doBody(http.MethodDelete, "/reservations/"+id+"/", "bob", "")
	if del.Code != http.StatusForbidden || recDetails(t, del)["reason"] != reservations.ReasonForeignReservation {
		t.Errorf("DELETE: %d %s", del.Code, del.Body.String())
	}

	// the uploader still gets her numbers
	req.Header.Set("Authorization", authHeader(t, e.authn, "alice", testPasswords["alice"]))
	if resp, err = http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(headerReservationReceived) != "4" {
		t.Errorf("HEAD of the uploader: %d %v", resp.StatusCode, resp.Header)
	}

	// an admin (alice) may check another account's reservation, as she may cancel it, but not
	// upload to it
	bobs := newReservationID(t)
	e.register("bob", fileItem(bobs, "bobs.png", data))
	adminHead, _ := http.NewRequest(http.MethodHead, e.http.URL+APIPrefix+"/reservations/"+bobs+"/", nil)
	adminHead.Header.Set("Authorization", authHeader(t, e.authn, "alice", testPasswords["alice"]))
	if resp, err = http.DefaultClient.Do(adminHead); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get(headerReservationReceived) != "0" {
		t.Errorf("HEAD of an admin: %d %v", resp.StatusCode, resp.Header)
	}
	rec, received = e.putContent("alice", bobs, "", data)
	if rec.Code != http.StatusForbidden || recDetails(t, rec)["reason"] != reservations.ReasonForeignReservation || received != "" {
		t.Errorf("PUT of an admin: %d %s, Reservation-Received %q", rec.Code, rec.Body.String(), received)
	}
}

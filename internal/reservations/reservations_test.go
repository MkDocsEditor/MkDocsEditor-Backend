package reservations

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/references"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki/wikitest"
)

// fakeCollab is a sync server without documents and moves
type fakeCollab struct {
	mu      sync.Mutex
	actors  map[string]string
	changed int
	// pages maps state uuids to paths
	pages map[string]string
	// moving maps state uuids to the paths of successive lookups: a page that moves meanwhile
	moving map[string][]string
	// scheduled are the pages the rename worker was asked to look at
	scheduled []string
	// adoptions counts the calls of AdoptLocked
	adoptions int
}

func (f *fakeCollab) BindActor(actorID string, accountID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if owner, ok := f.actors[actorID]; ok && owner != accountID {
		return collab.ErrForeignActor
	}
	f.actors[actorID] = accountID
	return nil
}

func (f *fakeCollab) ActorOwner(actorID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.actors[actorID]
}

func (f *fakeCollab) DocumentPathByUUID(uuid string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if paths := f.moving[uuid]; len(paths) > 0 {
		if len(paths) > 1 {
			f.moving[uuid] = paths[1:]
		}
		return paths[0], true
	}
	p, ok := f.pages[uuid]
	return p, ok
}

// DocumentByID finds a page of the fake by its id, which is the uuid of its state
func (f *fakeCollab) DocumentByID(id string) (string, string, bool) {
	p, ok := f.DocumentPathByUUID(id)
	return p, id, ok
}
func (f *fakeCollab) ScheduleRenames(pageUUID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scheduled = append(f.scheduled, pageUUID)
}
func (f *fakeCollab) MovedFrom(string) (*references.ItemRef, bool) {
	return nil, false
}

func (f *fakeCollab) LockSync() func()           { return func() {} }
func (f *fakeCollab) UUIDExists(string) bool     { return false }
func (f *fakeCollab) PageBusyLocked(string) bool { return false }
func (f *fakeCollab) StateByUUID(uuid string) (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.pages[uuid]
	return p, "", ok
}
func (f *fakeCollab) AdoptLocked(*collab.ClientDocument, string, string, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.adoptions++
	return "", errors.New("the fake adopts no pages")
}
func (f *fakeCollab) RecoverAdoptionLocked(string, string) (*collab.Adoption, bool, error) {
	return nil, false, nil
}
func (f *fakeCollab) FinishAdoption(string, string) {}

func (f *fakeCollab) ReservationsChanged() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changed++
}

type testEnv struct {
	t        *testing.T
	project  string
	stateDir string
	tm       *wiki.TreeManager
	sync     *fakeCollab
	// clock is set with setClock: the cleanup worker of the manager reads it too
	clockMu sync.Mutex
	clock   time.Time
	m       *Manager
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	project := wikitest.New(t)
	tm := wikitest.NewTreeManager(t)
	e := &testEnv{t: t, project: project, stateDir: filepath.Join(project, ".state"),
		tm: tm, sync: &fakeCollab{actors: map[string]string{}},
		clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	e.open()
	t.Cleanup(func() { e.m.Close() })
	return e
}

func (e *testEnv) open() {
	e.t.Helper()
	m, err := open(e.stateDir, e.tm, e.sync, Config{PendingDays: 30}, e.now)
	if err != nil {
		e.t.Fatal(err)
	}
	e.m = m
}

// now is the clock of the manager
func (e *testEnv) now() time.Time {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	return e.clock
}

func (e *testEnv) setClock(at time.Time) {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	e.clock = at
}

// moveFolder moves a folder like the move engine: on disk, in the registry and the reservations
func (e *testEnv) moveFolder(from string, to string) {
	e.t.Helper()
	op, err := e.tm.Registry().BeginMove(wiki.TypeSection, from, to, "alice")
	if err != nil {
		e.t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(e.project, "docs", from), filepath.Join(e.project, "docs", to)); err != nil {
		e.t.Fatal(err)
	}
	if err = e.tm.Registry().Apply(op); err != nil {
		e.t.Fatal(err)
	}
	e.m.Move(from, to)
	e.tm.Registry().Done(op)
	e.tm.CreateItemTree()
}

func (e *testEnv) reopen() {
	e.t.Helper()
	e.m.Close()
	e.open()
}

func hashOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (e *testEnv) register(account string, id string, p string, data []byte) *Result {
	e.t.Helper()
	res, err := e.m.Register(account, &RegisterRequest{Items: []Item{{ReservationID: id, Type: wiki.TypeResource, Path: p, SHA256: hashOf(data), Size: int64(len(data))}}})
	if err != nil {
		e.t.Fatal(err)
	}
	return res[0]
}

const (
	id1 = "0b6e0000-0000-4000-8000-000000000001"
	id2 = "0b6e0000-0000-4000-8000-000000000002"
	id3 = "0b6e0000-0000-4000-8000-000000000003"
	id4 = "0b6e0000-0000-4000-8000-000000000004"
)

func TestParseContentRange(t *testing.T) {
	for h, want := range map[string]*Range{
		"bytes 0-99/100":    {0, 99, 100},
		"bytes 100-149/150": {100, 149, 150},
		"bytes 5-4/10":      nil,
		"bytes 0-10/10":     nil,
		"bytes */10":        nil,
		"bytes=0-9/10":      nil,
		"bytes -1-9/10":     nil,
		"":                  nil,
	} {
		got, err := ParseContentRange(h)
		if want == nil {
			if err == nil {
				t.Errorf("%q: no error", h)
			}
			continue
		}
		if err != nil || *got != *want {
			t.Errorf("%q = %+v, %v", h, got, err)
		}
	}
}

func TestValidReservationID(t *testing.T) {
	for id, want := range map[string]bool{
		id1:                                    true,
		"0B6E0000-0000-4000-8000-000000000001": false,
		"0b6e000000004000800000000000000a":     false,
		"../../x":                              false,
		"0b6e0000-0000-4000-8000-00000000001":  false,
		"":                                     false,
	} {
		if got := ValidReservationID(id); got != want {
			t.Errorf("%q = %v", id, got)
		}
	}
}

func TestSplitNameAndDevice(t *testing.T) {
	for name, want := range map[string][2]string{
		"beet.jpg":    {"beet", ".jpg"},
		"a.tar.gz":    {"a.tar", ".gz"},
		"README":      {"README", ""},
		"beet-3fa2.p": {"beet-3fa2", ".p"},
	} {
		if stem, ext := splitName(name); stem != want[0] || ext != want[1] {
			t.Errorf("%q = %q %q", name, stem, ext)
		}
	}
	if got := cleanDevice("  Pixel\n8\x00 "); got != "Pixel 8" {
		t.Errorf("device = %q", got)
	}
	if got := cleanDevice(strings.Repeat("ä", 70)); got != strings.Repeat("ä", 64) {
		t.Errorf("long device = %q", got)
	}
}

// Registrations without activity expire after pendingDays: the bytes go, the path is free, the
// list shows them for a day; old rows go after the retention
func TestExpiryAndRetention(t *testing.T) {
	e := newTestEnv(t)
	data := []byte("some bytes")
	e.register("bob", id1, "a.png", data)
	e.register("bob", id2, "b.png", data)
	if _, err := e.m.Receive("bob", id1, &Range{First: 0, Last: 3, Total: int64(len(data))}, strings.NewReader("some")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Receive("bob", id2, nil, strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}

	e.setClock(e.clock.Add(29 * 24 * time.Hour))
	e.m.cleanup()
	if !e.m.IsReserved("a.png") {
		t.Fatal("expired too early")
	}
	e.setClock(e.clock.Add(24 * time.Hour))
	e.m.cleanup()
	if e.m.IsReserved("a.png") || e.m.Blocks("a.png") {
		t.Error("an expired reservation still holds its path")
	}
	if _, err := os.Stat(partPath(t, e.m, id1)); !os.IsNotExist(err) {
		t.Errorf("the partial file is still there: %v", err)
	}
	states := map[string]string{}
	for _, r := range e.m.List() {
		states[r.ReservationID] = r.State
	}
	if states[id1] != StateExpired || states[id2] != "" {
		t.Errorf("list = %v", states)
	}
	// a late retry registers again with the same id
	if res := e.register("bob", id1, "a.png", data); res.State != StateRegistered || res.Path != "a.png" {
		t.Errorf("registration after expiry = %+v", res)
	}
	// the done one is answered for 90 days
	e.setClock(e.clock.Add(59 * 24 * time.Hour))
	e.m.cleanup()
	if res := e.register("bob", id2, "b.png", data); res.State != StateDone {
		t.Errorf("done after 89 days = %+v", res)
	}
	e.setClock(e.clock.Add(2 * 24 * time.Hour))
	e.m.cleanup()
	if e.m.get(id2) != nil {
		t.Error("the done row is kept after the retention")
	}
}

// Finished registrations of pages and folders leave the table after 30 days, so they stop
// counting towards maxPages
func TestPageRetention(t *testing.T) {
	e := newTestEnv(t)
	res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeSection, Path: "neu"}}})
	if err != nil || res[0].State != StateDone {
		t.Fatalf("folder: %+v %v", res, err)
	}
	data := []byte("some bytes")
	e.register("bob", id2, "a.png", data)
	if _, err = e.m.Receive("bob", id2, nil, strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	e.setClock(e.clock.Add(PageRetention - time.Hour))
	e.m.cleanup()
	if e.m.get(id1) == nil {
		t.Fatal("the folder row went too early")
	}
	e.setClock(e.clock.Add(2 * time.Hour))
	e.m.cleanup()
	if e.m.get(id1) != nil {
		t.Error("the folder row is kept after 30 days")
	}
	if e.m.get(id2) == nil {
		t.Error("the file row went with it")
	}
}

// On start, partial files without a registration go and the received bytes match the partial
// files
func TestStartupCleanup(t *testing.T) {
	e := newTestEnv(t)
	data := []byte("0123456789")
	e.register("bob", id1, "a.png", data)
	e.register("bob", id2, "b.png", data)
	e.register("bob", id3, "c.png", data)
	for _, id := range []string{id1, id2, id3} {
		if _, err := e.m.Receive("bob", id, &Range{First: 0, Last: 4, Total: 10}, strings.NewReader("01234")); err != nil {
			t.Fatal(err)
		}
	}
	stray := filepath.Join(e.stateDir, partsDir, "0b6e0000-0000-4000-8000-0000000000ff.part")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// id2 lost its partial file, id3 has more bytes than the table knows
	if err := os.Remove(partPath(t, e.m, id2)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(partPath(t, e.m, id3), []byte("0123456"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.reopen()
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Error("the stray partial file is still there")
	}
	for id, want := range map[string]int64{id1: 5, id2: 0, id3: 5} {
		if got, _, err := e.m.Received("bob", false, id); err != nil || got != want {
			t.Errorf("%s: received %d, want %d", id, got, want)
		}
	}
	if r := e.m.get(id2); r.State != StateRegistered {
		t.Errorf("state without a partial file = %s", r.State)
	}
	if info, err := os.Stat(partPath(t, e.m, id3)); err != nil || info.Size() != 5 {
		t.Errorf("partial file of id3: %v %v", info, err)
	}
	// the upload resumes where the table says
	if _, err := e.m.Receive("bob", id3, &Range{First: 5, Last: 9, Total: 10}, strings.NewReader("56789")); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(e.project, "docs", "c.png")); err != nil || string(got) != string(data) {
		t.Errorf("c.png = %q, %v", got, err)
	}
}

// Changed bytes are allowed while nothing was received; foreign actors are refused
func TestRepeatedRegistrationAndActors(t *testing.T) {
	e := newTestEnv(t)
	e.register("bob", id1, "a.png", []byte("first version"))
	if res := e.register("bob", id1, "a.png", []byte("smaller")); res.State != StateRegistered {
		t.Fatalf("re-shrunk = %+v", res)
	}
	if r := e.m.get(id1); r.Size != 7 {
		t.Errorf("size = %d", r.Size)
	}
	if _, err := e.m.Receive("bob", id1, &Range{First: 0, Last: 2, Total: 7}, strings.NewReader("sma")); err != nil {
		t.Fatal(err)
	}
	// another file after bytes: rejected for this item only, the reservation keeps its bytes
	res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{
		{ReservationID: id1, Type: wiki.TypeResource, Path: "a.png", SHA256: hashOf([]byte("x")), Size: 1},
		{ReservationID: id4, Type: wiki.TypeResource, Path: "d.png", SHA256: hashOf([]byte("d")), Size: 1},
	}})
	if err != nil || res[0].State != StateRejected || res[0].Reason != ReasonChanged || res[0].Received == nil || *res[0].Received != 3 {
		t.Errorf("changed after bytes: %+v %v", res, err)
	}
	if err == nil && res[1].State != StateRegistered {
		t.Errorf("the other item: %+v", res[1])
	}
	if r := e.m.get(id1); r.State != StateReceiving || r.Received != 3 || r.Size != 7 {
		t.Errorf("the reservation changed: %+v", r)
	}
	// another account's reservation id: rejected, the reservation stays bob's
	res, err = e.m.Register("alice", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource, Path: "a.png", SHA256: hashOf([]byte("x")), Size: 1}}})
	if err != nil || res[0].Reason != ReasonForeignReservation {
		t.Errorf("foreign reservation: %+v %v", res, err)
	}
	if r := e.m.get(id1); r.AccountID != "bob" || r.State != StateReceiving {
		t.Errorf("the reservation changed: %+v", r)
	}

	e.sync.actors["aa11"] = "alice"
	res, err = e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id2, Type: wiki.TypeResource, Path: "b.png", SHA256: hashOf([]byte("b")), Size: 1,
		Documents: []DocumentLink{{ID: "01234567-89ab-4def-8123-456789abcdef", ActorID: "aa11"}}}}})
	if err != nil || res[0].Reason != ReasonForeignActor {
		t.Errorf("foreign actor: %+v %v", res, err)
	}
	// unbound actors are bound to the registering account
	if _, err = e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id3, Type: wiki.TypeResource, Path: "c.png", SHA256: hashOf([]byte("c")), Size: 1,
		Documents: []DocumentLink{{ID: "01234567-89ab-4def-8123-456789abcdef", ActorID: "bb22"}}}}}); err != nil {
		t.Fatal(err)
	}
	if owner := e.sync.ActorOwner("bb22"); owner != "bob" {
		t.Errorf("owner = %q", owner)
	}
}

// Moves take pending reservations along
func TestMove(t *testing.T) {
	e := newTestEnv(t)
	e.register("bob", id1, "garten/bilder/a.png", []byte("a"))
	e.register("bob", id2, "other/b.png", []byte("b"))
	if got := e.m.ReservedBelow("garten"); len(got) != 1 || got[0] != "garten/bilder/a.png" {
		t.Errorf("below = %v", got)
	}
	if !e.m.Blocks("garten") || !e.m.Blocks("garten/bilder/a.png") || e.m.Blocks("garten/bilder/b.png") || e.m.Blocks("gart") {
		t.Error("Blocks")
	}
	e.m.Move("garten", "Garten")
	if !e.m.IsReserved("Garten/bilder/a.png") || e.m.IsReserved("garten/bilder/a.png") || !e.m.IsReserved("other/b.png") {
		t.Errorf("after the move: %v", e.m.ReservedBelow(""))
	}
	e.reopen()
	if !e.m.IsReserved("Garten/bilder/a.png") {
		t.Error("the move is not stored")
	}
}

// A page deleted between finding it and placing the item does not count: the item is rejected
// page-deleted and no folder is created
func TestRegistrationChecksPagesUnderTheTreeLock(t *testing.T) {
	e := newTestEnv(t)
	e.sync.pages = map[string]string{"01234567-89ab-4def-8123-456789abcdef": "gone.md", "fedcba98-7654-4210-8edc-ba9876543210": "index.md"}
	gone := DocumentLink{ID: "01234567-89ab-4def-8123-456789abcdef", ActorID: "bb22"}
	res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource, Path: "neu/a.png",
		SHA256: hashOf([]byte("a")), Size: 1, Documents: []DocumentLink{gone}}}})
	if err != nil || res[0].Reason != ReasonPageDeleted {
		t.Errorf("deleted page: %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(e.project, "docs", "neu")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the folder was created: %v", err)
	}
	there := DocumentLink{ID: "fedcba98-7654-4210-8edc-ba9876543210", ActorID: "bb22"}
	res, err = e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id2, Type: wiki.TypeResource, Path: "neu/a.png",
		SHA256: hashOf([]byte("a")), Size: 1, Documents: []DocumentLink{gone, there}}}})
	if err != nil || res[0].State != StateRegistered {
		t.Errorf("one page is there: %+v %v", res, err)
	}
	// a page that moved meanwhile is found again by its uuid
	const moved = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	e.sync.moving = map[string][]string{moved: {"old/place.md", "index.md"}}
	res, err = e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id3, Type: wiki.TypeResource, Path: "c.png",
		SHA256: hashOf([]byte("c")), Size: 1, Documents: []DocumentLink{{ID: moved, ActorID: "bb22"}}}}})
	if err != nil || res[0].State != StateRegistered {
		t.Errorf("a page that moved: %+v %v", res, err)
	}
}

func TestNextNameOf(t *testing.T) {
	for _, c := range []struct {
		requested, registered, name string
		first                       int
	}{
		{"beet.png", "beet.png", "beet.png", 2},
		{"beet.png", "beet-2.png", "beet.png", 3},
		{"beet.png", "beet-17.png", "beet.png", 18},
		{"beet.png", "beet-02.png", "beet-02.png", 2},
		{"beet", "beet-3", "beet", 4},
		{"beet-2.png", "beet-2.png", "beet-2.png", 2},
	} {
		name, first := nextNameOf(c.requested, c.registered)
		if name != c.name || first != c.first {
			t.Errorf("nextNameOf(%q, %q) = %q, %d; want %q, %d", c.requested, c.registered, name, first, c.name, c.first)
		}
	}
}

// partPath is the partial file of a reservation
func partPath(t *testing.T, m *Manager, id string) string {
	t.Helper()
	p, err := m.partFile(id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Rename records: one per page and actor of a renamed registration, mapped by folder moves,
// kept across restarts, active while the file is pending and 30 days after it is done
func TestRenameRecords(t *testing.T) {
	e := newTestEnv(t)
	const page = "01234567-89ab-4def-8123-456789abcdef"
	e.sync.pages = map[string]string{page: "index.md"}
	link := func(actor string) []DocumentLink {
		return []DocumentLink{{ID: page, ActorID: actor, Path: "index.md", Destination: "guide/image.png"}}
	}
	item := Item{ReservationID: id1, Type: wiki.TypeResource, Path: "guide/image.png", SHA256: hashOf([]byte("mine")), Size: 4, Documents: link("aa01")}
	res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{item}})
	if err != nil || res[0].Path != "guide/image-2.png" || !res[0].Renamed {
		t.Fatalf("registration = %+v %v", res, err)
	}
	records := e.m.RenameRecords(page)
	if len(records) != 1 || records[0].ActorID != "aa01" || records[0].Final != "guide/image-2.png" ||
		!slices.Equal(records[0].From, []string{"guide/image.png"}) || records[0].PagePath != "index.md" || records[0].Heads != nil {
		t.Fatalf("records = %+v", records)
	}
	if !slices.Contains(e.sync.scheduled, page) {
		t.Errorf("the page was not scheduled: %v", e.sync.scheduled)
	}
	// a repeated registration with the actor of a rebased page adds its record
	item.Documents = link("aa02")
	if _, err = e.m.Register("bob", &RegisterRequest{Items: []Item{item}}); err != nil {
		t.Fatal(err)
	}
	if records = e.m.RenameRecords(page); len(records) != 2 {
		t.Fatalf("records = %+v", records)
	}
	if !e.m.RenamedFrom(page, "guide/image.png") || e.m.RenamedFrom(page, "guide/image-2.png") || e.m.RenamedFrom("other", "guide/image.png") {
		t.Error("RenamedFrom")
	}
	if !e.m.HasRenameActor(page, []string{"zz", "aa02"}) || e.m.HasRenameActor(page, []string{"zz"}) {
		t.Error("HasRenameActor")
	}

	// a run of the worker is stored; one for paths that changed meanwhile is not
	run := records[0]
	run.Heads, run.Ranges = []string{"h1"}, []collab.TextRange{{Start: 3, End: 9}}
	run.Markers = []collab.RenameMarker{{Change: "c1", Paths: []string{"guide/image.png"}, Seen: 7}}
	run.Pending = &collab.PendingRename{Change: "c2", Markers: []collab.RenameMarker{{Change: "c2", Paths: []string{"guide/image.png"}}}}
	if err = e.m.StoreRenames([]collab.RenameRecord{run}); err != nil {
		t.Fatal(err)
	}
	stale := records[1]
	stale.Final, stale.Heads = "guide/old.png", []string{"h1"}
	other := run.Clone()
	other.Heads = []string{"h2"}
	if err = e.m.StoreRenames([]collab.RenameRecord{other, stale}); !errors.Is(err, collab.ErrRenameChanged) {
		t.Errorf("a stale run is stored: %v", err)
	}
	records = e.m.RenameRecords(page)
	if !slices.Equal(records[0].Heads, []string{"h1"}) || len(records[0].Ranges) != 1 || records[1].Heads != nil {
		t.Errorf("after the runs: %+v", records)
	}

	// a folder move maps the paths and looks at every link again
	e.sync.scheduled = nil
	e.m.Move("guide", "Handbuch")
	records = e.m.RenameRecords(page)
	r := records[0]
	if r.Final != "Handbuch/image-2.png" || !slices.Equal(r.From, []string{"guide/image.png", "Handbuch/image.png"}) ||
		!slices.Equal(r.Earlier, []string{"guide/image-2.png"}) || r.Heads != nil || r.Ranges != nil {
		t.Errorf("after the move: %+v", r)
	}
	// who knows the requested path knows where it went; the old final path is new to everybody
	for _, markers := range [][]collab.RenameMarker{r.Markers, r.Pending.Markers} {
		if len(markers) != 1 || !slices.Equal(markers[0].Paths, []string{"guide/image.png", "Handbuch/image.png"}) {
			t.Errorf("markers after the move: %+v", markers)
		}
	}
	if !slices.Contains(e.sync.scheduled, page) {
		t.Errorf("the page was not scheduled after the move: %v", e.sync.scheduled)
	}

	e.reopen()
	if got := e.m.RenameRecords(page); !slices.EqualFunc(got, records, func(a, b collab.RenameRecord) bool {
		return a.Final == b.Final && slices.Equal(a.From, b.From) && slices.Equal(a.Earlier, b.Earlier) && a.ActorID == b.ActorID &&
			len(a.Markers) == len(b.Markers) && reflect.DeepEqual(a.Pending, b.Pending)
	}) {
		t.Errorf("after a restart: %+v, want %+v", got, records)
	}

	// a page move: links are read from the old page path only if they are older. A run that read the
	// records before the move does not undo that.
	run = e.m.RenameRecords(page)[0]
	e.m.PageMoved(page, []string{"h1"})
	run.Heads = []string{"h3"}
	if err = e.m.StoreRenames([]collab.RenameRecord{run}); err != nil {
		t.Fatal(err)
	}
	if got := e.m.RenameRecords(page)[0]; !slices.Equal(got.Heads, []string{"h3"}) {
		t.Errorf("the run is not stored: %+v", got)
	}
	if got := e.m.RenameRecords(page); !got[0].PageMoved || !slices.Equal(got[0].PagePathHeads, []string{"h1"}) {
		t.Errorf("after the page move: %+v", got[0])
	}
	if pages := e.m.RenamePages(); !slices.Equal(pages, []string{page}) {
		t.Errorf("RenamePages = %v", pages)
	}

	// cancelled: the records are inactive, but stay with the registration
	if err = e.m.Cancel("bob", false, id1, ""); err != nil {
		t.Fatal(err)
	}
	if got := e.m.RenameRecords(page); len(got) != 0 || e.m.RenamedFrom(page, "guide/image.png") || len(e.m.RenamePages()) != 0 {
		t.Errorf("after the cancel: %+v", got)
	}
	e.m.cleanup()
	if len(e.m.renames[page]) != 2 {
		t.Fatalf("the cleanup dropped the records of a cancelled registration: %+v", e.m.renames)
	}
	// a new try of the same reservationId continues them: the earlier final path stays covered,
	// also when the file now gets the requested path itself
	if err := os.Remove(filepath.Join(e.project, "docs", "guide", "image.png")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	e.sync.scheduled = nil
	item.Path = "Handbuch/image.png"
	res, err = e.m.Register("bob", &RegisterRequest{Items: []Item{item}})
	if err != nil || res[0].Path != "Handbuch/image.png" || res[0].Renamed {
		t.Fatalf("new try = %+v %v", res, err)
	}
	// both records, also the one of the actor the new try does not name
	records = e.m.RenameRecords(page)
	for _, r := range records {
		if r.Final != "Handbuch/image.png" || slices.Contains(r.From, "Handbuch/image.png") || !slices.Contains(r.Earlier, "Handbuch/image-2.png") {
			t.Errorf("after the new try: %+v", r)
		}
		// the item is at its path again: if it goes elsewhere once more, nobody knows that yet
		for _, m := range r.Markers {
			if slices.Contains(m.Paths, "Handbuch/image.png") || !slices.Contains(m.Paths, "guide/image.png") {
				t.Errorf("marker after the new try: %+v", m)
			}
		}
	}
	if len(records) != 2 {
		t.Errorf("records after the new try: %+v", records)
	}
	if !slices.Contains(e.sync.scheduled, page) {
		t.Errorf("the page was not scheduled after the new try: %v", e.sync.scheduled)
	}

	// the records go with the registration
	if err = e.m.Cancel("bob", false, id1, ""); err != nil {
		t.Fatal(err)
	}
	e.setClock(e.clock.Add(Retention + time.Hour))
	e.m.cleanup()
	if len(e.m.renames) != 0 {
		t.Errorf("left after the registration went: %+v", e.m.renames)
	}
}

// A rename at completion adds the registered path to the earlier ones; the records stay active
// for 30 days after the file is done
func TestRenameRecordsAtCompletion(t *testing.T) {
	e := newTestEnv(t)
	const page = "01234567-89ab-4def-8123-456789abcdef"
	e.sync.pages = map[string]string{page: "index.md"}
	data := []byte("mine")
	item := Item{ReservationID: id1, Type: wiki.TypeResource, Path: "guide/late.png", SHA256: hashOf(data), Size: 4,
		Documents: []DocumentLink{{ID: page, ActorID: "aa01", Path: "index.md"}}}
	if res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{item}}); err != nil || res[0].Renamed {
		t.Fatalf("registration = %+v %v", res, err)
	}
	if got := e.m.RenameRecords(page); len(got) != 0 {
		t.Errorf("records without a rename: %+v", got)
	}
	if err := os.WriteFile(filepath.Join(e.project, "docs", "guide", "late.png"), []byte("from git pull"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Receive("bob", id1, nil, strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	records := e.m.RenameRecords(page)
	if len(records) != 1 || records[0].Final != "guide/late-2.png" || !slices.Equal(records[0].From, []string{"guide/late.png"}) || len(records[0].Earlier) != 0 {
		t.Fatalf("records = %+v", records)
	}

	e.setClock(e.clock.Add(29 * 24 * time.Hour))
	if len(e.m.RenameRecords(page)) != 1 {
		t.Error("inactive before 30 days")
	}
	e.setClock(e.clock.Add(2 * 24 * time.Hour))
	if len(e.m.RenameRecords(page)) != 0 {
		t.Error("active after 30 days")
	}
	e.m.cleanup()
	if len(e.m.renames) != 0 {
		t.Errorf("left after the cleanup: %+v", e.m.renames)
	}
}

// A repeated registration of a done file adds the record of a new actor, with the paths that moves
// added to the others, and nothing twice. The file stays done whatever is wrong with the pages,
// but then no record is added, and none 30 days after it was done.
func TestRenameRecordsOfDoneFile(t *testing.T) {
	e := newTestEnv(t)
	const page, gone = "01234567-89ab-4def-8123-456789abcdef", "fedcba98-7654-4210-8edc-ba9876543210"
	// going is found before the tree lock, but is not in the tree under it
	const going = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	e.sync.pages = map[string]string{page: "index.md", going: "deleted.md"}
	e.sync.actors["cc01"] = "alice"
	data := []byte("mine")
	register := func(account string, links ...DocumentLink) *Result {
		t.Helper()
		e.sync.scheduled = nil
		res, err := e.m.Register(account, &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource,
			Path: "guide/image.png", SHA256: hashOf(data), Size: 4, Documents: links}}})
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	link := func(id string, actor string) DocumentLink {
		return DocumentLink{ID: id, ActorID: actor, Path: "index.md"}
	}
	expect := func(what string, res *Result, scheduled bool, actors ...string) {
		t.Helper()
		if res.State != StateDone || res.Path != "Handbuch/image-2.png" {
			t.Errorf("%s: %+v", what, res)
		}
		var got []string
		for _, r := range e.m.RenameRecords(page) {
			got = append(got, r.ActorID)
			if r.Final != "Handbuch/image-2.png" || !slices.Equal(r.From, []string{"guide/image.png", "Handbuch/image.png"}) ||
				!slices.Equal(r.Earlier, []string{"guide/image-2.png"}) {
				t.Errorf("%s: %+v", what, r)
			}
		}
		if !slices.Equal(got, actors) {
			t.Errorf("%s: records of %v, want %v", what, got, actors)
		}
		if len(e.m.renames[gone])+len(e.m.renames[going]) != 0 {
			t.Errorf("%s: records of a deleted page", what)
		}
		if slices.Contains(e.sync.scheduled, page) != scheduled {
			t.Errorf("%s: scheduled %v", what, e.sync.scheduled)
		}
	}

	if res := register("bob", link(page, "aa01")); res.Path != "guide/image-2.png" {
		t.Fatalf("registration = %+v", res)
	}
	if _, err := e.m.Receive("bob", id1, nil, strings.NewReader(string(data))); err != nil {
		t.Fatal(err)
	}
	e.moveFolder("guide", "Handbuch")
	done := e.m.get(id1).UpdatedAt
	e.setClock(e.clock.Add(24 * time.Hour))

	expect("the new actor", register("bob", link(page, "aa02")), true, "aa01", "aa02")
	if owner := e.sync.ActorOwner("aa02"); owner != "bob" {
		t.Errorf("owner of the new actor = %q", owner)
	}
	expect("again", register("bob", link(page, "aa02"), link(page, "aa02")), false, "aa01", "aa02")
	expect("a foreign actor", register("bob", link(page, "aa03"), link(page, "cc01")), false, "aa01", "aa02")
	expect("a deleted page", register("bob", link(gone, "aa03")), false, "aa01", "aa02")
	expect("a page deleted meanwhile", register("bob", link(going, "aa03")), false, "aa01", "aa02")
	if res := register("alice", link(page, "cc01")); res.Reason != ReasonForeignReservation {
		t.Errorf("another account: %+v", res)
	}
	if got := e.m.RenameRecords(page); len(got) != 2 {
		t.Errorf("after another account: %+v", got)
	}
	if got := e.m.get(id1).UpdatedAt; !got.Equal(done) {
		t.Errorf("a repeated registration made the 30 days start again: %s, want %s", got, done)
	}
	e.reopen()
	expect("after a restart", register("bob", link(page, "aa02")), false, "aa01", "aa02")

	// the row went between the checks and the locks: nothing is decided from half the checks
	it := &Item{ReservationID: id2, Type: wiki.TypeResource, Path: "x.png", SHA256: hashOf(data), Size: 4}
	if res, _ := e.m.place("bob", "", it, &prepared{repeated: true}); res.Reason != ReasonInternal || e.m.get(id2) != nil {
		t.Errorf("without a row: %+v", res)
	}
	it.Type = wiki.TypeDocument
	if res, _ := e.m.placePage("bob", "", it, &prepared{repeated: true}); res.Reason != ReasonInternal || e.m.get(id2) != nil {
		t.Errorf("a page without a row: %+v", res)
	}
	if e.sync.adoptions != 0 {
		t.Error("a page without a row was adopted unchecked")
	}

	e.setClock(done.Add(RenameRetention))
	expect("after 30 days", register("bob", link(page, "aa04")), false)
	e.m.cleanup()
	if len(e.m.renames) != 0 {
		t.Errorf("left after 30 days: %+v", e.m.renames)
	}
}

// A repeated registration adds no record when the item is gone: links must not be taken to a path
// with nothing or with someone else's item
func TestRenameRecordsOfDeletedItem(t *testing.T) {
	const page = "01234567-89ab-4def-8123-456789abcdef"
	data := []byte("mine")
	file := Item{ReservationID: id1, Type: wiki.TypeResource, Path: "guide/image.png", SHA256: hashOf(data), Size: 4}
	start := func(t *testing.T) (*testEnv, func(what string, item Item, want int) *Result) {
		e := newTestEnv(t)
		e.sync.pages = map[string]string{page: "index.md"}
		return e, func(what string, item Item, want int) *Result {
			t.Helper()
			item.Documents = []DocumentLink{{ID: page, ActorID: "aa01", Path: "index.md"}}
			res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{item}})
			if err != nil {
				t.Fatal(err)
			}
			if got := e.m.RenameRecords(page); len(got) != want {
				t.Errorf("%s: %d records, want %d", what, len(got), want)
			}
			return res[0]
		}
	}
	// a row from before the item ids
	withoutItemID := func(e *testEnv) error {
		e.m.mu.Lock()
		defer e.m.mu.Unlock()
		r := e.m.items[id1].clone()
		r.ItemID = ""
		return e.m.saveLocked(r)
	}
	for _, c := range []struct {
		name string
		// change changes the done file guide/image-2.png
		change func(e *testEnv, abs string) error
		want   int
	}{
		{"there", func(*testEnv, string) error { return nil }, 1},
		{"deleted", func(_ *testEnv, abs string) error { return os.Remove(abs) }, 0},
		{"replaced", func(e *testEnv, abs string) error {
			if err := os.Remove(abs); err != nil {
				return err
			}
			e.tm.CreateItemTree()
			_, err := e.tm.CreateResource(e.tm.SectionAt("guide").ID, "image-2.png", strings.NewReader("alice's"))
			return err
		}, 0},
		{"without an item id", func(e *testEnv, _ string) error { return withoutItemID(e) }, 0},
		{"deleted and without an item id", func(e *testEnv, abs string) error {
			return errors.Join(withoutItemID(e), os.Remove(abs))
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, register := start(t)
			e.register("bob", id1, "guide/image.png", data)
			if _, err := e.m.Receive("bob", id1, nil, strings.NewReader(string(data))); err != nil {
				t.Fatal(err)
			}
			if err := c.change(e, filepath.Join(e.project, "docs", "guide", "image-2.png")); err != nil {
				t.Fatal(err)
			}
			e.tm.CreateItemTree()
			if res := register("repeated", file, c.want); res.State != StateDone || res.Path != "guide/image-2.png" {
				t.Errorf("result %+v", res)
			}
		})
	}
	// the server lost the state of a page: its item id says whether the page is there
	for _, c := range []struct {
		name string
		// id returns the item id of the row
		id     func(e *testEnv) string
		reason string
		want   int
	}{
		{"page state lost", func(e *testEnv) string { return e.m.idAt("index.md") }, "", 1},
		{"page state lost, page deleted", func(*testEnv) string { return id2 }, ReasonPageDeleted, 0},
		{"page state lost, no item id", func(*testEnv) string { return "" }, ReasonPageDeleted, 0},
		{"page state lost, id of a file", func(e *testEnv) string { return e.m.idAt("guide/image.png") }, ReasonPageDeleted, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, register := start(t)
			if e.m.idAt("index.md") == "" || e.m.idAt("guide/image.png") == "" {
				t.Fatal("the page or the file has no id")
			}
			r := &Reservation{ReservationID: id2, AccountID: "bob", Type: wiki.TypeDocument, RequestedPath: "home.md", Path: "index.md",
				Renamed: true, State: StateDone, ItemID: c.id(e), Epoch: "e1", Heads: []string{"h1"}, CreatedAt: e.clock, UpdatedAt: e.clock}
			e.m.mu.Lock()
			err := e.m.saveLocked(r)
			e.m.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			res := register("repeated", Item{ReservationID: id2, Type: wiki.TypeDocument, Path: "home.md"}, c.want)
			if res.Reason != c.reason {
				t.Errorf("result %+v", res)
			}
			if c.reason == "" && (res.State != StateDone || res.Path != "index.md" || res.ID != r.ItemID || res.Epoch != "e1" || len(res.Heads) != 1) {
				t.Errorf("result %+v", res)
			}
			if c.reason != "" && (res.ID != "" || res.Path != "") {
				t.Errorf("rejected with an id or path: %+v", res)
			}
		})
	}
}

// The record of a new actor covers what the other records of the reservation cover, also when the
// file has the path the client asks for by now
func TestRenameRecordsOfNewActorWithoutRename(t *testing.T) {
	e := newTestEnv(t)
	const page = "01234567-89ab-4def-8123-456789abcdef"
	e.sync.pages = map[string]string{page: "index.md"}
	expect := func(p string, actor string, from []string, earlier []string) {
		t.Helper()
		res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource, Path: p,
			SHA256: hashOf([]byte("mine")), Size: 4, Documents: []DocumentLink{{ID: page, ActorID: actor, Path: "index.md"}}}}})
		if err != nil || res[0].State != StateRegistered {
			t.Fatalf("%s: %+v %v", actor, res, err)
		}
		for _, r := range e.m.RenameRecords(page) {
			if r.ActorID != actor {
				continue
			}
			if r.Final != res[0].Path || !slices.Equal(r.From, from) || !slices.Equal(r.Earlier, earlier) {
				t.Errorf("%s: %+v, want from %v and earlier %v", actor, r, from, earlier)
			}
			return
		}
		t.Errorf("no record of %s", actor)
	}
	cancel := func() {
		t.Helper()
		if err := e.m.Cancel("bob", false, id1, ""); err != nil {
			t.Fatal(err)
		}
	}
	const first, second = "guide/image.png", "guide/image-2.png"
	expect(first, "aa01", []string{first}, nil)
	cancel()
	// the client asks for the path it was given
	expect(second, "aa02", []string{first}, nil)
	cancel()
	if err := os.Remove(filepath.Join(e.project, "docs", "guide", "image.png")); err != nil {
		t.Fatal(err)
	}
	e.tm.CreateItemTree()
	expect(first, "aa03", nil, []string{second})
	// no record has a requested path now, only the earlier one
	expect(first, "aa04", nil, []string{second})
}

// A reservation has at most MaxRenameRecords records, whatever number of actors is registered;
// those it has still follow the file
func TestRenameRecordsLimit(t *testing.T) {
	e := newTestEnv(t)
	const page = "01234567-89ab-4def-8123-456789abcdef"
	e.sync.pages = map[string]string{page: "index.md"}
	register := func(call int) {
		t.Helper()
		links := make([]DocumentLink, MaxDocuments)
		for i := range links {
			links[i] = DocumentLink{ID: page, ActorID: hex.EncodeToString([]byte{byte(call), byte(i)}), Path: "index.md"}
		}
		res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource,
			Path: "guide/image.png", SHA256: hashOf([]byte("mine")), Size: 4, Documents: links}}})
		if err != nil || res[0].State != StateRegistered {
			t.Fatalf("registration = %+v %v", res, err)
		}
	}
	for call, want := range []int{MaxDocuments, 2 * MaxDocuments, MaxRenameRecords, MaxRenameRecords} {
		register(call)
		if got := len(e.m.RenameRecords(page)); got != want {
			t.Errorf("%d records after %d calls, want %d", got, call+1, want)
		}
	}
	e.reopen()
	if got := len(e.m.RenameRecords(page)); got != MaxRenameRecords {
		t.Errorf("%d records stored", got)
	}
	e.m.Move("guide", "Handbuch")
	for _, r := range e.m.RenameRecords(page) {
		if r.Final != "Handbuch/image-2.png" {
			t.Fatalf("after a move: %+v", r)
		}
	}
}

// Records are stored all or none: a failure leaves none in memory that is not in the table
func TestRenameRecordsStoreFails(t *testing.T) {
	e := newTestEnv(t)
	const page = "01234567-89ab-4def-8123-456789abcdef"
	e.sync.pages = map[string]string{page: "index.md"}
	if _, err := e.m.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON rename_records WHEN NEW.actor_id = 'aa02'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	res, err := e.m.Register("bob", &RegisterRequest{Items: []Item{{ReservationID: id1, Type: wiki.TypeResource, Path: "guide/image.png",
		SHA256: hashOf([]byte("mine")), Size: 4, Documents: []DocumentLink{{ID: page, ActorID: "aa01"}, {ID: page, ActorID: "aa02"}}}}})
	if err != nil || res[0].State != StateRegistered {
		t.Fatalf("registration = %+v %v", res, err)
	}
	var rows int
	if err = e.m.db.QueryRow(`SELECT COUNT(*) FROM rename_records`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if got := len(e.m.RenameRecords(page)); got != 0 || rows != 0 {
		t.Errorf("%d records in memory, %d in the table", got, rows)
	}
}

// A page whose registration row cannot be stored is answered done all the same: the page was
// adopted, and a repeated registration finds it by its state
func TestStoreAdoptedFails(t *testing.T) {
	e := newTestEnv(t)
	id := "6f1c1d5e-3b1a-4c49-9a43-2d1f6b0e7a11"
	e.sync.pages = map[string]string{id: "neu.md"}
	if _, err := e.m.db.Exec(`DROP TABLE reservations`); err != nil {
		t.Fatal(err)
	}
	r := &Reservation{ReservationID: id, AccountID: "bob", Type: wiki.TypeDocument, RequestedPath: "neu.md", Path: "neu.md",
		State: StateDone, Epoch: "e1", Heads: []string{"h1"}, CreatedAt: e.clock, UpdatedAt: e.clock}
	res := e.m.storeAdopted(r, nil)
	if res.State != StateDone || res.Path != "neu.md" || res.Epoch != "e1" || !slices.Equal(res.Heads, []string{"h1"}) {
		t.Errorf("answer %+v", res)
	}
	e.m.mu.Lock()
	stored := e.m.items[id]
	e.m.mu.Unlock()
	if stored != nil {
		t.Error("the reservation is kept in memory without its row")
	}
}

// A database of schema version 3 with a pending file registration opens as version 4: the
// registration is a create that holds its path (its received bytes are reset: there is no
// partial file)
func TestMigrationFromV3(t *testing.T) {
	project := wikitest.New(t)
	stateDir := filepath.Join(project, ".state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(stateDir, DatabaseFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range append(slices.Clone(migrations[:3]), "PRAGMA user_version = 3",
		`INSERT INTO reservations (reservation_id, account_id, type, requested_path, path, state, sha256, size, received, created_at, updated_at)
		VALUES ('`+id1+`', 'bob', 'resource', 'neu.png', 'neu.png', 'receiving', '`+hashOf([]byte("some bytes"))+`', 10, 4, `+now+`, `+now+`)`) {
		if _, err = db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	tm := wikitest.NewTreeManager(t)
	m, err := open(stateDir, tm, &fakeCollab{actors: map[string]string{}}, Config{PendingDays: 30}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { m.Close() }()
	r := m.get(id1)
	if r == nil || !r.pending() || r.Received != 0 || existingMode(r) != ModeCreate || r.Base != "" || r.Outcome != "" || r.KeptBoth != nil {
		t.Fatalf("migrated: %+v", r)
	}
	if !r.holdsPath() || !m.IsReserved("neu.png") {
		t.Error("the migrated registration does not hold its path")
	}
	var version int
	if err = m.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
		t.Errorf("version %d %v", version, err)
	}

	// opened again, nothing changes
	m.Close()
	if m, err = open(stateDir, tm, &fakeCollab{actors: map[string]string{}}, Config{PendingDays: 30}, time.Now); err != nil {
		t.Fatal(err)
	}
	if again := m.get(id1); again == nil || !again.pending() || again.Received != 0 || existingMode(again) != ModeCreate || !m.IsReserved("neu.png") {
		t.Errorf("reopened: %+v", again)
	}
}

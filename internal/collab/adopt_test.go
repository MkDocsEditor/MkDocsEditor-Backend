package collab

import (
	"errors"
	"strings"
	"testing"

	automerge "github.com/automerge/automerge-go"
)

// clientPage is a page as a client creates it offline: its own actor creates content
func clientPage(t *testing.T, actor string, text string) *automerge.Doc {
	t.Helper()
	doc := automerge.New()
	if err := doc.SetActorID(actor); err != nil {
		t.Fatal(err)
	}
	if err := doc.Path(ContentKey).Set(automerge.NewText(text)); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("create"); err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestParseClientDocument(t *testing.T) {
	doc := clientPage(t, "aa01", "---\ntitle: Beete\n---\n\n")
	if err := doc.Path(ContentKey).Text().Append("# Beete\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := doc.Commit("edit"); err != nil {
		t.Fatal(err)
	}
	cd, err := ParseClientDocument(doc.Save())
	if err != nil {
		t.Fatal(err)
	}
	if cd.Text != "---\ntitle: Beete\n---\n\n# Beete\n" || strings.Join(cd.Heads, ",") != strings.Join(formatHeads(doc.Heads()), ",") ||
		strings.Join(cd.Actors, ",") != "aa01" {
		t.Errorf("parsed %+v", cd)
	}

	invalid := map[string][]byte{"empty": nil, "garbage": []byte("not automerge")}

	// a change whose dependency is missing
	early := clientPage(t, "aa01", "a")
	saved := early.Save()
	if err = early.Path(ContentKey).Text().Append("b"); err != nil {
		t.Fatal(err)
	}
	if _, err = early.Commit("b"); err != nil {
		t.Fatal(err)
	}
	if err = early.Path(ContentKey).Text().Append("c"); err != nil {
		t.Fatal(err)
	}
	last, err := early.Commit("c")
	if err != nil {
		t.Fatal(err)
	}
	change, err := early.Change(last)
	if err != nil {
		t.Fatal(err)
	}
	invalid["missing change"] = append(append([]byte{}, saved...), change.Save()...)

	// two actors put content at the same time
	a := clientPage(t, "aa01", "a")
	if _, err = a.Merge(clientPage(t, "bb02", "b")); err != nil {
		t.Fatal(err)
	}
	invalid["conflicting content"] = a.Save()

	other := clientPage(t, "aa01", "a")
	if err = other.Path("title").Set("x"); err != nil {
		t.Fatal(err)
	}
	if _, err = other.Commit("title"); err != nil {
		t.Fatal(err)
	}
	invalid["another root key"] = other.Save()

	notText := automerge.New()
	if err = notText.Path(ContentKey).Set("a string"); err != nil {
		t.Fatal(err)
	}
	if _, err = notText.Commit("x"); err != nil {
		t.Fatal(err)
	}
	invalid["content is no text"] = notText.Save()
	invalid["carriage return"] = clientPage(t, "aa01", "a\r\nb").Save()
	defer func(n int, l int) { maxClientDocumentChanges, maxClientDocumentText = n, l }(maxClientDocumentChanges, maxClientDocumentText)
	maxClientDocumentChanges, maxClientDocumentText = 2, 10
	invalid["too long"] = clientPage(t, "aa01", strings.Repeat("a", 11)).Save()
	many := clientPage(t, "aa01", "a")
	for range 2 {
		if err = many.Path(ContentKey).Text().Append("x"); err != nil {
			t.Fatal(err)
		}
		if _, err = many.Commit("x"); err != nil {
			t.Fatal(err)
		}
	}
	invalid["too many changes"] = many.Save()

	for name, state := range invalid {
		if _, err := ParseClientDocument(state); !errors.Is(err, ErrInvalidDocument) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

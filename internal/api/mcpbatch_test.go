package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
)

// move_resources moves several files with one git commit and one link update
func TestMCPMoveResources(t *testing.T) {
	e := newGitEnv(t, gitstore.CommitterOptions{})
	e.writeFile("index.md", "# Home\n\n![a](pics/a.jpg) ![b](pics/b.jpg) [c](pics/c.txt)\n")
	e.writeFile("other.md", "# Other\n\n![a](pics/a.jpg)\n")
	mkdirDocs(t, e, "pics")
	e.writeFile("pics/a.jpg", "a")
	e.writeFile("pics/b.jpg", "b")
	e.writeFile("pics/c.txt", "c")
	mkdirDocs(t, e, "page")
	e.writeFile("page/a.jpg", "other a")
	e.git0("add", "-A")
	e.git0("commit", "-q", "-m", "files")
	e.tm.CreateItemTree()
	s := e.mcpSession(e.appToken("bob", "claude", auth.ScopeWrite))
	before := strings.Count(e.git0("log", "--format=%H"), "\n")

	out, failed := callTool(t, s, "move_resources", map[string]any{"section": "page", "resources": []string{"pics/b.jpg", "pics/c.txt"}})
	if failed || !strings.Contains(out, `"newPath":"page/b.jpg"`) || !strings.Contains(out, `"newPath":"page/c.txt"`) || !strings.Contains(out, `"updatedDocuments":1`) {
		t.Fatalf("move_resources = %q", out)
	}
	if got := e.serverText("index.md"); !strings.Contains(got, "![b](page/b.jpg)") || !strings.Contains(got, "[c](page/c.txt)") || !strings.Contains(got, "![a](pics/a.jpg)") {
		t.Errorf("index.md = %q", got)
	}
	if n := strings.Count(e.git0("log", "--format=%H"), "\n") - before; n != 1 {
		t.Errorf("%d commits for the batch, want 1", n)
	}
	msg := e.git0("log", "-1", "--format=%s%n%b")
	if !strings.HasPrefix(msg, "Move 2 files to page") || !strings.Contains(msg, "pics/b.jpg -> page/b.jpg") || !strings.Contains(msg, "- index.md") {
		t.Errorf("commit message %q", msg)
	}

	// a file that cannot move stops the batch: the ones before stay, and are committed
	out, failed = callTool(t, s, "move_resources", map[string]any{"section": "page", "resources": []string{"pics/a.jpg"}, "document": "index.md"})
	if !failed || !strings.Contains(out, "moved 0 of 1") {
		t.Errorf("a name taken: %q", out)
	}
	_, failed = callTool(t, s, "move_resources", map[string]any{"section": "page", "resources": []string{}})
	if !failed {
		t.Error("an empty batch succeeded")
	}
	if status := e.git0("status", "--porcelain"); strings.Contains(status, "docs/") {
		t.Errorf("uncommitted changes:\n%s", status)
	}
}

func mkdirDocs(t *testing.T, e *syncEnv, rel string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(e.project, "docs", rel), 0o755); err != nil {
		t.Fatal(err)
	}
}

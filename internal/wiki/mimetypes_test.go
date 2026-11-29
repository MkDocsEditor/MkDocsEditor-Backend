package wiki

import "testing"

func TestMimeTypeOfSTL(t *testing.T) {
	for _, name := range []string{"part.stl", "PART.STL"} {
		if got := MimeTypeOf(name); got != "model/stl" {
			t.Errorf("%s: %s", name, got)
		}
	}
	if ResourceKind("model/stl") != ResourceKindOther {
		t.Error("an STL file is kind other")
	}
}

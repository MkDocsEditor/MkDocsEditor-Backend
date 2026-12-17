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

func TestMimeTypeOfSCAD(t *testing.T) {
	if got := MimeTypeOf("halter.SCAD"); got != MimeTypeOpenSCAD {
		t.Errorf("got %s", got)
	}
	// .scad files stay editable as text
	if ResourceKind(MimeTypeOpenSCAD) != ResourceKindText {
		t.Error("a .scad file is kind text")
	}
}

func TestModelPreviews(t *testing.T) {
	for _, c := range []struct {
		previews                                 ModelPreviews
		stlModel, stlThumb, scadModel, scadThumb bool
	}{
		{ModelPreviews{}, true, false, false, false},
		{ModelPreviews{Thumbnails: true}, true, true, false, false},
		{ModelPreviews{Thumbnails: true, OpenSCAD: true}, true, true, true, true},
	} {
		p := c.previews
		if p.HasModel(MimeTypeSTL) != c.stlModel || p.HasThumbnail(MimeTypeSTL) != c.stlThumb ||
			p.HasModel(MimeTypeOpenSCAD) != c.scadModel || p.HasThumbnail(MimeTypeOpenSCAD) != c.scadThumb {
			t.Errorf("%+v", p)
		}
		if !p.HasThumbnail("image/png") || p.HasModel("image/png") || p.HasThumbnail("text/plain") {
			t.Errorf("%+v: other types", p)
		}
	}
}

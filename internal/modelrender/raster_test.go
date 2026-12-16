package modelrender

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image/png"
	"math"
	"strings"
	"testing"
)

// cubeTriangles are the 12 triangles of a cube with the given edge length
func cubeTriangles(edge float64) [][3]vec {
	c := func(x, y, z float64) vec { return vec{x * edge, y * edge, z * edge} }
	quads := [][4]vec{
		{c(0, 0, 0), c(1, 0, 0), c(1, 1, 0), c(0, 1, 0)},
		{c(0, 0, 1), c(1, 0, 1), c(1, 1, 1), c(0, 1, 1)},
		{c(0, 0, 0), c(1, 0, 0), c(1, 0, 1), c(0, 0, 1)},
		{c(0, 1, 0), c(1, 1, 0), c(1, 1, 1), c(0, 1, 1)},
		{c(0, 0, 0), c(0, 1, 0), c(0, 1, 1), c(0, 0, 1)},
		{c(1, 0, 0), c(1, 1, 0), c(1, 1, 1), c(1, 0, 1)},
	}
	var tris [][3]vec
	for _, q := range quads {
		tris = append(tris, [3]vec{q[0], q[1], q[2]}, [3]vec{q[0], q[2], q[3]})
	}
	return tris
}

// asciiSTL writes triangles as an ASCII STL file
func asciiSTL(tris [][3]vec) []byte {
	var b strings.Builder
	b.WriteString("solid test\n")
	for _, t := range tris {
		b.WriteString("  facet normal 0 0 0\n    outer loop\n")
		for _, v := range t {
			fmt.Fprintf(&b, "      vertex %g %g %g\n", v[0], v[1], v[2])
		}
		b.WriteString("    endloop\n  endfacet\n")
	}
	b.WriteString("endsolid test\n")
	return []byte(b.String())
}

// binarySTL writes triangles as a binary STL file. Its header starts with "solid" like the
// files of some exporters, which must not make it ASCII.
func binarySTL(tris [][3]vec) []byte {
	var b bytes.Buffer
	header := make([]byte, 80)
	copy(header, "solid but binary")
	b.Write(header)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(tris)))
	for _, t := range tris {
		_ = binary.Write(&b, binary.LittleEndian, [3]float32{})
		for _, v := range t {
			_ = binary.Write(&b, binary.LittleEndian, [3]float32{float32(v[0]), float32(v[1]), float32(v[2])})
		}
		_ = binary.Write(&b, binary.LittleEndian, uint16(0))
	}
	return b.Bytes()
}

func TestParseSTL(t *testing.T) {
	cube := cubeTriangles(10)
	for name, data := range map[string][]byte{"ascii": asciiSTL(cube), "binary": binarySTL(cube)} {
		tris, err := parseSTL(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(tris) != 12 || tris[3] != cube[3] {
			t.Errorf("%s: got %d triangles, triangle 3 %v", name, len(tris), tris[3])
		}
	}
	if _, err := parseSTL([]byte("no model")); !errors.Is(err, errInvalidSTL) {
		t.Errorf("garbage: %v", err)
	}
	if _, err := parseSTL([]byte("solid x\n vertex 1 2 nope\n")); !errors.Is(err, errInvalidSTL) {
		t.Errorf("bad number: %v", err)
	}
}

func TestRenderPNG(t *testing.T) {
	// a flat box, wider than high in the picture
	tris := cubeTriangles(10)
	for i := range tris {
		for v := range tris[i] {
			tris[i][v][2] *= 0.2
			tris[i][v][0] *= 3
		}
	}
	for _, size := range []int{64, 256, 512} {
		data, err := renderPNG(tris, size)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		b := img.Bounds()
		if max(b.Dx(), b.Dy()) > size || max(b.Dx(), b.Dy()) < size-4 || b.Dx() <= b.Dy() {
			t.Errorf("size %d: image is %dx%d", size, b.Dx(), b.Dy())
		}
		if _, _, _, a := img.At(b.Dx()/2, b.Dy()/2).RGBA(); a != 0xffff {
			t.Errorf("size %d: the middle is not opaque", size)
		}
		if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
			t.Errorf("size %d: the corner is not transparent", size)
		}
	}

	if _, err := renderPNG(nil, 256); !errors.Is(err, errEmptyModel) {
		t.Errorf("no triangles: %v", err)
	}
	if _, err := renderPNG([][3]vec{{{1, 1, 1}, {1, 1, 1}, {1, 1, 1}}}, 256); !errors.Is(err, errEmptyModel) {
		t.Errorf("a point: %v", err)
	}
	if _, err := renderPNG([][3]vec{{{math.NaN(), 0, 0}, {1, 0, 0}, {0, 1, 0}}}, 256); !errors.Is(err, errInvalidSTL) {
		t.Errorf("NaN: %v", err)
	}
}

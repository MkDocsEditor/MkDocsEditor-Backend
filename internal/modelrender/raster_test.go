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

// float32s converts triangles for renderPNG
func float32s(tris [][3]vec) []triangle {
	out := make([]triangle, len(tris))
	for i, t := range tris {
		for v := range 3 {
			for c := range 3 {
				out[i][v][c] = float32(t[v][c])
			}
		}
	}
	return out
}

func parseBytes(data []byte) ([]triangle, error) {
	return parseSTL(bytes.NewReader(data), int64(len(data)))
}

func TestParseSTL(t *testing.T) {
	cube := cubeTriangles(10)
	for name, data := range map[string][]byte{"ascii": asciiSTL(cube), "binary": binarySTL(cube)} {
		tris, err := parseBytes(data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(tris) != 12 || tris[3] != float32s(cube)[3] {
			t.Errorf("%s: got %d triangles, triangle 3 %v", name, len(tris), tris[3])
		}
	}
	if _, err := parseBytes([]byte("no model")); !errors.Is(err, errInvalidSTL) {
		t.Errorf("garbage: %v", err)
	}
	if _, err := parseBytes([]byte("solid x\n vertex 1 2 nope\n")); !errors.Is(err, errInvalidSTL) {
		t.Errorf("bad number: %v", err)
	}
	// malformed ASCII: an incomplete triangle
	if _, err := parseBytes([]byte("solid x\n vertex 1 2 3\n vertex 1 2 4\nendsolid x\n")); !errors.Is(err, errInvalidSTL) {
		t.Errorf("two vertices: %v", err)
	}

	// binary with a count that does not match the size
	bin := binarySTL(cube)
	bin[0] = 'x' // no "solid" header, so it is not taken for ASCII
	if _, err := parseBytes(bin[:len(bin)-10]); !errors.Is(err, errInvalidSTL) {
		t.Errorf("short binary: %v", err)
	}
	// a file that ends before its size says
	if _, err := parseSTL(bytes.NewReader(bin[:len(bin)-10]), int64(len(bin))); !errors.Is(err, errInvalidSTL) {
		t.Errorf("truncated binary: %v", err)
	}
	// the triangle cap, checked before anything is allocated
	header := make([]byte, 84)
	binary.LittleEndian.PutUint32(header[80:], maxTriangles+1)
	if _, err := parseSTL(bytes.NewReader(header), 84+50*(maxTriangles+1)); !errors.Is(err, errModelTooLarge) {
		t.Errorf("binary over the cap: %v", err)
	}
}

func TestParseASCIITriangleCap(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 3 million triangles")
	}
	var b bytes.Buffer
	b.WriteString("solid big\n")
	for range maxTriangles + 1 {
		b.WriteString("vertex 0 0 0\nvertex 1 0 0\nvertex 0 1 0\n")
	}
	if _, err := parseBytes(b.Bytes()); !errors.Is(err, errModelTooLarge) {
		t.Errorf("ASCII over the cap: %v", err)
	}
}

func TestRenderPNG(t *testing.T) {
	// a flat box, wider than high in the picture
	cube := cubeTriangles(10)
	for i := range cube {
		for v := range cube[i] {
			cube[i][v][2] *= 0.2
			cube[i][v][0] *= 3
		}
	}
	tris := float32s(cube)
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
	if _, err := renderPNG(float32s([][3]vec{{{1, 1, 1}, {1, 1, 1}, {1, 1, 1}}}), 256); !errors.Is(err, errEmptyModel) {
		t.Errorf("a point: %v", err)
	}
	if _, err := renderPNG(float32s([][3]vec{{{math.NaN(), 0, 0}, {1, 0, 0}, {0, 1, 0}}}), 256); !errors.Is(err, errInvalidSTL) {
		t.Errorf("NaN: %v", err)
	}
}

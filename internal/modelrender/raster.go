package modelrender

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"strconv"
)

const (
	// maxTriangles limits the models that get a thumbnail: 3 million triangles are a 150 MB
	// binary STL file and take 108 MB of memory while the thumbnail is drawn
	maxTriangles = 3_000_000
	// defaultMaxModelBytes limits the STL files that are rendered and read for a thumbnail
	defaultMaxModelBytes = 256 << 20
)

var (
	errEmptyModel    = errors.New("the model is empty")
	errInvalidSTL    = errors.New("not an STL file")
	errModelTooLarge = fmt.Errorf("the model has more than %d triangles", maxTriangles)
)

// the colour of the model in thumbnails, a neutral blue grey that works on light and dark
// backgrounds
var baseColor = [3]float64{0x8f, 0xa8, 0xc8}

type vec [3]float64

func (a vec) sub(b vec) vec       { return vec{a[0] - b[0], a[1] - b[1], a[2] - b[2]} }
func (a vec) dot(b vec) float64   { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }
func (a vec) scale(f float64) vec { return vec{a[0] * f, a[1] * f, a[2] * f} }
func (a vec) add(b vec) vec       { return vec{a[0] + b[0], a[1] + b[1], a[2] + b[2]} }
func (a vec) cross(b vec) vec {
	return vec{a[1]*b[2] - a[2]*b[1], a[2]*b[0] - a[0]*b[2], a[0]*b[1] - a[1]*b[0]}
}
func (a vec) normalize() vec {
	l := math.Sqrt(a.dot(a))
	if l == 0 {
		return a
	}
	return a.scale(1 / l)
}

// triangle is three vertices in single precision, like in binary STL files
type triangle [3][3]float32

func (t triangle) vertices() [3]vec {
	var v [3]vec
	for i := range 3 {
		v[i] = vec{float64(t[i][0]), float64(t[i][1]), float64(t[i][2])}
	}
	return v
}

// parseSTL reads the triangles of a binary or ASCII STL file of the given size. It streams,
// only the triangles are held in memory.
func parseSTL(r io.Reader, size int64) ([]triangle, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	header, err := br.Peek(84)
	if err == nil {
		n := int64(binary.LittleEndian.Uint32(header[80:84]))
		if size == 84+50*n {
			return parseBinarySTL(br, n)
		}
	}
	start, _ := br.Peek(512)
	if !bytes.HasPrefix(bytes.TrimLeft(start, " \t\r\n"), []byte("solid")) {
		return nil, errInvalidSTL
	}
	return parseASCIISTL(br)
}

func parseBinarySTL(r io.Reader, n int64) ([]triangle, error) {
	if n > maxTriangles {
		return nil, errModelTooLarge
	}
	if _, err := io.CopyN(io.Discard, r, 84); err != nil {
		return nil, errInvalidSTL
	}
	tris := make([]triangle, n)
	var rec [50]byte
	for i := range tris {
		if _, err := io.ReadFull(r, rec[:]); err != nil {
			return nil, errInvalidSTL
		}
		for v := range 3 {
			for c := range 3 {
				// after the normal
				tris[i][v][c] = math.Float32frombits(binary.LittleEndian.Uint32(rec[12+12*v+4*c:]))
			}
		}
	}
	return tris, nil
}

func parseASCIISTL(r io.Reader) ([]triangle, error) {
	var tris []triangle
	var cur triangle
	n := 0
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fields := bytes.Fields(sc.Bytes())
		if len(fields) != 4 || string(fields[0]) != "vertex" {
			continue
		}
		for c := range 3 {
			f, err := strconv.ParseFloat(string(fields[c+1]), 32)
			if err != nil {
				return nil, errInvalidSTL
			}
			cur[n][c] = float32(f)
		}
		if n++; n == 3 {
			if len(tris) >= maxTriangles {
				return nil, errModelTooLarge
			}
			tris = append(tris, cur)
			n = 0
		}
	}
	if sc.Err() != nil || n != 0 {
		return nil, errInvalidSTL
	}
	return tris, nil
}

// renderPNG draws the triangles of a model as a shaded PNG whose longer side is size pixels,
// with a transparent background. The camera looks from the front right and above, with Z up,
// like the default view of OpenSCAD and most slicers.
func renderPNG(tris []triangle, size int) ([]byte, error) {
	if len(tris) == 0 {
		return nil, errEmptyModel
	}
	// the camera: toView points from the model to the viewer
	toView := vec{0.6, -1, 0.75}.normalize()
	right := toView.scale(-1).cross(vec{0, 0, 1}).normalize()
	up := right.cross(toView.scale(-1)).normalize()
	keyLight := right.scale(-0.5).add(up.scale(0.8)).add(toView).normalize()
	fillLight := right.scale(0.7).add(up.scale(-0.2)).add(toView.scale(0.5)).normalize()

	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, ft := range tris {
		t := ft.vertices()
		for _, v := range t {
			x, y := v.dot(right), v.dot(up)
			if math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) {
				return nil, errInvalidSTL
			}
			minX, maxX = min(minX, x), max(maxX, x)
			minY, maxY = min(minY, y), max(maxY, y)
		}
	}
	w, h := maxX-minX, maxY-minY
	longer := max(w, h)
	if longer <= 0 {
		return nil, errEmptyModel
	}

	// supersampling smooths the edges
	ss := 2
	if size <= 256 {
		ss = 4
	}
	full := float64(size * ss)
	pad := 0.04 * full
	scale := (full - 2*pad) / longer
	width := max(ss, min(size*ss, int(math.Ceil(w*scale+2*pad))))
	height := max(ss, min(size*ss, int(math.Ceil(h*scale+2*pad))))
	// whole output pixels
	width -= width % ss
	height -= height % ss
	offX := (float64(width) - w*scale) / 2
	offY := (float64(height) - h*scale) / 2

	depth := make([]float32, width*height)
	for i := range depth {
		depth[i] = float32(math.Inf(-1))
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))

	for _, ft := range tris {
		t := ft.vertices()
		n := t[1].sub(t[0]).cross(t[2].sub(t[0])).normalize()
		if n == (vec{}) {
			continue
		}
		if n.dot(toView) < 0 {
			// both sides are lit, STL files often have inconsistent winding
			n = n.scale(-1)
		}
		light := 0.32 + 0.58*max(0, n.dot(keyLight)) + 0.22*max(0, n.dot(fillLight))
		light = min(light, 1)
		r := uint8(baseColor[0] * light)
		g := uint8(baseColor[1] * light)
		b := uint8(baseColor[2] * light)

		var px, py, pz [3]float64
		for i, v := range t {
			px[i] = (v.dot(right)-minX)*scale + offX
			py[i] = (maxY-v.dot(up))*scale + offY
			pz[i] = v.dot(toView)
		}
		area := edge(px[0], py[0], px[1], py[1], px[2], py[2])
		if math.Abs(area) < 1e-12 {
			continue
		}
		x0 := max(0, int(math.Floor(min(px[0], px[1], px[2]))))
		x1 := min(width-1, int(math.Ceil(max(px[0], px[1], px[2]))))
		y0 := max(0, int(math.Floor(min(py[0], py[1], py[2]))))
		y1 := min(height-1, int(math.Ceil(max(py[0], py[1], py[2]))))
		for y := y0; y <= y1; y++ {
			cy := float64(y) + 0.5
			for x := x0; x <= x1; x++ {
				cx := float64(x) + 0.5
				w0 := edge(px[1], py[1], px[2], py[2], cx, cy) / area
				w1 := edge(px[2], py[2], px[0], py[0], cx, cy) / area
				w2 := 1 - w0 - w1
				if w0 < 0 || w1 < 0 || w2 < 0 {
					continue
				}
				z := float32(w0*pz[0] + w1*pz[1] + w2*pz[2])
				i := y*width + x
				if z <= depth[i] {
					continue
				}
				depth[i] = z
				o := img.PixOffset(x, y)
				img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = r, g, b, 0xff
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, downsample(img, ss)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// edge is twice the signed area of the triangle a, b, p
func edge(ax, ay, bx, by, px, py float64) float64 {
	return (bx-ax)*(py-ay) - (by-ay)*(px-ax)
}

// downsample averages blocks of f×f pixels. The pixels are premultiplied, so the edges
// against the transparent background get no dark fringe.
func downsample(src *image.RGBA, f int) *image.RGBA {
	w, h := src.Bounds().Dx()/f, src.Bounds().Dy()/f
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	n := uint32(f * f) //nolint:gosec // f is 2 or 4
	for y := range h {
		for x := range w {
			var sum [4]uint32
			for dy := range f {
				o := src.PixOffset(x*f, y*f+dy)
				for range f {
					for c := range 4 {
						sum[c] += uint32(src.Pix[o+c])
					}
					o += 4
				}
			}
			o := dst.PixOffset(x, y)
			for c := range 4 {
				dst.Pix[o+c] = uint8((sum[c] + n/2) / n) //nolint:gosec // an average of bytes
			}
		}
	}
	return dst
}

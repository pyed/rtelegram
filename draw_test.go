package main

import (
	"image"
	"image/color"
	"math"
	"strconv"
	"strings"
	"testing"
)

var testInk = color.RGBA{200, 100, 50, 255}

func testCanvas(width, height float64) canvas {
	return newCanvas(width, height, 2, color.RGBA{A: 255})
}

// inked returns the pixels of a canvas that are not black.
func inked(c canvas) map[image.Point]bool {
	found := make(map[image.Point]bool)
	for y := range c.Rect.Dy() {
		for x := range c.Rect.Dx() {
			if c.RGBAAt(x, y) != (color.RGBA{A: 255}) {
				found[image.Pt(x, y)] = true
			}
		}
	}
	return found
}

// extent is the smallest rectangle around points.
func extent(points map[image.Point]bool) (around image.Rectangle) {
	for p := range points {
		around = around.Union(image.Rectangle{Min: p, Max: p.Add(image.Pt(1, 1))})
	}
	return around
}

func TestRectangleFillsItsPixels(t *testing.T) {
	c := testCanvas(20, 10)
	c.rectangle(point{2, 3}, point{6, 4.5}, testInk)
	drawn := inked(c)
	if len(drawn) != 8*3 || extent(drawn) != image.Rect(4, 6, 12, 9) || c.RGBAAt(4, 6) != testInk {
		t.Fatalf("%d pixels in %v, the first %v", len(drawn), extent(drawn), c.RGBAAt(4, 6))
	}
	// Half a pixel is half as bright.
	c = testCanvas(20, 10)
	c.rectangle(point{2, 3}, point{4, 3.25}, testInk)
	if got := c.RGBAAt(5, 6); got != (color.RGBA{100, 50, 25, 255}) {
		t.Fatalf("a pixel covered by half = %v", got)
	}
	// What is outside of the picture is left out.
	c.rectangle(point{-50, -50}, point{100, 100}, testInk)
	if drawn := inked(c); len(drawn) != 40*20 {
		t.Fatalf("%d pixels", len(drawn))
	}
}

// A column is round at its end, and square at its base, up as well as down.
func TestColumn(t *testing.T) {
	for _, end := range []float64{2, 38} {
		c := testCanvas(20, 40)
		c.column(4, 14, 20, end, 4, testInk)
		base, tip := 39, 4
		if end > 20 {
			base, tip = 40, 75
		}
		for _, x := range []int{8, 27} {
			if c.RGBAAt(x, base) != testInk {
				t.Errorf("to %v: the corner at the base is %v", end, c.RGBAAt(x, base))
			}
			if c.RGBAAt(x, tip) != (color.RGBA{A: 255}) {
				t.Errorf("to %v: the corner at the end is %v", end, c.RGBAAt(x, tip))
			}
		}
		if c.RGBAAt(18, tip) != testInk {
			t.Errorf("to %v: the end is %v", end, c.RGBAAt(18, tip))
		}
		if got, want := extent(inked(c)), image.Rect(8, min(base+1, tip), 28, max(base+1, tip+1)); end < 20 && got != want {
			t.Errorf("to %v: it fills %v, not %v", end, got, want)
		}
	}
	// One that is lower than its corners are round is still that high.
	c := testCanvas(20, 40)
	c.column(4, 14, 20, 19, 4, testInk)
	if got := extent(inked(c)); got != image.Rect(8, 38, 28, 40) {
		t.Errorf("a low one fills %v", got)
	}
}

func TestLines(t *testing.T) {
	c := testCanvas(40, 40)
	c.lines(testInk, 2, []point{{5, 5}, {30, 5}, {30, 25}})
	for _, at := range []image.Point{{10, 10}, {58, 10}, {60, 48}, {59, 11}} {
		if c.RGBAAt(at.X, at.Y) != testInk {
			t.Errorf("%v = %v", at, c.RGBAAt(at.X, at.Y))
		}
	}
	// Its corner is round, and no pixel is painted twice there.
	if got := c.RGBAAt(61, 8); got == testInk {
		t.Errorf("the outer corner = %v", got)
	}
	if got := extent(inked(c)); got != image.Rect(8, 8, 62, 52) {
		t.Errorf("it fills %v", got)
	}

	// A line through one point is a dot, as large as the pen.
	c = testCanvas(20, 20)
	c.lines(testInk, 8, []point{{10, 10}})
	dot := inked(c)
	if got := extent(dot); got != image.Rect(12, 12, 28, 28) || c.RGBAAt(20, 20) != testInk || dot[image.Pt(13, 13)] {
		t.Errorf("a dot fills %v", got)
	}
	if area := math.Pi * 8 * 8; math.Abs(float64(len(dot))-area) > area/8 {
		t.Errorf("a dot has %d pixels", len(dot))
	}
}

// Below a point there is nothing.
func TestAreaOfAPoint(t *testing.T) {
	c := testCanvas(20, 20)
	c.area([]point{{10, 5}}, 15, testInk, 0.5)
	c.area(nil, 15, testInk, 0.5)
	if ink := inked(c); len(ink) > 0 {
		t.Errorf("%d pixels have ink", len(ink))
	}
}

// An area is what is below a line, down to the base, for lines that go up and
// down.
func TestArea(t *testing.T) {
	c := testCanvas(60, 40)
	line := []point{{10, 30}, {20, 10}, {30, 20}, {50, 20}}
	c.area(line, 35, testInk, 0.5)
	half := color.RGBA{100, 50, 25, 255}
	edge := func(x float64) float64 {
		for i := 1; i < len(line); i++ {
			if from, to := line[i-1], line[i]; x <= to.x {
				return from.y + (to.y-from.y)*(x-from.x)/(to.x-from.x)
			}
		}
		return 0
	}
	for x := range c.Rect.Dx() {
		for y := range c.Rect.Dy() {
			at := point{(float64(x) + 0.5) / 2, (float64(y) + 0.5) / 2}
			want := color.RGBA{A: 255}
			if at.x > 10 && at.x < 50 && at.y < 35 {
				if off := at.y - edge(at.x); off > 0.6 {
					want = half
				} else if off > -0.6 {
					continue // the edge
				}
			}
			if got := c.RGBAAt(x, y); got != want {
				t.Fatalf("at %v = %v, want %v", at, got, want)
			}
		}
	}
}

func TestTextIsPlaced(t *testing.T) {
	const size, text = 10, "Hdl 08 dB"
	width := textWidth(size, text)
	for align, left := range map[float64]float64{0: 100, 0.5: 100 - width/2, 1: 100 - width} {
		c := testCanvas(200, 40)
		c.text(100, 30, size, align, testInk, text)
		got := extent(inked(c))
		// A pen's half width goes around.
		pen := strokeWidth * size / capHeight
		want := [4]float64{2 * (left - pen/2), 2 * (30 - size - pen/2), 2 * (left + width + pen/2), 2 * (30 + pen/2)}
		for i, side := range []int{got.Min.X, got.Min.Y, got.Max.X, got.Max.Y} {
			if math.Abs(float64(side)-want[i]) > 1.5 {
				t.Errorf("aligned %v it fills %v, not %v", align, got, want)
				break
			}
		}
	}
	if got := textWidth(size, ""); got != 0 {
		t.Errorf("no text is %v wide", got)
	}
}

// Each letter's shape can be read, and is within the letter.
func TestGlyphs(t *testing.T) {
	for letter, shape := range glyphShapes {
		glyph := parseGlyph(shape)
		var words, points int
		for _, word := range strings.Fields(shape) {
			if _, err := strconv.ParseFloat(strings.TrimLeft(word, "mla"), 64); err != nil {
				t.Errorf("%q: %s", letter, err)
			}
			if strings.ContainsAny(word[:1], "mla") {
				words++
			}
		}
		if glyph.width <= 0 || len(glyph.strokes) == 0 != (letter == ' ') {
			t.Errorf("%q is %v wide, with %d strokes", letter, glyph.width, len(glyph.strokes))
		}
		for _, stroke := range glyph.strokes {
			points += len(stroke)
			for _, p := range stroke {
				if p.x < -0.1 || p.x > glyph.width+0.1 || p.y < -2.1 || p.y > capHeight+0.1 {
					t.Errorf("%q: %v is outside of it", letter, p)
				}
			}
		}
		if points < words {
			t.Errorf("%q: %d points of %d commands", letter, points, words)
		}
	}
	if got := glyphFor('Ж'); len(got.strokes) != 1 || got.width != noGlyph.width {
		t.Errorf("a letter without a shape = %v", got)
	}
	if arc := parseGlyph("2 a1 1 1 1 0 360"); len(arc.strokes) != 1 || len(arc.strokes[0]) != 41 || arc.strokes[0][10].y != 2 {
		t.Errorf("an arc = %v", arc)
	}
}

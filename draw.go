package main

import (
	"image"
	"image/color"
	"math"
	"slices"
	"strconv"
	"strings"
)

// A canvas is a picture in the making. Places and sizes on it are in points,
// of which each is scale pixels wide.
type canvas struct {
	*image.RGBA
	scale float64
}

func newCanvas(width, height, scale float64, background color.RGBA) canvas {
	c := canvas{image.NewRGBA(image.Rect(0, 0, int(width*scale), int(height*scale))), scale}
	for i := 0; i < len(c.Pix); i += 4 {
		c.Pix[i], c.Pix[i+1], c.Pix[i+2], c.Pix[i+3] = background.R, background.G, background.B, 255
	}
	return c
}

// A point is a place, from the top left corner.
type point struct{ x, y float64 }

// A mask is how much of each pixel in an area shapes cover.
type mask struct {
	area  image.Rectangle
	cover []float64
}

// pixels are those around the rectangle from low to high.
func (c canvas) pixels(low, high point) image.Rectangle {
	return image.Rect(int(math.Floor(low.x*c.scale))-1, int(math.Floor(low.y*c.scale))-1,
		int(math.Ceil(high.x*c.scale))+1, int(math.Ceil(high.y*c.scale))+1).Intersect(c.Rect)
}

func (c canvas) mask(low, high point) mask {
	area := c.pixels(low, high)
	return mask{area, make([]float64, area.Dx()*area.Dy())}
}

// shape adds one to a mask, inside the rectangle from low to high. distance
// is how far a point is from its edge, less than 0 inside, so that the pixels
// on the edge are covered in part.
func (c canvas) shape(m mask, low, high point, distance func(point) float64) {
	area := c.pixels(low, high).Intersect(m.area)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		row := m.cover[(y-m.area.Min.Y)*m.area.Dx():]
		for x := area.Min.X; x < area.Max.X; x++ {
			at := point{(float64(x) + 0.5) / c.scale, (float64(y) + 0.5) / c.scale}
			row[x-m.area.Min.X] = max(row[x-m.area.Min.X], min(0.5-distance(at)*c.scale, 1))
		}
	}
}

// paint colors what a mask covers. opacity is 1 for solid ink.
func (c canvas) paint(m mask, ink color.RGBA, opacity float64) {
	for i, cover := range m.cover {
		if cover *= opacity; cover > 0 {
			pixel := c.Pix[c.PixOffset(m.area.Min.X+i%m.area.Dx(), m.area.Min.Y+i/m.area.Dx()):]
			for i, value := range [3]uint8{ink.R, ink.G, ink.B} {
				pixel[i] = uint8(math.Round(float64(pixel[i])*(1-cover) + float64(value)*cover))
			}
		}
	}
}

// bounds are the corners of a rectangle around points, with room for a pen.
func bounds(points []point, pen float64) (low, high point) {
	low, high = point{math.Inf(1), math.Inf(1)}, point{math.Inf(-1), math.Inf(-1)}
	for _, p := range points {
		low = point{min(low.x, p.x-pen/2), min(low.y, p.y-pen/2)}
		high = point{max(high.x, p.x+pen/2), max(high.y, p.y+pen/2)}
	}
	return low, high
}

// lines draws lines, each through some points, with round ends and corners. A
// line through one point is a dot.
func (c canvas) lines(ink color.RGBA, pen float64, lines ...[]point) {
	m := c.mask(bounds(slices.Concat(lines...), pen))
	for _, line := range lines {
		for i, to := range line {
			from := line[max(i-1, 0)]
			low, high := bounds([]point{from, to}, pen)
			c.shape(m, low, high, func(p point) float64 { return distanceToLine(p, from, to) - pen/2 })
		}
	}
	c.paint(m, ink, 1)
}

// distanceToLine is how far p is from the line between two points.
func distanceToLine(p, from, to point) float64 {
	along, at := point{to.x - from.x, to.y - from.y}, 0.0
	if length := along.x*along.x + along.y*along.y; length > 0 {
		at = min(max(((p.x-from.x)*along.x+(p.y-from.y)*along.y)/length, 0), 1)
	}
	return math.Hypot(p.x-from.x-at*along.x, p.y-from.y-at*along.y)
}

// rectangle draws one with sharp corners.
func (c canvas) rectangle(low, high point, ink color.RGBA) {
	m := c.mask(low, high)
	c.shape(m, low, high, func(p point) float64 { return max(low.x-p.x, p.x-high.x, low.y-p.y, p.y-high.y) })
	c.paint(m, ink, 1)
}

// column draws one from base to end, up or down, with round corners at the
// end.
func (c canvas) column(left, right, base, end, radius float64, ink color.RGBA) {
	length, middle, half := math.Abs(end-base), (left+right)/2, (right-left)/2
	radius = min(radius, half, length)
	low, high := point{left, min(base, end)}, point{right, max(base, end)}
	m := c.mask(low, high)
	c.shape(m, low, high, func(p point) float64 {
		along := p.y - base
		if end < base {
			along = -along
		}
		x, y := math.Abs(p.x-middle)-half+radius, along-length+radius
		return max(math.Hypot(max(x, 0), max(y, 0))+min(max(x, y), 0)-radius, -along)
	})
	c.paint(m, ink, 1)
}

// area colors what is between a line, whose points go from left to right, and
// base below it. There is nothing below a single point.
func (c canvas) area(line []point, base float64, ink color.RGBA, opacity float64) {
	if len(line) < 2 {
		return
	}
	low, high := bounds(line, 0)
	high.y = base
	m, i := c.mask(low, high), 1
	c.shape(m, low, high, func(p point) float64 {
		for i = max(i, 1); i > 1 && line[i-1].x > p.x; i-- {
		}
		for i < len(line)-1 && line[i].x < p.x {
			i++
		}
		from, to := line[i-1], line[i]
		edge := from.y + (to.y-from.y)*min(max((p.x-from.x)/max(to.x-from.x, 1e-9), 0), 1)
		return max(edge-p.y, p.y-base, low.x-p.x, p.x-high.x)
	})
	c.paint(m, ink, opacity)
}

// text writes a line of text with its baseline at y. size is the height of
// its capitals. align is 0 for text that begins at x, 0.5 for text around it,
// and 1 for text that ends there.
func (c canvas) text(x, y, size, align float64, ink color.RGBA, text string) {
	unit := size / capHeight
	x -= align * textWidth(size, text)
	for _, letter := range text {
		shape := glyphFor(letter)
		strokes := make([][]point, len(shape.strokes))
		for i, stroke := range shape.strokes {
			for _, p := range stroke {
				strokes[i] = append(strokes[i], point{x + p.x*unit, y - p.y*unit})
			}
		}
		if len(strokes) > 0 {
			c.lines(ink, strokeWidth*unit, strokes...)
		}
		x += (shape.width + letterSpace) * unit
	}
}

// textWidth is how wide text is at a size.
func textWidth(size float64, text string) float64 {
	var width float64
	for _, letter := range text {
		width += glyphFor(letter).width + letterSpace
	}
	return max(width-letterSpace, 0) * size / capHeight
}

// The letters are drawn with a pen of one width. Their strokes are given in
// units of which a capital is 7 high, from the left end of the baseline.
const (
	capHeight   = 7
	strokeWidth = 0.95
	letterSpace = 1.75
)

type glyph struct {
	width   float64
	strokes [][]point
}

// glyphShapes are the widths and strokes of the letters that graphs are written
// with, which TestGraphHasItsLetters checks. "m X Y" begins a stroke, "l
// X Y" draws a line, and "a X Y RX RY FROM TO" an arc of the ellipse around X
// Y, between two angles in degrees, against the clock when TO is the larger.
var glyphShapes = map[rune]string{
	' ': "2",
	'0': "4.4 a2.2 3.5 2.2 3.5 0 360",
	'1': "4.4 m0.9 5.4 l2.7 7 l2.7 0",
	'2': "4.4 a2.2 4.9 2.1 2.1 165 -38 l0.1 0 l4.4 0",
	'3': "4.4 a2.1 5.3 1.85 1.7 155 -90 a2.1 1.8 2.25 1.8 90 -155",
	'4': "4.6 m3.4 0 l3.4 7 l0 2 l4.6 2",
	'5': "4.4 m4 7 l0.8 7 l0.4 3.8 a2.05 2.25 2.3 2.25 137 -150",
	'6': "4.4 m3.5 7 a3.9 2.2 3.9 4.8 100 180 a2.2 2.2 2.2 2.2 180 540",
	'7': "4.4 m0 7 l4.4 7 l1.5 0",
	'8': "4.4 a2.2 5.35 1.85 1.65 0 360 m4.4 1.85 a2.2 1.85 2.2 1.85 0 360",
	'9': "4.4 m0.9 0 a0.5 4.8 3.9 4.8 -80 0 a2.2 4.8 2.2 2.2 0 360",
	'.': "0.5 m0.25 0.1 l0.25 0.2",
	',': "0.6 m0.4 0.2 l0 -1.1",
	'A': "5.4 m0 0 l2.7 7 l5.4 0 m1 2.3 l4.4 2.3",
	'B': "4.6 m0 3.7 l2.6 3.7 m0 0 l0 7 l2.5 7 a2.5 5.35 1.8 1.65 90 -90 m2.5 3.7 a2.6 1.85 2 1.85 90 -90 l0 0",
	'D': "5.2 m0 0 l0 7 l1.9 7 a1.9 3.5 3.3 3.5 90 -90 l0 0",
	'E': "4.1 m4.1 0 l0 0 l0 7 l4.1 7 m0 3.6 l3.6 3.6",
	'F': "4.1 m0 0 l0 7 l4.1 7 m0 3.6 l3.6 3.6",
	'G': "5.8 a3 3.5 3 3.5 48 322 l5.4 3.2 l3.4 3.2",
	'J': "3.3 m3.3 7 l3.3 1.9 a1.65 1.9 1.65 1.9 0 -160",
	'K': "4.8 m0 0 l0 7 m4.5 7 l0 2.5 m1.8 4.3 l4.8 0",
	'M': "6 m0 0 l0 7 l3 2 l6 7 l6 0",
	'N': "4.9 m0 0 l0 7 l4.9 0 l4.9 7",
	'O': "6.2 a3.1 3.5 3.1 3.5 0 360",
	'P': "4.3 m0 0 l0 7 l2.4 7 a2.4 5.1 1.9 1.9 90 -90 l0 3.2",
	'S': "4.6 a2.35 5.25 2 1.75 35 270 a2.3 1.75 2.3 1.75 90 -150",
	'T': "5 m0 7 l5 7 m2.5 7 l2.5 0",
	'U': "5 m0 7 l0 2.5 a2.5 2.5 2.5 2.5 180 360 l5 7",
	'a': "4.1 a2.05 2.5 2.05 2.5 0 360 m4.1 5 l4.1 0",
	'b': "4.1 a2.05 2.5 2.05 2.5 0 360 m0 7 l0 0",
	'c': "3.9 a2.15 2.5 2.15 2.5 48 312",
	'd': "4.1 a2.05 2.5 2.05 2.5 0 360 m4.1 7 l4.1 0",
	'e': "4.2 m0.1 2.6 l4.2 2.6 a2.1 2.5 2.1 2.5 2 312",
	'f': "2.7 m1 0 l1 5.4 a2.6 5.4 1.6 1.6 180 90 m0 4.9 l2.6 4.9",
	'g': "4.1 a2.05 2.5 2.05 2.5 0 360 m4.1 5 l4.1 -0.3 a2.1 -0.3 2 1.7 0 -150",
	'h': "3.8 m0 0 l0 7 m0 3 a1.9 3.05 1.9 1.95 180 0 l3.8 0",
	'i': "0.4 m0.2 0 l0.2 5 m0.2 6.85 l0.2 6.95",
	'k': "3.9 m0 0 l0 7 m3.6 5 l0 1.7 m1.5 3.1 l3.9 0",
	'l': "0.4 m0.2 0 l0.2 7",
	'n': "3.8 m0 0 l0 5 m0 3 a1.9 3.05 1.9 1.95 180 0 l3.8 0",
	'o': "4.3 a2.15 2.5 2.15 2.5 0 360",
	'p': "4.1 a2.05 2.5 2.05 2.5 0 360 m0 5 l0 -2",
	'r': "2.4 m0 0 l0 5 m0 2.9 a1.9 2.9 1.9 2.1 180 75",
	's': "3.7 a1.9 3.75 1.65 1.25 32 270 a1.85 1.25 1.85 1.25 90 -150",
	't': "2.6 m1 6.6 l1 1.4 a2.4 1.4 1.4 1.4 180 280 m0 4.9 l2.5 4.9",
	'u': "3.8 m0 5 l0 1.95 a1.9 1.95 1.9 1.95 180 360 l3.8 5 m3.8 2 l3.8 0",
	'v': "4 m0 5 l2 0 l4 5",
	'w': "6 m0 5 l1.5 0 l3 4.5 l4.5 0 l6 5",
	'y': "4 m0 5 l2.05 0 m4 5 l1.2 -2",
}

// glyphs are the letters, and noGlyph stands for any other.
var (
	glyphs  = parseGlyphs(glyphShapes)
	noGlyph = glyph{4, [][]point{{{0, 0}, {0, 7}, {4, 7}, {4, 0}, {0, 0}}}}
)

func glyphFor(letter rune) glyph {
	if shape, ok := glyphs[letter]; ok {
		return shape
	}
	return noGlyph
}

func parseGlyphs(shapes map[rune]string) map[rune]glyph {
	parsed := make(map[rune]glyph, len(shapes))
	for letter, shape := range shapes {
		parsed[letter] = parseGlyph(shape)
	}
	return parsed
}

// parseGlyph reads a shape of glyphShapes.
func parseGlyph(shape string) glyph {
	const arcStep = 9.0 // degrees
	words := strings.Fields(shape)
	numbers := func(first string, count int) []float64 {
		read := make([]float64, 0, count)
		for _, word := range append([]string{first}, words[:count-1]...) {
			number, _ := strconv.ParseFloat(word, 64) // the tests read them all
			read = append(read, number)
		}
		words = words[count-1:]
		return read
	}
	var g glyph
	g.width, _ = strconv.ParseFloat(words[0], 64)
	words = words[1:]
	var stroke []point
	end := func() {
		if len(stroke) > 0 {
			g.strokes = append(g.strokes, stroke)
		}
		stroke = nil
	}
	for len(words) > 0 {
		word := words[0]
		words = words[1:]
		switch command, first := word[0], word[1:]; command {
		case 'm':
			end()
			at := numbers(first, 2)
			stroke = []point{{at[0], at[1]}}
		case 'l':
			to := numbers(first, 2)
			stroke = append(stroke, point{to[0], to[1]})
		case 'a':
			arc := numbers(first, 6)
			steps := math.Ceil(math.Abs(arc[5]-arc[4]) / arcStep)
			for i := range int(steps) + 1 {
				angle := (arc[4] + (arc[5]-arc[4])*float64(i)/steps) * math.Pi / 180
				stroke = append(stroke, point{arc[0] + arc[2]*math.Cos(angle), arc[1] + arc[3]*math.Sin(angle)})
			}
		}
	}
	end()
	return g
}

// Package avatar draws and prepares account pictures: a deterministic
// geometric "Slice Strata" picture generated from the account's name for
// accounts without an uploaded one, and the normalized square PNG an uploaded
// picture is stored as.
package avatar

import (
	"bytes"
	"crypto/sha256"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
)

const (
	// PixelSize is the generated picture's width and height in pixels.
	PixelSize = 240
)

type strataPalette struct {
	base, mid, bright, accent color.RGBA
}

// curatedPalettes are 16 perceptually balanced palettes (deep ground, mid slab,
// luminous primary slice, crisp accent) tuned to read cleanly at 16px..80px on
// both light and dark surfaces.
var curatedPalettes = [...]strataPalette{
	{rgb(0x0F, 0x17, 0x2A), rgb(0x25, 0x63, 0xEB), rgb(0x38, 0xBD, 0xF8), rgb(0xF8, 0xFA, 0xFC)}, // Cobalt / Sky / Ice
	{rgb(0x05, 0x2E, 0x2B), rgb(0x0D, 0x94, 0x88), rgb(0x2D, 0xD4, 0xBF), rgb(0xF0, 0xFD, 0xFA)}, // Deep Teal / Mint
	{rgb(0x1E, 0x1B, 0x4B), rgb(0x4F, 0x46, 0xE5), rgb(0x81, 0x8C, 0xF8), rgb(0xFD, 0xE6, 0x8A)}, // Indigo / Periwinkle / Gold
	{rgb(0x2E, 0x10, 0x65), rgb(0x7C, 0x3A, 0xED), rgb(0xC0, 0x84, 0xFC), rgb(0xFD, 0xE0, 0x47)}, // Violet / Orchid / Sun
	{rgb(0x1F, 0x12, 0x29), rgb(0xBE, 0x18, 0x5D), rgb(0xF4, 0x72, 0xB6), rgb(0xFE, 0xF0, 0x8A)}, // Berry / Rose / Lemon
	{rgb(0x27, 0x11, 0x0B), rgb(0xEA, 0x58, 0x0C), rgb(0xFB, 0x92, 0x3C), rgb(0xFE, 0xF3, 0xC7)}, // Terracotta / Ember / Cream
	{rgb(0x14, 0x26, 0x1C), rgb(0x16, 0xA3, 0x4A), rgb(0x4A, 0xDE, 0x80), rgb(0xEC, 0xFC, 0xCB)}, // Forest / Emerald / Lime
	{rgb(0x0C, 0x1F, 0x33), rgb(0x02, 0x84, 0xC7), rgb(0x22, 0xD3, 0xEE), rgb(0xFC, 0xA5, 0xA5)}, // Ocean / Cyan / Coral
	{rgb(0x29, 0x15, 0x28), rgb(0x93, 0x33, 0xEA), rgb(0xE8, 0x79, 0xF9), rgb(0x67, 0xE8, 0xF9)}, // Plum / Magenta / Aqua
	{rgb(0x1C, 0x19, 0x17), rgb(0xD9, 0x77, 0x06), rgb(0xFB, 0xBF, 0x24), rgb(0xFE, 0xF9, 0xC3)}, // Obsidian / Amber / Sand
	{rgb(0x11, 0x18, 0x27), rgb(0xE1, 0x1D, 0x48), rgb(0xFB, 0x71, 0x85), rgb(0xBA, 0xE6, 0xFD)}, // Slate / Crimson / Sky
	{rgb(0x0B, 0x25, 0x20), rgb(0x05, 0x96, 0x69), rgb(0x34, 0xD3, 0x99), rgb(0xFD, 0xBA, 0x74)}, // Pine / Jade / Apricot
	{rgb(0x17, 0x25, 0x54), rgb(0x3B, 0x82, 0xF6), rgb(0x60, 0xA5, 0xFA), rgb(0xF4, 0x72, 0xB6)}, // Midnight / Azure / Pink
	{rgb(0x2A, 0x17, 0x10), rgb(0xC2, 0x41, 0x0C), rgb(0xF5, 0x9E, 0x0B), rgb(0xE0, 0xF2, 0xFE)}, // Copper / Ochre / Mist
	{rgb(0x1E, 0x29, 0x3B), rgb(0x08, 0x91, 0xB2), rgb(0x38, 0xBD, 0xF8), rgb(0xA7, 0xF3, 0xD0)}, // Steel / Cerulean / Mint
	{rgb(0x23, 0x14, 0x38), rgb(0x6D, 0x28, 0xD9), rgb(0xF4, 0x3F, 0x5E), rgb(0xFE, 0xF3, 0xC7)}, // Aubergine / Coral / Ivory
}

func rgb(r, g, b uint8) color.RGBA {
	return color.RGBA{R: r, G: g, B: b, A: 255}
}

type roundedRectLayer struct {
	cx, cy float64
	hw, hh float64
	radius float64
	col    color.RGBA
}

func newRoundedRect(x, y, w, h, r float64, col color.RGBA) roundedRectLayer {
	hw := w * 0.5
	hh := h * 0.5
	if r > hw {
		r = hw
	}
	if r > hh {
		r = hh
	}
	return roundedRectLayer{
		cx:     x + hw,
		cy:     y + hh,
		hw:     hw,
		hh:     hh,
		radius: r,
		col:    col,
	}
}

// sdRoundedBox returns the signed distance from (px, py) to a rounded box
// centered at (l.cx, l.cy) with half-extents (l.hw, l.hh) and corner radius.
func (l roundedRectLayer) sdf(px, py float64) float64 {
	qx := math.Abs(px-l.cx) - (l.hw - l.radius)
	qy := math.Abs(py-l.cy) - (l.hh - l.radius)
	outX := math.Max(qx, 0)
	outY := math.Max(qy, 0)
	return math.Hypot(outX, outY) + math.Min(math.Max(qx, qy), 0) - l.radius
}

// Pixel draws the generated Slice Strata picture of the named account as a PNG.
// The same name always gives the same picture (names are compared
// case-insensitively with whitespace trimmed), so it needs no storage: crisp
// diagonal cut planes and shifted geometric slabs rendered with analytical
// signed-distance anti-aliasing in a curated studio palette.
func Pixel(account string) []byte {
	sum := sha256.Sum256([]byte("gitslice-avatar-v2:" + strings.ToLower(strings.TrimSpace(account))))
	pal := curatedPalettes[int(sum[0])%len(curatedPalettes)]

	size := float64(PixelSize)
	half := size * 0.5
	span := size * 1.5
	gap := size * 0.036

	// Signature Gitslice diagonal cut orientation (+45° or -45° with ±12° hash variance).
	flip := -1.0
	if sum[1]&1 == 1 {
		flip = 1.0
	}
	angle := flip * (math.Pi/4 + (float64(sum[2]%25)-12)*(math.Pi/180))
	cosA, sinA := math.Cos(angle), math.Sin(angle)

	offset := (float64(sum[3]%24) - 12) / 100 * size
	shiftX := (float64(sum[4]%30) - 15) / 100 * size
	band1Y := -span * 0.5
	band1H := span*0.34 + offset*0.4
	band2Y := band1Y + band1H + gap
	band2H := size * (0.24 + float64(sum[5]%10)/100)
	band3Y := band2Y + band2H + gap
	splitX := (float64(sum[6]%44) - 22) / 100 * size

	layers := make([]roundedRectLayer, 0, 5)
	// Upper primary slab.
	layers = append(layers, newRoundedRect(-span*0.5, band1Y, span, band1H, 0, pal.mid))
	// Shifted luminous slice slab.
	layers = append(layers, newRoundedRect(-span*0.5+shiftX, band2Y, span*0.72, band2H, size*0.06, pal.bright))
	// Counter-slice accent pill beside the shifted slab.
	layers = append(layers, newRoundedRect(-span*0.5+shiftX+span*0.72+gap*1.2, band2Y, span*0.35, band2H, size*0.06, pal.accent))
	// Lower stepped companion slab.
	layers = append(layers, newRoundedRect(splitX, band3Y, span, span*0.4, size*0.05, pal.mid))
	// Signature highlight notch tucked along the upper cut edge.
	if sum[7]&1 == 0 {
		notchW := size * 0.24
		notchH := size * 0.11
		notchX := (float64(sum[8]%36)-18)/100*size - notchW*0.5
		notchY := band1Y + band1H - notchH - gap*0.8
		layers = append(layers, newRoundedRect(notchX, notchY, notchW, notchH, notchH*0.5, pal.accent))
	}

	img := image.NewNRGBA(image.Rect(0, 0, PixelSize, PixelSize))
	baseR, baseG, baseB := float64(pal.base.R), float64(pal.base.G), float64(pal.base.B)

	for y := 0; y < PixelSize; y++ {
		dy := float64(y) + 0.5 - half
		rowOff := y * img.Stride
		for x := 0; x < PixelSize; x++ {
			dx := float64(x) + 0.5 - half
			// Inverse-rotate pixel into slice-local coordinates (u, v).
			u := dx*cosA + dy*sinA
			v := -dx*sinA + dy*cosA

			r, g, b := baseR, baseG, baseB
			for i := range layers {
				d := layers[i].sdf(u, v)
				if d >= 0.5 {
					continue
				}
				if d <= -0.5 {
					r = float64(layers[i].col.R)
					g = float64(layers[i].col.G)
					b = float64(layers[i].col.B)
					continue
				}
				a := 0.5 - d
				inv := 1.0 - a
				r = float64(layers[i].col.R)*a + r*inv
				g = float64(layers[i].col.G)*a + g*inv
				b = float64(layers[i].col.B)*a + b*inv
			}

			off := rowOff + x*4
			img.Pix[off+0] = uint8(r + 0.5)
			img.Pix[off+1] = uint8(g + 0.5)
			img.Pix[off+2] = uint8(b + 0.5)
			img.Pix[off+3] = 255
		}
	}

	var out bytes.Buffer
	_ = (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&out, img)
	return out.Bytes()
}

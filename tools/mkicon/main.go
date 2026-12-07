// Command mkicon draws icon.ico (16..256 px, PNG entries) for PicoMountSSH:
// a disk drive with a link plug, so the app is recognisable in the taskbar.
package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
)

func inRoundRect(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	cx := math.Max(x0+r, math.Min(x, x1-r))
	cy := math.Max(y0+r, math.Min(y, y1-r))
	return (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r
}

func draw(n int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	const ss = 4 // supersampling
	for py := 0; py < n; py++ {
		for px := 0; px < n; px++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := (float64(px) + (float64(sx)+0.5)/ss) / float64(n)
					y := (float64(py) + (float64(sy)+0.5)/ss) / float64(n)
					var c color.NRGBA
					switch {
					// link: vertical bar and plug on top
					case inRoundRect(x, y, 0.44, 0.06, 0.56, 0.36, 0.03):
						c = color.NRGBA{46, 160, 90, 255}
					case inRoundRect(x, y, 0.30, 0.04, 0.70, 0.18, 0.05):
						c = color.NRGBA{46, 160, 90, 255}
					// drive body
					case inRoundRect(x, y, 0.06, 0.38, 0.94, 0.92, 0.10):
						if y > 0.70 {
							c = color.NRGBA{40, 72, 120, 255}
						} else {
							c = color.NRGBA{62, 108, 170, 255}
						}
						if inRoundRect(x, y, 0.70, 0.76, 0.84, 0.84, 0.03) {
							c = color.NRGBA{120, 230, 140, 255}
						}
					default:
						continue
					}
					r += float64(c.R)
					g += float64(c.G)
					b += float64(c.B)
					a += 255
				}
			}
			if a > 0 {
				k := a / 255
				img.SetNRGBA(px, py, color.NRGBA{uint8(r / k), uint8(g / k), uint8(b / k), uint8(a / (ss * ss))})
			}
		}
	}
	return img
}

func main() {
	sizes := []int{16, 20, 24, 32, 40, 48, 64, 128, 256}
	var pngs [][]byte
	for _, s := range sizes {
		var buf bytes.Buffer
		if err := png.Encode(&buf, draw(s)); err != nil {
			panic(err)
		}
		pngs = append(pngs, buf.Bytes())
	}
	var out bytes.Buffer
	binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for i, s := range sizes {
		w := uint8(s)
		if s >= 256 {
			w = 0
		}
		binary.Write(&out, binary.LittleEndian, struct {
			W, H, Colors, Res uint8
			Planes, Bpp       uint16
			Size, Offset      uint32
		}{w, w, 0, 0, 1, 32, uint32(len(pngs[i])), uint32(offset)})
		offset += len(pngs[i])
	}
	for _, p := range pngs {
		out.Write(p)
	}
	if err := os.WriteFile("icon.ico", out.Bytes(), 0o644); err != nil {
		panic(err)
	}
}

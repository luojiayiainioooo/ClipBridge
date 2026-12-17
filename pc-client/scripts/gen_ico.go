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

func drawIcon(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := color.NRGBA{15, 23, 42, 255}      // #0F172A
	green := color.NRGBA{16, 185, 129, 255} // #10B981
	white := color.NRGBA{255, 255, 255, 255}

	s := float64(size)
	rBg := s * 0.22
	inRounded := func(x, y, x0, y0, x1, y1, r float64) bool {
		if x < x0 || x > x1 || y < y0 || y > y1 {
			return false
		}
		cx, cy := x, y
		if x < x0+r {
			cx = x0 + r
		} else if x > x1-r {
			cx = x1 - r
		}
		if y < y0+r {
			cy = y0 + r
		} else if y > y1-r {
			cy = y1 - r
		}
		return math.Hypot(x-cx, y-cy) <= r
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5
			if !inRounded(fx, fy, 0, 0, s, s, rBg) {
				continue
			}
			c := bg
			// Clipboard green body
			if inRounded(fx, fy, s*0.24, s*0.24, s*0.76, s*0.84, s*0.07) {
				c = green
			}
			// Top clip bar
			if inRounded(fx, fy, s*0.37, s*0.16, s*0.63, s*0.30, s*0.04) {
				c = white
			}
			// Three crisp lines inside clipboard
			if inRounded(fx, fy, s*0.34, s*0.42, s*0.66, s*0.48, s*0.025) ||
				inRounded(fx, fy, s*0.34, s*0.54, s*0.58, s*0.60, s*0.025) ||
				inRounded(fx, fy, s*0.34, s*0.66, s*0.62, s*0.72, s*0.025) {
				c = white
			}
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func main() {
	sizes := []int{16, 32, 48, 256}
	pngs := make([][]byte, len(sizes))
	for i, sz := range sizes {
		pngs[i] = drawIcon(sz)
	}
	var out bytes.Buffer
	// ICONDIR header
	binary.Write(&out, binary.LittleEndian, uint16(0))
	binary.Write(&out, binary.LittleEndian, uint16(1))
	binary.Write(&out, binary.LittleEndian, uint16(len(sizes)))

	offset := uint32(6 + 16*len(sizes))
	for i, sz := range sizes {
		w := byte(sz)
		if sz == 256 {
			w = 0
		}
		out.WriteByte(w)
		out.WriteByte(w)
		out.WriteByte(0)
		out.WriteByte(0)
		binary.Write(&out, binary.LittleEndian, uint16(1))
		binary.Write(&out, binary.LittleEndian, uint16(32))
		binary.Write(&out, binary.LittleEndian, uint32(len(pngs[i])))
		binary.Write(&out, binary.LittleEndian, offset)
		offset += uint32(len(pngs[i]))
	}
	for _, p := range pngs {
		out.Write(p)
	}
	_ = os.WriteFile(os.Args[1], out.Bytes(), 0o644)
}

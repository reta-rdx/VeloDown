package tray

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
)

// RenderAppIconPNG generates a crisp rounded-square gradient VeloDown app icon PNG.
func RenderAppIconPNG(size int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fSize := float64(size)
	radius := fSize * 0.24

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			fx := float64(x) + 0.5
			fy := float64(y) + 0.5

			// Rounded square SDF
			dx := math.Abs(fx-fSize/2) - (fSize/2 - radius)
			dy := math.Abs(fy-fSize/2) - (fSize/2 - radius)
			outDist := math.Hypot(math.Max(dx, 0), math.Max(dy, 0)) + math.Min(math.Max(dx, dy), 0) - radius
			if outDist > 0.8 {
				continue
			}

			alpha := uint8(255)
			if outDist > -0.8 {
				a := (0.8 - outDist) / 1.6
				if a < 0 {
					a = 0
				} else if a > 1 {
					a = 1
				}
				alpha = uint8(a * 255)
			}

			// Electric indigo -> cyan diagonal gradient
			t := (fx + fy) / (2 * fSize)
			r := uint8(24 + t*(6-24))
			g := uint8(58 + t*(182-58))
			b := uint8(215 + t*(212-215))

			// Normalized coords [-1, 1] for crisp downward arrow + base bar
			nx := (fx/fSize)*2 - 1
			ny := (fy/fSize)*2 - 1

			isArrowStem := math.Abs(nx) <= 0.14 && ny >= -0.58 && ny <= 0.16
			isArrowHead := ny >= -0.02 && ny <= 0.42 && math.Abs(nx) <= (0.44-(ny+0.02))*1.18
			isBaseBar := math.Abs(nx) <= 0.50 && ny >= 0.48 && ny <= 0.64

			if isArrowStem || isArrowHead || isBaseBar {
				r, g, b = 255, 255, 255
			}
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: alpha})
		}
	}

	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// RenderAppIconICO wraps a 32x32 PNG inside a valid Windows ICO container (supported since Vista+).
func RenderAppIconICO() []byte {
	pngData := RenderAppIconPNG(32)
	var buf bytes.Buffer
	// ICONDIR header (6 bytes)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // reserved
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // type: icon
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // count: 1
	// ICONDIRENTRY (16 bytes)
	buf.WriteByte(32) // width
	buf.WriteByte(32) // height
	buf.WriteByte(0)  // color count
	buf.WriteByte(0)  // reserved
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))            // color planes
	_ = binary.Write(&buf, binary.LittleEndian, uint16(32))           // bits per pixel
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(pngData))) // image size
	_ = binary.Write(&buf, binary.LittleEndian, uint32(22))           // offset (6+16)
	buf.Write(pngData)
	return buf.Bytes()
}

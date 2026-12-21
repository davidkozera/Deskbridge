package proto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
)

// A first look.
//
// Across a slow connection a whole screen takes seconds to arrive, and it
// arrives from the top down: until it is done the person is looking at a
// picture that is partly new and partly old (or blank). A preview is the
// whole screen made small, a sixteenth of the pixels or fewer, which
// crosses in a fraction of the time. The client stretches it over the
// whole picture at once: soft, but all there. The exact picture then
// replaces it piece by piece as before.

// CanPreview is the bit a client sets (with the Can values in proto.go)
// to say it understands MsgPreview.
const CanPreview = 64

// MsgPreview carries a preview: scale u8, its width u16, its height u16,
// then a JPEG of that size. Sent before a whole picture, to a client that
// says it understands, on a connection that may be slow.
const MsgPreview = 68

// EncodePreview makes a preview of a w×h picture (BGRA): every pixel of
// it is the average of scale×scale of the picture's.
func EncodePreview(pix []byte, w, h, scale, quality int) []byte {
	scale = min(max(scale, 2), 16)
	pw, ph := (w+scale-1)/scale, (h+scale-1)/scale
	small := Buffer(pw * ph * 4)
	defer Release(small)
	parallelRows(ph, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < pw; x++ {
				var b, g, r, n int
				for sy := y * scale; sy < min((y+1)*scale, h); sy++ {
					o := (sy*w + x*scale) * 4
					for sx := x * scale; sx < min((x+1)*scale, w); sx++ {
						b, g, r, n = b+int(pix[o]), g+int(pix[o+1]), r+int(pix[o+2]), n+1
						o += 4
					}
				}
				o := (y*pw + x) * 4
				small[o], small[o+1], small[o+2], small[o+3] = byte(r/n), byte(g/n), byte(b/n), 255 // RGBA, for the JPEG encoder
			}
		}
	})
	var out bytes.Buffer
	out.WriteByte(byte(scale))
	binary.Write(&out, binary.LittleEndian, [2]uint16{uint16(pw), uint16(ph)})
	jpeg.Encode(&out, &image.RGBA{Pix: small, Stride: pw * 4, Rect: image.Rect(0, 0, pw, ph)}, &jpeg.Options{Quality: quality})
	return out.Bytes()
}

// DecodePreview stretches a preview over a w×h picture (BGRA), smoothly.
// It reports an error, having drawn nothing, if the preview is not one
// for a picture of that size.
func DecodePreview(p []byte, fb []byte, w, h int) error {
	if len(p) < 6 {
		return errors.New("preview too short")
	}
	scale := int(p[0])
	pw, ph := int(binary.LittleEndian.Uint16(p[1:])), int(binary.LittleEndian.Uint16(p[3:]))
	if scale < 2 || scale > 16 || pw != (w+scale-1)/scale || ph != (h+scale-1)/scale || len(fb) < w*h*4 {
		return errors.New("the preview is not of this picture")
	}
	img, err := jpeg.Decode(bytes.NewReader(p[5:]))
	if err != nil {
		return err
	}
	if b := img.Bounds(); b.Dx() != pw || b.Dy() != ph {
		return errors.New("the preview is not the size it says")
	}
	// The small picture as plain BGR, to read from quickly.
	small := Buffer(pw * ph * 3)
	defer Release(small)
	yc, isYC := img.(*image.YCbCr)
	for y := 0; y < ph; y++ {
		for x := 0; x < pw; x++ {
			var r, g, b uint8
			if isYC {
				r, g, b = color.YCbCrToRGB(yc.Y[yc.YOffset(x, y)], yc.Cb[yc.COffset(x, y)], yc.Cr[yc.COffset(x, y)])
			} else {
				cr, cg, cb, _ := img.At(x, y).RGBA()
				r, g, b = uint8(cr>>8), uint8(cg>>8), uint8(cb>>8)
			}
			o := (y*pw + x) * 3
			small[o], small[o+1], small[o+2] = b, g, r
		}
	}
	// Each pixel of the picture is a blend of the four small ones around
	// the place it stands for. Positions are in 256ths of a small pixel;
	// a small pixel's own place is the middle of the block it averaged.
	parallelRows(h, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			fy := min(max((2*y+1)*256/(2*scale)-128, 0), (ph-1)*256)
			sy, wy := fy>>8, fy&255
			row0 := small[sy*pw*3:]
			row1 := small[min(sy+1, ph-1)*pw*3:]
			o := y * w * 4
			for x := 0; x < w; x++ {
				fx := min(max((2*x+1)*256/(2*scale)-128, 0), (pw-1)*256)
				sx, wx := fx>>8, fx&255
				a, b := sx*3, min(sx+1, pw-1)*3
				for c := 0; c < 3; c++ {
					top := int(row0[a+c])*(256-wx) + int(row0[b+c])*wx
					bottom := int(row1[a+c])*(256-wx) + int(row1[b+c])*wx
					fb[o+c] = byte((top*(256-wy) + bottom*wy + 1<<15) >> 16)
				}
				fb[o+3] = 255
				o += 4
			}
		}
	})
	return nil
}

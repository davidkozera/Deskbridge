package wic

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
)

// How far, on average over every byte, a picture may be from what it
// should be and still count as right. A picture drawn wrongly (colours
// swapped, rows out of place, the wrong size) is out by tens.
const (
	writeTolerance = 8.0 // its JPEG against the picture itself: JPEG loses some
	readTolerance  = 4.0 // its reading of a JPEG against Go's reading
)

// testPicture is smooth in places and sharp in others, in every colour.
func testPicture(w, h int) []byte {
	bgr := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			o := (y*w + x) * 3
			bgr[o], bgr[o+1], bgr[o+2] = byte(x*255/max(w-1, 1)), byte(y*255/max(h-1, 1)), byte(255-(x+y)*255/max(w+h-2, 1))
			if (x/24+y/16)%5 == 0 { // blocks of flat colour, with edges
				bgr[o], bgr[o+1], bgr[o+2] = byte(40+x/24*30), byte(200-y/16*20), 90
			}
		}
	}
	return bgr
}

func goEncode(bgr []byte, w, h, quality int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < w*h; i++ {
		img.Pix[i*4], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = bgr[i*3+2], bgr[i*3+1], bgr[i*3], 255
	}
	var out bytes.Buffer
	jpeg.Encode(&out, img, &jpeg.Options{Quality: quality})
	return out.Bytes()
}

func goDecode(data []byte, w, h int) ([]byte, error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		return nil, errors.New("wrong size")
	}
	bgr := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var r, g, b uint8
			if yc, isYC := img.(*image.YCbCr); isYC {
				r, g, b = color.YCbCrToRGB(yc.Y[yc.YOffset(x, y)], yc.Cb[yc.COffset(x, y)], yc.Cr[yc.COffset(x, y)])
			} else {
				cr, cg, cb, _ := img.At(x, y).RGBA()
				r, g, b = uint8(cr>>8), uint8(cg>>8), uint8(cb>>8)
			}
			o := (y*w + x) * 3
			bgr[o], bgr[o+1], bgr[o+2] = b, g, r
		}
	}
	return bgr, nil
}

// apart is how far two pictures are from each other: on average, and at
// the worst pixel.
func apart(a, b []byte) (mean float64, worst int) {
	total := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		total += d
		worst = max(worst, d)
	}
	return float64(total) / float64(max(len(a), 1)), worst
}

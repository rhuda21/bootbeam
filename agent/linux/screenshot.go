package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
)

// rawToJPEG turns a 32-bit raw frame into the dashboard's JPEG. Pixels are
// scaled down to maxW the same way as the X11 capture; pix returns the red,
// green and blue bytes of a four-byte pixel.
func rawToJPEG(data []byte, w, h, stride, maxW, quality int, flipY bool, pix func([]byte) (byte, byte, byte)) ([]byte, int, int, error) {
	if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
		return nil, 0, 0, fmt.Errorf("bad picture size %dx%d", w, h)
	}
	if stride < w*4 {
		return nil, 0, 0, fmt.Errorf("bad picture stride %d for width %d", stride, w)
	}
	if int64(stride)*int64(h) > int64(len(data)) {
		return nil, 0, 0, fmt.Errorf("short picture: %d bytes for %dx%d", len(data), w, h)
	}
	dw, dh := scaledSize(w, h, maxW)
	img := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := y * h / dh
		if flipY {
			sy = h - 1 - sy
		}
		row := data[sy*stride : sy*stride+w*4]
		di := y * img.Stride
		for x := 0; x < dw; x++ {
			sx := x * w / dw
			r, g, b := pix(row[sx*4 : sx*4+4])
			img.Pix[di] = r
			img.Pix[di+1] = g
			img.Pix[di+2] = b
			img.Pix[di+3] = 255
			di += 4
		}
	}
	return encodeJPEG(img, quality)
}

func scaledSize(w, h, maxW int) (int, int) {
	dw, dh := w, h
	if maxW > 0 && dw > maxW {
		dw = maxW
		dh = h * maxW / w
		if dh < 1 {
			dh = 1
		}
	}
	return dw, dh
}

func encodeJPEG(img image.Image, quality int) ([]byte, int, int, error) {
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, 0, 0, err
	}
	b := img.Bounds()
	return out.Bytes(), b.Dx(), b.Dy(), nil
}

// pngToJPEG decodes a desktop-portal screenshot and scales it down for the
// dashboard.
func pngToJPEG(data []byte, maxW, quality int) ([]byte, int, int, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("read PNG screenshot: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 16384 || cfg.Height > 16384 ||
		int64(cfg.Width)*int64(cfg.Height) > 64<<20 {
		return nil, 0, 0, fmt.Errorf("PNG screenshot has an unsupported size %dx%d", cfg.Width, cfg.Height)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("decode PNG screenshot: %w", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, 0, 0, fmt.Errorf("empty PNG screenshot")
	}
	dw, dh := scaledSize(w, h, maxW)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := b.Min.Y + y*h/dh
		di := y * dst.Stride
		for x := 0; x < dw; x++ {
			sx := b.Min.X + x*w/dw
			c := color.NRGBAModel.Convert(img.At(sx, sy)).(color.NRGBA)
			dst.Pix[di] = c.R
			dst.Pix[di+1] = c.G
			dst.Pix[di+2] = c.B
			dst.Pix[di+3] = 255
			di += 4
		}
	}
	return encodeJPEG(dst, quality)
}

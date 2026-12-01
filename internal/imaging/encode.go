package imaging

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
)

const (
	jpegQuality = 85
	// maxPixels 是解码前的尺寸上限：再大的图解码就把内存吃光了。
	maxPixels = 50_000_000
	// maxEncodedBytes 是模型 API 对单张图片的字节上限：最长边缩到上限以内还超，就继续缩。
	maxEncodedBytes = 5 << 20
	// maxTiles 是切块数的上限，再碎就看不出原图了。
	maxTiles = 64
	// minSide 是压缩时缩到的最小边长，到这里还超限就报错。
	minSide = 32
)

// decode 解出图片。WebP 没有标准库解码器，量得出宽高但改不了。
func decode(data []byte) (image.Image, error) {
	if w, h, err := dims(data); err == nil && int64(w)*int64(h) > maxPixels {
		return nil, fmt.Errorf("cannot resize a %dx%d image: more than %d pixels", w, h, maxPixels)
	}
	im, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("cannot resize the image: %v (only PNG, JPEG and GIF can be resized)", err)
	}
	return im, nil
}

// fit 把图缩到最长边不超过 maxSide 再编码；编码后如果还超过模型 API 的字节上限，就再缩一轮。
func fit(src image.Image, maxSide int64) (Image, error) {
	b := src.Bounds()
	w, h := shrink(b.Dx(), b.Dy(), maxSide)
	for {
		im := image.Image(src)
		if w != b.Dx() || h != b.Dy() {
			im = scale(src, w, h)
		}
		out, err := encode(im)
		if err != nil {
			return Image{}, err
		}
		if len(out.Data) <= maxEncodedBytes {
			return out, nil
		}
		if w <= minSide && h <= minSide {
			return Image{}, fmt.Errorf("cannot compress the image below %d bytes", maxEncodedBytes)
		}
		w, h = max(w*4/5, 1), max(h*4/5, 1)
	}
}

// shrink 是缩到最长边不超过 maxSide 的宽高：比例一次算好，浮点取整差一两个像素时再往下修。
func shrink(w, h int, maxSide int64) (int, int) {
	long := max(w, h)
	if int64(long) <= maxSide {
		return w, h
	}
	f := float64(maxSide) / float64(long)
	nw, nh := max(int(float64(w)*f), 1), max(int(float64(h)*f), 1)
	for int64(max(nw, nh)) > maxSide {
		if nw >= nh {
			nw--
		} else {
			nh--
		}
	}
	return max(nw, 1), max(nh, 1)
}

// cut 把图切成 rows×cols 块，每块的最长边都不超过 maxSide，字节也要塞得进 API 的上限。
func cut(src image.Image, maxSide, bytes int64) ([]Image, error) {
	b := src.Bounds()
	cols := int(math.Ceil(float64(b.Dx()) / float64(maxSide)))
	rows := int(math.Ceil(float64(b.Dy()) / float64(maxSide)))
	// 像素没超、只超字节的图也要切：按字节比例估块数，往长的那条边加格子。
	for n := int(math.Ceil(float64(bytes) / float64(maxEncodedBytes))); cols*rows < n && cols*rows < maxTiles; {
		if b.Dx()/cols >= b.Dy()/rows {
			cols++
		} else {
			rows++
		}
	}
	if cols*rows > maxTiles {
		return nil, fmt.Errorf("cannot split a %dx%d image into pieces with a %d px longest side: it would take more than %d pieces", b.Dx(), b.Dy(), maxSide, maxTiles)
	}
	if b.Dx() < cols || b.Dy() < rows { // 网格比像素还密，切出来没意义，改成压缩
		out, err := fit(src, maxSide)
		if err != nil {
			return nil, err
		}
		return []Image{out}, nil
	}
	var out []Image
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			rect := image.Rect(
				b.Min.X+c*b.Dx()/cols, b.Min.Y+r*b.Dy()/rows,
				b.Min.X+(c+1)*b.Dx()/cols, b.Min.Y+(r+1)*b.Dy()/rows)
			tile, err := fit(crop(src, rect), maxSide)
			if err != nil {
				return nil, err
			}
			out = append(out, tile)
		}
	}
	return out, nil
}

// encode 有透明的存 PNG（JPEG 会把透明变成黑色），没有的存 JPEG（照片和截图都小得多）。
func encode(im image.Image) (Image, error) {
	var buf bytes.Buffer
	if opaque(im) {
		if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return Image{}, fmt.Errorf("cannot encode the image: %v", err)
		}
		return Image{MediaType: "image/jpeg", Data: buf.Bytes()}, nil
	}
	if err := png.Encode(&buf, im); err != nil {
		return Image{}, fmt.Errorf("cannot encode the image: %v", err)
	}
	return Image{MediaType: "image/png", Data: buf.Bytes()}, nil
}

// opaque 判断整张图是不是都不透明。
func opaque(im image.Image) bool {
	if o, ok := im.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	if p, ok := im.(*image.Paletted); ok {
		for _, c := range p.Palette {
			if _, _, _, a := c.RGBA(); a < 0xffff {
				return false
			}
		}
		return true
	}
	b := im.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := im.At(x, y).RGBA(); a < 0xffff {
				return false
			}
		}
	}
	return true
}

// crop 切出一块；能 SubImage 的实现直接引用原图，不复制像素。
func crop(src image.Image, r image.Rectangle) image.Image {
	if s, ok := src.(interface {
		SubImage(image.Rectangle) image.Image
	}); ok {
		return s.SubImage(r)
	}
	dst := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(dst, dst.Bounds(), src, r.Min, draw.Src)
	return dst
}

// scale 用面积平均缩到 w×h，只缩不放：直接隔点取样缩下来锯齿很重。
func scale(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		y0 := b.Min.Y + y*b.Dy()/h
		y1 := max(b.Min.Y+(y+1)*b.Dy()/h, y0+1)
		for x := 0; x < w; x++ {
			x0 := b.Min.X + x*b.Dx()/w
			x1 := max(b.Min.X+(x+1)*b.Dx()/w, x0+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), uint8(a / n >> 8)})
		}
	}
	return dst
}

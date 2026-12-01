package imaging

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

// noise 造一张不好压的图：渐变色的图 JPEG 一压就很小，试不出压缩的效果。
func noise(t *testing.T, w, h int, alpha bool) []byte {
	t.Helper()
	im := image.NewNRGBA(image.Rect(0, 0, w, h))
	seed := uint32(1)
	next := func() uint8 {
		seed = seed*1664525 + 1013904223
		return uint8(seed >> 24)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if alpha {
				a = next()
			}
			im.SetNRGBA(x, y, color.NRGBA{next(), next(), next(), a})
		}
	}
	var buf bytes.Buffer
	if alpha {
		if err := png.Encode(&buf, im); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// longest 是一张图最长边的像素数，断言里反复用。
func longest(im image.Image) int {
	b := im.Bounds()
	return max(b.Dx(), b.Dy())
}

func TestApplyDisabled(t *testing.T) {
	in := Image{MediaType: "image/jpeg", Data: noise(t, 64, 64, false)}
	out, err := Policy{}.Apply(in) // 没配上限：原样放行，再大也不管
	if err != nil || len(out) != 1 || !bytes.Equal(out[0].Data, in.Data) {
		t.Fatalf("got %d images (%v), want the original untouched", len(out), err)
	}
}

func TestApplyUnderLimit(t *testing.T) {
	in := Image{MediaType: "image/jpeg", Data: noise(t, 64, 64, false)}
	out, err := Policy{MaxSide: 64}.Apply(in) // 正好等于上限不算超
	if err != nil || len(out) != 1 || !bytes.Equal(out[0].Data, in.Data) {
		t.Fatalf("got %d images (%v), want the original untouched", len(out), err)
	}
}

func TestApplyFail(t *testing.T) {
	in := Image{MediaType: "image/jpeg", Data: noise(t, 200, 160, false)}
	for _, p := range []Policy{{MaxSide: 100}, {MaxSide: 100, OnExceed: Fail}} {
		_, err := p.Apply(in)
		if err == nil || !strings.Contains(err.Error(), "images.maxSide") || !strings.Contains(err.Error(), "200x160") {
			t.Errorf("onExceed %q: got %v, want an error naming the size and images.maxSide", p.OnExceed, err)
		}
	}
}

func TestApplyCompress(t *testing.T) {
	in := Image{MediaType: "image/jpeg", Data: noise(t, 400, 400, false)}
	const limit = 100
	out, err := Policy{MaxSide: limit, OnExceed: Compress}.Apply(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].MediaType != "image/jpeg" {
		t.Fatalf("got %d images of %s, want one JPEG", len(out), out[0].MediaType)
	}
	im, _, err := image.Decode(bytes.NewReader(out[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if got := longest(im); got > limit {
		t.Fatalf("the longest side is %d px, over the %d limit", got, limit)
	}
}

func TestApplyCompressKeepsAlpha(t *testing.T) {
	in := Image{MediaType: "image/png", Data: noise(t, 200, 200, true)}
	out, err := Policy{MaxSide: 100, OnExceed: Compress}.Apply(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].MediaType != "image/png" { // 有透明通道的图转 JPEG 会把透明变成黑色
		t.Fatalf("got %d images of %s, want one PNG", len(out), out[0].MediaType)
	}
}

func TestApplySplit(t *testing.T) {
	in := Image{MediaType: "image/jpeg", Data: noise(t, 400, 400, false)}
	const limit = 100
	out, err := Policy{MaxSide: limit, OnExceed: Split}.Apply(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 2 {
		t.Fatalf("got %d images, want the picture cut into pieces", len(out))
	}
	for i, img := range out {
		im, _, err := image.Decode(bytes.NewReader(img.Data))
		if err != nil {
			t.Errorf("piece %d does not decode: %v", i, err)
			continue
		}
		if got := longest(im); got > limit {
			t.Errorf("piece %d has a %d px longest side, over the %d limit", i, got, limit)
		}
	}
}

// 只有一边超限的长图横着切，块数按两条边各自要几块算，不是按总面积。
func TestCutTallAndWide(t *testing.T) {
	for _, c := range []struct{ w, h, limit, want int }{
		{600, 100, 300, 2},  // 只有宽超了
		{100, 600, 300, 2},  // 只有高超了
		{500, 400, 300, 4},  // 两边都超
		{500, 400, 120, 20}, // 每边 5 块
	} {
		src := image.NewRGBA(image.Rect(0, 0, c.w, c.h))
		out, err := cut(src, int64(c.limit), 0)
		if err != nil {
			t.Fatalf("%dx%d at %d: %v", c.w, c.h, c.limit, err)
		}
		if len(out) != c.want {
			t.Errorf("%dx%d at %d: got %d pieces, want %d", c.w, c.h, c.limit, len(out), c.want)
			continue
		}
		for i, img := range out {
			d, _, err := image.DecodeConfig(bytes.NewReader(img.Data))
			if err != nil {
				t.Fatalf("piece %d: %v", i, err)
			}
			if max(d.Width, d.Height) > c.limit {
				t.Errorf("%dx%d at %d: piece %d is %dx%d", c.w, c.h, c.limit, i, d.Width, d.Height)
			}
		}
	}
}

// webp 只有 RIFF 头、没有像素数据：够量尺寸，解不开，正好试「量得出、改不了」这条路。
func webp(width, height int) []byte {
	b := make([]byte, 30)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], 22)
	copy(b[8:], "WEBPVP8X")
	binary.LittleEndian.PutUint32(b[16:], 10)
	b[24], b[25], b[26] = byte(width-1), byte((width-1)>>8), byte((width-1)>>16)
	b[27], b[28], b[29] = byte(height-1), byte((height-1)>>8), byte((height-1)>>16)
	return b
}

func TestApplyWebP(t *testing.T) {
	in := Image{MediaType: "image/webp", Data: webp(4000, 3000)}
	if _, err := (Policy{MaxSide: 3000}).Apply(in); err == nil || !strings.Contains(err.Error(), "4000x3000") {
		t.Fatalf("got %v, want the size named in the error", err)
	}
	if _, err := (Policy{MaxSide: 3000, OnExceed: Compress}).Apply(in); err == nil || !strings.Contains(err.Error(), "PNG, JPEG and GIF") {
		t.Fatalf("got %v, want an error about the formats we can resize", err)
	}
	out, err := Policy{MaxSide: 4000}.Apply(in) // 最长边正好等于上限，照原样
	if err != nil || len(out) != 1 || !bytes.Equal(out[0].Data, in.Data) {
		t.Fatalf("got %d images (%v), want the original untouched", len(out), err)
	}
}

// 认不出尺寸的图片不拦也不改：量不出来就没法判断超没超限。
func TestApplyUnknownSize(t *testing.T) {
	in := Image{MediaType: "image/svg+xml", Data: []byte("<svg/>")}
	out, err := Policy{MaxSide: 1, OnExceed: Fail}.Apply(in)
	if err != nil || len(out) != 1 || !bytes.Equal(out[0].Data, in.Data) {
		t.Fatalf("got %d images (%v), want the original untouched", len(out), err)
	}
}

// 像素没超、只有字节超了也要处理：模型 API 对单张图片只认 5 MiB，放过去整个请求都会被拒。
func TestApplyOverBytesOnly(t *testing.T) {
	in := Image{MediaType: "image/png", Data: noise(t, 1200, 1200, true)}
	if len(in.Data) <= 5<<20 {
		t.Fatalf("the test image is %d bytes, it has to exceed 5 MiB", len(in.Data))
	}
	const limit = 2000 // 像素上限比这张图大，只有字节超
	if _, err := (Policy{MaxSide: limit}).Apply(in); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Fatalf("got %v, want an error about the 5 MiB the API accepts", err)
	}
	out, err := Policy{MaxSide: limit, OnExceed: Compress}.Apply(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || len(out[0].Data) > 5<<20 {
		t.Fatalf("compress: %d images, %d bytes", len(out), len(out[0].Data))
	}
	pieces, err := Policy{MaxSide: limit, OnExceed: Split}.Apply(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(pieces) < 2 {
		t.Fatalf("split: got %d pieces, want the oversized image cut up", len(pieces))
	}
	for i, p := range pieces {
		if len(p.Data) > 5<<20 {
			t.Errorf("piece %d is %d bytes, over the 5 MiB the API accepts", i, len(p.Data))
		}
	}
}

func TestValidate(t *testing.T) {
	ok := []Policy{{}, {MaxSide: 1}, {MaxSide: 1, OnExceed: Compress}, {MaxSide: 1, OnExceed: Split}, {MaxSide: 1, OnExceed: Fail}}
	for _, p := range ok {
		if err := p.Validate(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
	bad := []Policy{{MaxSide: -1}, {MaxSide: 1, OnExceed: "shrink"}}
	for _, p := range bad {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v: want an error", p)
		}
	}
}

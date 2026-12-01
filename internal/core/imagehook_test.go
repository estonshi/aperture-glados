package core

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

// noisyJPEG 造一张不好压的图：纯色图怎么缩都很小，试不出上限。
func noisyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	seed := uint32(1)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed = seed*1664525 + 1013904223
			im.SetRGBA(x, y, color.RGBA{uint8(seed >> 24), uint8(seed >> 16), uint8(seed >> 8), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// longestOf 是一张图最长边的像素数。
func longestOf(t *testing.T, data []byte) int {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return max(cfg.Width, cfg.Height)
}

// 工具结果里的图片按 images 处理：超限的压小、切开或换成一句说明，别的块原样留着。
func TestApplyImages(t *testing.T) {
	img := &message.ImageBlock{MediaType: "image/jpeg", Data: noisyJPEG(t, 200, 200)}
	content := message.Content{&message.TextBlock{Text: "before"}, img}
	const limit = 100
	cases := []struct {
		name    string
		policy  imaging.Policy
		changed bool
		blocks  int
		check   func(*testing.T, message.Content)
	}{
		{"unconfigured", imaging.Policy{}, false, 2, nil},
		{"compress", imaging.Policy{MaxSide: limit, OnExceed: imaging.Compress}, true, 2, func(t *testing.T, out message.Content) {
			if n := longestOf(t, out[1].(*message.ImageBlock).Data); n > limit {
				t.Errorf("the image is %d px long, over the %d limit", n, limit)
			}
		}},
		{"split", imaging.Policy{MaxSide: limit, OnExceed: imaging.Split}, true, 6, func(t *testing.T, out message.Content) { // 4 块 + 原来的文字 + 一句说明
			if tb, ok := out[len(out)-1].(*message.TextBlock); !ok || !strings.Contains(tb.Text, "cut into") {
				t.Errorf("the last block is %#v, want a note about the pieces", out[len(out)-1])
			}
			for _, b := range out[1 : len(out)-1] {
				if n := longestOf(t, b.(*message.ImageBlock).Data); n > limit {
					t.Errorf("a piece is %d px long, over the %d limit", n, limit)
				}
			}
		}},
		{"error", imaging.Policy{MaxSide: limit}, true, 2, func(t *testing.T, out message.Content) {
			if tb, ok := out[1].(*message.TextBlock); !ok || !strings.Contains(tb.Text, "image omitted") {
				t.Errorf("the image block became %#v, want a text note", out[1])
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed := applyImages(c.policy, content)
			if changed != c.changed || len(out) != c.blocks {
				t.Fatalf("changed=%v blocks=%d, want %v/%d", changed, len(out), c.changed, c.blocks)
			}
			if tb, ok := out[0].(*message.TextBlock); !ok || tb.Text != "before" {
				t.Fatalf("the first block is %#v, want the tool's own text kept", out[0])
			}
			if c.check != nil {
				c.check(t, out)
			}
		})
	}
}

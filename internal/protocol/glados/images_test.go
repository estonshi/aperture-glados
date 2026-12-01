package glados

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/estonshi/aperture-glados/internal/fakemodel"
)

// noisyPNG 造一张 200x200 的 PNG（40000 像素）：渐变的图一压就只剩几百字节，试不出上限。
func noisyPNG(t *testing.T) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 200, 200))
	seed := uint32(1)
	for y := 0; y < 200; y++ {
		for x := 0; x < 200; x++ {
			seed = seed*1664525 + 1013904223
			im.SetRGBA(x, y, color.RGBA{uint8(seed >> 24), uint8(seed >> 16), uint8(seed >> 8), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// openImageHost 起一个会话，settings.json 里写着 images 的上限，replies 是模型要说的话。
func openImageHost(t *testing.T, settings string, replies []fakemodel.Reply) (*host, *fakemodel.Model, string) {
	t.Helper()
	model := &fakemodel.Model{Route: titleRoute, Replies: replies}
	srv := httptest.NewServer(model)
	work, confDir := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(confDir, "settings.json"), settings)
	h := startHost(t, map[string]string{"GLADOS_API_KEY": "test"})
	if _, e := h.call("initialize", map[string]any{"protocolVersion": 1}); e != nil {
		t.Errorf("initialize: %v", e)
	}
	if _, e := h.call("session/open", testOpen(work, confDir, srv.URL, nil)); e != nil {
		t.Errorf("open: %v", e)
	}
	h.waitEvent("session")
	t.Cleanup(func() {
		h.call("session/close", map[string]any{})
		h.in.Close()
		<-h.done
		srv.Close()
		time.Sleep(50 * time.Millisecond) // 会话关掉之后 store 还有一点收尾写盘，等它落地再让 TempDir 清理
	})
	return h, model, work
}

// lastImage 解出模型收到的最后一张图片。
func lastImage(t *testing.T, model *fakemodel.Model) image.Image {
	t.Helper()
	var data []byte
	for _, body := range model.Requests() {
		i := strings.Index(body, `"data":"`)
		if i < 0 {
			continue
		}
		rest := body[i+len(`"data":"`):]
		j := strings.IndexByte(rest, '"')
		if j < 0 {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(rest[:j])
		if err != nil {
			t.Fatalf("the request carries something that is not base64: %v", err)
		}
		data = b
	}
	if data == nil {
		t.Fatal("no request carried an image")
	}
	im, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return im
}

const imageLimit = 100 // 200x200 的图最长边是它的两倍

// 超过 images.maxSide 且 onExceed 没写（按 error）：改成参数错误，图片不进上下文。
func TestSendImageOverLimit(t *testing.T) {
	png := noisyPNG(t)
	h, _, _ := openImageHost(t, fmt.Sprintf(`{"images":{"maxSide":%d}}`, imageLimit), []fakemodel.Reply{{Text: "seen"}})
	_, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "look",
		"images": []map[string]string{{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(png)}}})
	if e == nil || !strings.Contains(e["message"].(string), "images.maxSide") {
		t.Fatalf("got %v, want the send rejected over images.maxSide", e)
	}
}

// onExceed 是 compress：缩到像素上限以内再发给模型。
func TestSendImageCompressed(t *testing.T) {
	png := noisyPNG(t)
	h, model, _ := openImageHost(t, fmt.Sprintf(`{"images":{"maxSide":%d,"onExceed":"compress"}}`, imageLimit), []fakemodel.Reply{{Text: "seen"}})
	if _, e := h.call("session/send", map[string]any{"messageId": "u1", "text": "look",
		"images": []map[string]string{{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(png)}}}); e != nil {
		t.Fatalf("send: %v", e)
	}
	h.waitEvent("done")
	if b := lastImage(t, model).Bounds(); max(b.Dx(), b.Dy()) > imageLimit {
		t.Fatalf("the model got %dx%d, over the %d px limit on the longest side", b.Dx(), b.Dy(), imageLimit)
	}
}

// Read 读到的图片走工具的 PostToolUse hook：一样按 images 处理，别只照顾协议传进来的图。
func TestReadImageCompressed(t *testing.T) {
	h, model, work := openImageHost(t, fmt.Sprintf(`{"images":{"maxSide":%d,"onExceed":"compress"}}`, imageLimit), []fakemodel.Reply{
		{Tool: "Read", In: `{"file_path":"pic.png"}`},
		{Text: "seen"},
	})
	writeTestFile(t, filepath.Join(work, "pic.png"), string(noisyPNG(t)))
	h.turn("u1", "look at pic.png")
	if b := lastImage(t, model).Bounds(); max(b.Dx(), b.Dy()) > imageLimit {
		t.Fatalf("the model got %dx%d from Read, over the %d px limit", b.Dx(), b.Dy(), imageLimit)
	}
}

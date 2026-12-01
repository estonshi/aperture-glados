package core

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"
	"github.com/estonshi/aperture-potatos/provider"
	"github.com/estonshi/aperture-potatos/provider/providertest"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

// heavyPNG 造一张超过 5 MiB 的噪点 PNG：potatos 默认会在 5 MiB 处把图换成文字，
// 配了 images 之后要让图活着走到 imageHook，才轮得到压缩。
func heavyPNG(t *testing.T) []byte {
	t.Helper()
	const w, h = 1600, 1200
	im := image.NewRGBA(image.Rect(0, 0, w, h))
	seed := uint32(1)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed = seed*1664525 + 1013904223
			im.SetRGBA(x, y, color.RGBA{uint8(seed >> 24), uint8(seed >> 16), uint8(seed >> 8), 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	if buf.Len() <= 5<<20 {
		t.Fatalf("the test image is %d bytes; it has to exceed potatos's 5 MiB default", buf.Len())
	}
	return buf.Bytes()
}

// fakePictureMCP 是一个 HTTP 的 MCP server，只有一个返回图片的工具。
func fakePictureMCP(t *testing.T, data []byte) *httptest.Server {
	t.Helper()
	s := sdk.NewServer(&sdk.Implementation{Name: "shots", Version: "1"}, nil)
	sdk.AddTool(s, &sdk.Tool{Name: "shot", Description: "Take a screenshot."},
		func(_ context.Context, _ *sdk.CallToolRequest, _ struct{}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.ImageContent{MIMEType: "image/png", Data: data}}}, nil, nil
		})
	mux := http.NewServeMux()
	mux.Handle("/mcp", sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s }, nil))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// MCP 工具返回的图片也按 images 处理：这张图超过 5 MiB 又超过 400 px，最后要变成压小的图，不是一段省略说明。
func TestMCPImageHonorsLimit(t *testing.T) {
	srv := fakePictureMCP(t, heavyPNG(t))
	cfg := testConfig(t)
	cfg.PermissionMode = "bypassPermissions"
	writeFiles(t, cfg.ConfigDir, map[string]string{"settings.json": `{"images":{"maxSide":400,"onExceed":"compress"}}`})
	mcpConfig(t, cfg, `"shots":{"type":"http","url":"`+srv.URL+`/mcp"}`)
	sp := providertest.NewScriptProvider(provider.APIAnthropicMessages,
		toolCallSteps("s1", "mcp__shots__shot", `{}`),
		textSteps("done"))
	_, sess := buildMCP(t, cfg, sp)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, err := range sess.Run(ctx, kernel.Text("take a screenshot")) {
		if err != nil {
			t.Fatal(err)
		}
	}
	reqs := sp.Requests()
	if len(reqs) < 2 {
		t.Fatalf("got %d model calls, want the tool result and its follow-up", len(reqs))
	}
	var imgs []*message.ImageBlock
	for _, m := range reqs[len(reqs)-1].Messages {
		for _, b := range m.Content {
			switch v := b.(type) {
			case *message.ImageBlock:
				imgs = append(imgs, v)
			case *message.ToolResultBlock: // 工具结果里的图片在这一层下面
				for _, ib := range v.Content {
					if img, ok := ib.(*message.ImageBlock); ok {
						imgs = append(imgs, img)
					}
				}
			}
		}
	}
	if len(imgs) != 1 {
		t.Fatalf("the model got %d images, want the one compressed screenshot", len(imgs))
	}
	got, _, err := image.DecodeConfig(bytes.NewReader(imgs[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if max(got.Width, got.Height) > 400 {
		t.Fatalf("the model got %dx%d, over the 400 px limit", got.Width, got.Height)
	}
}

// 没配 images 时照旧用 potatos 的 5 MiB；配了就放宽，免得超限的图在这一层就被换成文字。
func TestMCPMediaBytesFollowsImages(t *testing.T) {
	cfg := testConfig(t)
	if o := mcpOptions(cfg, nil); o.MaxMediaBytes != 0 {
		t.Errorf("without images the potatos default stays: %d", o.MaxMediaBytes)
	}
	cfg.Images = imaging.Policy{MaxSide: 400}
	if o := mcpOptions(cfg, nil); o.MaxMediaBytes != maxMCPMediaBytes {
		t.Errorf("with images the media cap opens up to %d: %d", maxMCPMediaBytes, o.MaxMediaBytes)
	}
}

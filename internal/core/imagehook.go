package core

import (
	"bytes"
	"context"
	"fmt"

	"github.com/estonshi/aperture-potatos/kernel"
	"github.com/estonshi/aperture-potatos/message"

	"github.com/estonshi/aperture-glados/internal/imaging"
)

// imageHook 按 images 的策略处理工具结果里的图片：Read 读的、MCP 返回的都走这里。
// PostToolUse 在这一批结果落盘之前触发，所以压小、切开的图才会进上下文和会话历史。
func imageHook(p imaging.Policy) kernel.Option {
	return kernel.WithHook(kernel.PostToolUse, "images", func(_ context.Context, in kernel.PostToolUseInput) (kernel.PostToolUseOutput, error) {
		content, changed := applyImages(p, in.Result.Content)
		if !changed {
			return kernel.PostToolUseOutput{}, nil
		}
		return kernel.PostToolUseOutput{UpdatedResult: &kernel.SyntheticResult{Content: content, IsError: in.Result.IsError}}, nil
	})
}

// imagePromptHook 处理直接送进模型的那批输入里的图片：MCP prompt（/mcp__server__prompt）把图放进
// Input.Parts，不经过工具结果，只挂 PostToolUse 会漏掉它。协议层已经处理过的图在这里是空转。
func imagePromptHook(p imaging.Policy) kernel.Option {
	return kernel.WithHook(kernel.UserPromptSubmit, "images", func(_ context.Context, in kernel.UserPromptSubmitInput) (kernel.UserPromptSubmitOutput, error) {
		var updates []kernel.PromptInput
		for _, pi := range in.Inputs {
			content, changed := applyImages(p, pi.Parts)
			if !changed {
				continue
			}
			pi.Parts = content
			updates = append(updates, pi)
		}
		if len(updates) == 0 {
			return kernel.UserPromptSubmitOutput{}, nil
		}
		return kernel.UserPromptSubmitOutput{UpdatedInputs: updates}, nil
	})
}

// applyImages 返回处理后的内容，以及内容有没有变（没变就别改写，免得动到别的结果字段）。
// 处理不了的图片换成一段文字说明，和 potatos 对超限媒体的做法一致：宁可让模型知道图没了，也不能让整轮请求失败。
func applyImages(p imaging.Policy, in message.Content) (message.Content, bool) {
	out := make(message.Content, 0, len(in))
	changed, split := false, 0
	for _, blk := range in {
		img, ok := blk.(*message.ImageBlock)
		if !ok {
			out = append(out, blk)
			continue
		}
		fitted, err := p.Apply(imaging.Image{MediaType: img.MediaType, Data: img.Data})
		switch {
		case err != nil:
			out = append(out, &message.TextBlock{Text: "[image omitted: " + err.Error() + "]"})
			changed = true
		case len(fitted) > 1:
			split += len(fitted)
			for _, f := range fitted {
				out = append(out, &message.ImageBlock{MediaType: f.MediaType, Data: f.Data})
			}
			changed = true
		case !bytes.Equal(fitted[0].Data, img.Data) || fitted[0].MediaType != img.MediaType:
			out = append(out, &message.ImageBlock{MediaType: fitted[0].MediaType, Data: fitted[0].Data})
			changed = true
		default:
			out = append(out, blk)
		}
	}
	if split > 0 { // 切开的几块要说一句，模型才知道看的是同一张图
		out = append(out, &message.TextBlock{Text: fmt.Sprintf("(cut into %d pieces to fit images.maxSide)", split)})
	}
	return out, changed
}

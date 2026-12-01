// Package imaging 按 settings.json 里 images 的配置处理进入模型的图片：最长边超过上限时压缩、切成几块或者直接报错。
// 没配上限就原样放行；只用标准库，协议层、工具层和内核 hook 都能用。
package imaging

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"

	_ "image/gif" // 只注册解码器：GIF 照静图用第一帧
)

// 超限时的动作，对应 settings.json 的 images.onExceed。
const (
	Compress = "compress" // 缩小到上限以内
	Split    = "split"    // 切成若干块，每块的最长边都在上限以内
	Fail     = "error"    // 直接报错，这张图不进上下文
)

// Policy 是 settings.json 的 images：MaxSide 是单张图片最长边的像素上限（宽和高里大的那个），OnExceed 是超了怎么办。
type Policy struct {
	MaxSide  int64  `json:"maxSide"`
	OnExceed string `json:"onExceed"`
}

// UnmarshalJSON 读不懂就当没配：Claude Code 的 settings.json 里也可能有 images 这个键，
// 形状不一样也不能连累同一份文件里别的设置。
func (p *Policy) UnmarshalJSON(b []byte) error {
	*p = Policy{}
	var v struct {
		MaxSide  json.Number `json:"maxSide"`
		OnExceed string      `json:"onExceed"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil
	}
	if n, err := v.MaxSide.Int64(); err == nil && n > 0 {
		p.MaxSide = n
	}
	p.OnExceed = v.OnExceed
	return nil
}

// Enabled 表示配了上限；没配就什么都不做。
func (p Policy) Enabled() bool { return p.MaxSide > 0 }

// Action 是超限时的动作，没写按 error。
func (p Policy) Action() string {
	if p.OnExceed == "" {
		return Fail
	}
	return p.OnExceed
}

// Validate 检查配置能不能用；字段名和 settings.json 里的一致，报出来就知道改哪。
func (p Policy) Validate() error {
	if p.MaxSide < 0 {
		return fmt.Errorf("images.maxSide is %d, want a positive number of pixels", p.MaxSide)
	}
	switch p.Action() {
	case Compress, Split, Fail:
		return nil
	}
	return fmt.Errorf("images.onExceed is %q, want %s, %s or %s", p.OnExceed, Compress, Split, Fail)
}

// Image 是一张要进模型的图片，和协议层、potatOS 的图片块都直接对得上。
type Image struct {
	MediaType string
	Data      []byte
}

// Apply 处理一张图片：没配上限、量不出尺寸、或者没超限，原样返回；超限就按动作压成一张、切成多张或者报错。
func (p Policy) Apply(img Image) ([]Image, error) {
	if !p.Enabled() {
		return []Image{img}, nil
	}
	w, h, err := dims(img.Data)
	if err != nil {
		return []Image{img}, nil // 认不出的格式（比如自己写的图片容器）量不出尺寸，不改动也不拦
	}
	if int64(max(w, h)) <= p.MaxSide {
		return []Image{img}, nil
	}
	action := p.Action()
	if action == Fail {
		return nil, fmt.Errorf("the image is %dx%d, over the %d px limit on the longest side set by images.maxSide", w, h, p.MaxSide)
	}
	im, err := decode(img.Data)
	if err != nil {
		return nil, fmt.Errorf("%v (images.onExceed is %s)", err, action)
	}
	if action == Split {
		return cut(im, p.MaxSide)
	}
	out, err := fit(im, p.MaxSide)
	if err != nil {
		return nil, err
	}
	return []Image{out}, nil
}

// dims 读图片的宽高：标准库能解的直接解，WebP 没有解码器，只能自己读文件头。
func dims(data []byte) (int, int, error) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
		return cfg.Width, cfg.Height, nil
	}
	if w, h, ok := webpDims(data); ok {
		return w, h, nil
	}
	return 0, 0, errors.New("unknown image format")
}

// webpDims 读 WebP 的宽高：RIFF 容器里 VP8 / VP8L / VP8X 三种块各有一个固定位置。
func webpDims(b []byte) (int, int, bool) {
	if len(b) < 30 || !bytes.Equal(b[0:4], []byte("RIFF")) || !bytes.Equal(b[8:12], []byte("WEBP")) {
		return 0, 0, false
	}
	switch string(b[12:16]) {
	case "VP8 ": // 有损：3 字节帧标记、起始码 9d 01 2a，接着 14 位宽和 14 位高
		if !bytes.Equal(b[23:26], []byte{0x9d, 0x01, 0x2a}) {
			return 0, 0, false
		}
		return int(binary.LittleEndian.Uint16(b[26:28]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:30]) & 0x3fff), true
	case "VP8L": // 无损：0x2f 签名，接着两个 14 位的「边长减一」
		if b[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(b[21:25])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1, true
	case "VP8X": // 扩展：画布宽高各 24 位，存的是减一
		w := int(uint32(b[24]) | uint32(b[25])<<8 | uint32(b[26])<<16)
		h := int(uint32(b[27]) | uint32(b[28])<<8 | uint32(b[29])<<16)
		return w + 1, h + 1, true
	}
	return 0, 0, false
}

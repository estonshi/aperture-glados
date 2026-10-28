package potat

import "runtime/debug"

const potatosModule = "github.com/estonshi/aperture-potatos"

// PotatosVersion 读构建信息里实际链接的 potatOS 版本，go.mod 改了这里自动跟上。
func PotatosVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, m := range info.Deps {
		if m.Path == potatosModule {
			if m.Replace != nil {
				return m.Replace.Version
			}
			return m.Version
		}
	}
	return "unknown"
}

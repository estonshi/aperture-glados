# potatOS v0.5.0 的版本标签移动过，公共代理和校验库里是旧内容，必须直连拉取。
export GOPRIVATE := github.com/estonshi

BIN       ?= bin/glados
PREFIX    ?= $(HOME)/bin
GOLANGCI  ?= golangci-lint
LINT_VER  := v2.14.0
APP       ?= $(HOME)/Documents/repo/aperture-desktop

.PHONY: help build install test race flaky lint fmt check golden schema tools clean

help: ## 列出所有目标
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

build: ## 编译到 bin/glados
	go build -o $(BIN) ./cmd/glados

install: build ## 编译并拷到 PREFIX（默认 ~/bin）
	install -d $(PREFIX)
	install -m 0755 $(BIN) $(PREFIX)/glados

test: ## 全量测试，不需要真实模型
	go test ./...

race: ## 带竞态检测跑一遍
	go test -race ./... -count=1

flaky: ## 竞态检测下多核、单核各重复 20 次，排查不稳定的测试
	go test -race ./... -count=20 -cpu 1,8 -timeout 60m

lint: ## golangci-lint（含分层检查）和 gofmt
	$(GOLANGCI) run ./...
	@test -z "$$(gofmt -l .)" || { echo "需要 gofmt 的文件："; gofmt -l .; exit 1; }

fmt: ## 格式化全部代码
	gofmt -w .

check: lint race ## 提交前跑这个

golden: ## 有意改了事件序列后，重写黄金文件
	go test ./internal/protocol/glados -run TestGolden -update
	git diff --stat internal/protocol/glados/testdata/golden

schema: ## 按 aperture-desktop 的类型重新生成契约 schema（APP=仓库路径）
	sh internal/protocol/glados/testdata/gen-schema.sh $(APP)

tools: ## 安装 golangci-lint
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(LINT_VER)

clean: ## 删掉编译产物
	rm -f $(BIN)

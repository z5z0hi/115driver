# 115driver

一个功能完整的 [115 云存储](https://115.com) Go 库、CLI 工具和 MCP 服务。它为 115 API 提供完整驱动能力，支持登录、文件操作、上传下载、离线下载等场景。

当前仓库是包含本地增强的 fork。英文版 [`README.md`](README.md) 保持与上游项目一致；本文件是完整中文文档，并补充相对上游新增的功能。上传功能的设计与实现过程见 [`DEVLOG.md`](DEVLOG.md)。

[![Go Report Card](https://goreportcard.com/badge/github.com/SheltonZhu/115driver)](https://goreportcard.com/report/github.com/SheltonZhu/115driver)
[![Release](https://img.shields.io/github/release/SheltonZhu/115driver)](https://github.com/SheltonZhu/115driver/releases)
[![Go Reference](https://pkg.go.dev/badge/github.com/SheltonZhu/115driver/v4.svg)](https://pkg.go.dev/github.com/SheltonZhu/115driver)
[![Go Version](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go)](https://go.dev/)
[![License](https://img.shields.io/:License-MIT-orange.svg)](https://raw.githubusercontent.com/SheltonZhu/115driver/main/LICENSE)

## 目录

- [功能](#功能)
- [相对上游的新增功能](#相对上游的新增功能)
- [安装](#安装)
- [快速开始](#快速开始)
- [常用 SDK 操作](#常用-sdk-操作)
- [CLI](#cli)
- [MCP 服务](#mcp-服务)
- [API 参考](#api-参考)
- [故障排查](#故障排查)
- [项目结构](#项目结构)
- [开发与测试](#开发与测试)
- [与上游同步](#与上游同步)
- [参与贡献](#参与贡献)
- [许可证](#许可证)

## 功能

**认证** — 支持 Cookie 登录、扫码登录和用户身份校验。

**文件操作** — 列出文件、重命名、移动、复制、删除、下载、上传、搜索和查看文件详情。上传支持 SHA1 闪传去重，也支持基于阿里云 OSS 的分片上传。

**离线下载** — 添加 HTTP、ED2K 和磁力链接任务，并列出、删除、清空离线任务。

**分享** — 创建分享链接，或通过分享码下载文件。

**回收站** — 列出、恢复和彻底删除回收站内容。

**CLI** — 面向人工使用的彩色表格输出，也支持 `--json` 供脚本和 AI agent 使用，附带 shell 补全和多 profile 支持。上传支持多文件、递归目录上传和断点续传。

**MCP 服务** — 提供 [Model Context Protocol](https://modelcontextprotocol.io/) 服务，可集成到 Claude Desktop、Cursor 等 AI 应用。

## 相对上游的新增功能

当前分支保留上游 5GB multipart 上传修复，并新增以下能力：

### CLI 多文件与目录上传

`upload` 命令支持一次上传多个本地文件和目录；最后一个参数是远端目标目录，前面的所有参数都会被上传。

```bash
# 递归上传单个目录
115driver upload /path/to/dir /remote/dir

# 上传多个文件
115driver upload a.zip b.mkv c.pdf /remote/dir

# 混合上传文件和目录
115driver upload /path/file.txt /path/dir1 /path/dir2 /remote/dir
```

目录上传规则：

- 目标远端目录下已有同名目录时，命令立即失败，不会开始上传。
- 递归路径中的同名远端子目录会被复用，语义类似 `cp -r`。
- 符号链接等非常规文件会被跳过。

### CLI 断点续传

CLI 上传会把 OSS 分片上传状态写入 `~/.115driver/uploads/`。上传成功后，对应 checkpoint 会自动删除。上传中断后，重新执行同一命令即可继续。

checkpoint 匹配规则：

- 按 `文件名`、`文件大小`、`修改时间` 匹配。
- 匹配成功时不会重新计算文件 SHA1。
- 目标远端目录变化时，会复用已保存的摘要重新发起新目录上传；已上传分片不会跨目录复用。
- 分片布局、SDK schema 或目标目录不兼容时，上传会安全地重新开始。

### CLI 跳过无法秒传的大文件

默认情况下，无法秒传（SHA1 未命中）的文件会回退为普通 OSS / 分片上传。上传时可以加 `--skip-non-rapid-over-gb N`：**无法秒传且大于 N GB** 的文件不再上传，直接跳过。

```bash
# 不超过 5 GB 的文件照常上传；超过 5 GB 且无法秒传的文件跳过
115driver upload /path/to/dir /remote/dir --skip-non-rapid-over-gb 5
```

跳过规则：

- 先计算 SHA1 并尝试秒传；能秒传的文件无论多大都会上传，不受该参数影响。
- 只有“秒传失败”和“大于 N GB”同时成立才跳过。N 可以是小数（如 `0.5`），默认 `0` 表示不跳过。
- 跳过不算失败：退出码保持成功，文本模式逐个输出 `Skipped: ...`，`--json` 结果中对应条目带 `"skipped": true` 和 `"skip_reason"`。
- 跳过时不传输任何文件数据，也不会删除已有的续传 checkpoint；之后不带该参数重跑，仍可继续上传或续传。

### SDK 可持久化分片上传 API

新增 `RapidUploadOrByMultipartResumable`。调用方可以持有 `driver.UploadCheckpoint`，并提供保存回调，在进程中断后恢复上传。

```go
checkpoint := &driver.UploadCheckpoint{
	Version:  driver.CheckpointVersion,
	Path:     file.Name(),
	FileName: info.Name(),
	FileSize: info.Size(),
	ModTime:  info.ModTime().UnixNano(),
}

err = client.RapidUploadOrByMultipartResumable(
	"0",
	info.Name(),
	info.Size(),
	file,
	checkpoint,
	func(cp *driver.UploadCheckpoint) error {
		// 在这里把 cp 持久化到磁盘、数据库或状态存储。
		return nil
	},
)
```

API 行为：

- 先尝试 SHA1 闪传；闪传成功时会清空 checkpoint。
- 无法闪传时使用 OSS 分片顺序上传。
- 每完成一个分片都会更新 checkpoint，并调用 `onSave`。
- `checkpoint` 传 `nil` 时行为等同于 `RapidUploadOrByMultipart`，但没有持久化回调。
- `checkpoint.UploadedBytes()` 返回连续前缀分片的总字节数。
- 可通过 `driver.UploadMultipartWithProgressFunc` 接收累计上传字节数，用于展示进度条。
- 可通过 `driver.UploadMultipartWithFallbackGuard` 在秒传失败后、普通上传开始或续传之前拦截：回调返回 error 时上传立即中止并原样返回该 error，不传输任何文件数据。秒传成功时不会调用回调。

### 上传响应解析增强

`RapidUpload` 的接口响应可能被 115/WAF 以明文 JSON 返回。本分支会识别明文 JSON，避免强制解密导致诊断困难；ECDH 解密路径也增加了过短 payload、LZ4 长度边界和输出缓冲扩容保护。

### 测试安全开关

真实 115 API 集成测试默认跳过，避免运行 `go test ./...` 时意外使用账号触发风控或修改云端数据。

默认执行：

```bash
go test ./...
```

显式启用真实 API 集成测试：

```bash
RUN_115_INTEGRATION=1 COOKIE="UID=xxx;CID=xxx;SEID=xxx;KID=xxx" go test ./pkg/driver
```

集成测试会访问真实账号和云端数据，可能创建文件、目录、离线任务，或操作回收站。请只使用可丢弃的测试账号运行。

## 安装

```bash
go get github.com/SheltonZhu/115driver
```

安装 CLI：

```bash
go install github.com/SheltonZhu/115driver/cmd/115driver@latest
```

从当前源码安装到 `GOPATH/bin`：

```bash
go install ./cmd/115driver
```

需要 Go 1.23 或更新版本。

## 快速开始

### 基础用法

```go
package main

import (
	"log"

	"github.com/SheltonZhu/115driver/pkg/driver"
)

func main() {
	// 方式一：从 Cookie 字符串导入凭据
	credential, err := driver.CredentialFromCookie("your_cookie_string")
	if err != nil {
		log.Fatalf("创建凭据失败: %v", err)
	}

	// 方式二：手动构造凭据
	// credential := &driver.Credential{
	// 	UID:  "your_uid",
	// 	CID:  "your_cid",
	// 	SEID: "your_seid",
	// 	KID:  "your_kid",
	// }

	client := driver.Default().ImportCredential(credential)

	if err := client.LoginCheck(); err != nil {
		log.Fatalf("登录失败: %v", err)
	}

	log.Println("登录成功")
}
```

## 常用 SDK 操作

以下示例假设已经获得已认证的 `client`。

### 下载文件

```go
downloadInfo, err := client.Download("pickcode_here")
if err != nil {
	// 处理错误
}

fileReader, err := downloadInfo.Get()
if err != nil {
	// 处理错误
}
defer fileReader.Close()

// 将 fileReader 写入本地文件。
```

### 无 User-Agent 的 CDN 下载

`DownloadWithUA` 返回的 115 CDN 下载链接可能与获取链接时使用的 User-Agent 绑定。某些工具（例如 `mediainfo`、`openlist`）访问链接时不能携带任何 `User-Agent` 头，参见 [issue #80](https://github.com/SheltonZhu/115driver/issues/80)。

```go
// 请求下载链接，线上请求不携带 User-Agent 头。
info, err := client.DownloadWithUA(pickCode, "")
// info.Header["User-Agent"] 为空，表示实际发送的请求也没有该头。
```

该能力在 `pkg/driver/client.go` 的 `applyEmptyUAHandling` 中实现。resty 没有直接提供“完全省略默认 UA”的选项，因此实现是针对性的：

1. 显式空 UA（空字符串、空白字符串或 nil header value）会在 resty 中间件执行前替换为内部哨兵值，避免 resty 注入默认 `go-resty/<version>`。
2. 请求真正发送前，哨兵值会被移除，线上字节流中不包含 `User-Agent` 头。
3. resty 会深拷贝请求头到 raw HTTP request，因此 `resp.Request.Header` 内部仍可能看到哨兵值；响应返回后会重新对齐为实际发送的值，`DownloadInfo.Header` 读取的是真实线上请求头。

注意事项：

- 调用完成后不要手动把 UA 加回 `DownloadInfo.Header`，也不要“清理”返回头，否则会掩盖真实线上行为。
- `SetHttpClient` 和 `WithRestyClient` 会替换底层 resty client；空 UA 处理钩子会自动重新安装，因此所有客户端配置都继续生效。

### 上传文件

```go
file, err := os.Open("/path/to/local/file.zip")
if err != nil {
	// 处理错误
}
defer file.Close()

fileInfo, err := file.Stat()
if err != nil {
	// 处理错误
}

// 自动选择 SHA1 闪传或 OSS 上传。
err = client.RapidUploadOrByOSS(
	"0", // 父目录 ID；"0" 表示根目录
	fileInfo.Name(),
	fileInfo.Size(),
	file,
)
```

大文件可使用分片上传；需要断点续传时使用本 fork 新增的 `RapidUploadOrByMultipartResumable`。

### 列出根目录文件

```go
files, err := client.List("0")
if err != nil {
	// 处理错误
}

for _, file := range *files {
	log.Printf("文件: %s, 大小: %d, 目录: %v", file.Name, file.Size, file.IsDirectory)
}
```

### 搜索文件

```go
results, err := client.Search(&driver.SearchOption{
	SearchValue: "document",
	Limit:       100,
})
if err != nil {
	// 处理错误
}

for _, item := range results.Files {
	log.Printf("文件: %s, 大小: %d", item.Name, item.Size)
}
```

### 添加离线下载任务

```go
taskHashes, err := client.AddOfflineTaskURIs(
	[]string{"https://example.com/file.zip"},
	"0", // "0" 表示根目录
)
```

## CLI

CLI 面向人工使用和 AI agent 使用：默认提供彩色表格输出，`--json` 提供机器可读结果。

### 认证

```bash
# 交互式扫码登录
115driver login

# Cookie 登录
115driver login --cookie "UID=xxx;CID=xxx;SEID=xxx;KID=xxx"

# 查看当前用户
115driver whoami

# 查看账号和容量
115driver info
```

凭据默认保存在 `~/.115driver/config.toml`，支持多个 profile。

认证优先级：

1. `--cookie`
2. `DRIVER115_COOKIE`
3. `~/.115driver/config.toml`

相关环境变量：

- `DRIVER115_CONFIG`：配置文件路径。
- `DRIVER115_PROFILE`：profile 名称。

### 常用命令

```bash
# 列出文件
115driver ls /path/to/dir
115driver ls -l /path/to/dir
115driver ls /remote/dir --limit 100 --offset 0

# 文件详情
115driver stat /path/to/file

# 账号和容量
115driver info

# 创建目录
115driver mkdir /new/dir
115driver mkdir -p /deep/nested/dir

# 移动、复制、重命名、删除
115driver mv /source/file /dest/dir
115driver cp /source/file /dest/dir
115driver rename /path/to/file new_name
115driver rm /path/to/file
115driver rm /path/to/dir --force

# 上传与下载；upload 最后一个参数是远端目录
115driver upload /local/file /remote/dir
115driver upload a.zip b.mkv c.pdf /remote/dir
115driver upload /local/dir /remote/dir
115driver download /remote/file /local/dir
115driver download /remote/file /local/dir --timeout 6h

# 搜索
115driver search keyword
115driver search keyword -t video
115driver search keyword --sort size

# 离线下载，支持 HTTP/ED2K/磁力链接
115driver offline add <url>
115driver offline add <url> -d /save/dir
115driver offline list
115driver offline rm <hash>
```

补充说明：

- `ls` 文本输出在可能还有下一页时显示 next-offset 提示；`--json` 输出包含 `offset`、`limit`、`has_more`、`next_offset`。
- 下载超时默认 2 小时；`--timeout 0` 表示不限制。
- 上传中断后重新执行同一命令即可自动续传。checkpoint 按文件名、大小和修改时间匹配，不重新计算 hash。状态保存在 `~/.115driver/uploads/`，成功后自动删除。

### JSON 输出

所有命令都支持 `--json`：

```bash
115driver --json ls /path/to/dir
115driver --json stat /path/to/file
115driver --json info
```

### Shell 补全

```bash
# Bash
echo 'source <(115driver completion bash)' >> ~/.bashrc

# Zsh
echo 'source <(115driver completion zsh)' >> ~/.zshrc

# Fish
115driver completion fish > ~/.config/fish/completions/115driver.fish
```

### 配置文件示例

```toml
default_profile = 'main'

[profiles.main]
cookie = 'UID=xxx;CID=xxx;SEID=xxx;KID=xxx'
```

`config.toml` 属于敏感文件，应保持仅当前用户可读。

## MCP 服务

项目包含 MCP（Model Context Protocol）服务，可用于 Claude Desktop、Cursor 等 AI 应用。

### 安装

方式一：

```bash
go install github.com/SheltonZhu/115driver/mcp@latest
```

方式二，从源码构建：

```bash
git clone https://github.com/SheltonZhu/115driver.git
cd 115driver
go build -o 115driver-mcp-server ./mcp/
```

### 使用

```bash
# go install 安装后的二进制通常叫 mcp
mcp --cookie="UID=xxx;CID=xxx;SEID=xxx;KID=xxx"

# 从源码构建
./115driver-mcp-server --cookie="UID=xxx;CID=xxx;SEID=xxx;KID=xxx"

# 允许更长的 MCP HTTP 传输
./115driver-mcp-server --cookie="..." --download-timeout=6h

# 配置传输大小限制：
# download_file 默认无限制；upload_from_url 默认 2 GiB。
./115driver-mcp-server --cookie="..." --download-max-bytes=0 --url-upload-max-bytes=10737418240

# 注册会修改云端状态的工具
./115driver-mcp-server --cookie="..." --allow-destructive-tools
```

默认只注册只读云端工具和 `download_file`。`download_file` 必须先配置 `--local-root` 才能写本地文件。

本地根目录校验会在允许读写前解析既有目标路径和既有父目录，因此符号链接不能让 MCP 文件工具访问配置根目录之外的路径。

创建、上传、移动、重命名、删除、清理回收站或增删离线任务的工具需要 `--allow-destructive-tools`。

`upload_from_url` 只接受 HTTP/HTTPS URL，拒绝跳转到不安全主机，并阻止解析到 loopback、私有地址或链路本地地址的目标。如果主机名解析出多个安全地址，MCP HTTP 传输会在前一个地址不可达时尝试后续地址。

### 可用工具

| 分类 | 工具 |
| --- | --- |
| **账号** | `getAccountInfo` |
| **目录** | `listDirectory` |
| **文件** | 只读：`stat`、`download_file`、`get_download_info`；需要破坏性权限：`mkdir`、`delete`、`rename`、`move`、`copy`、`upload_from_url`、`upload_from_local` |
| **搜索** | `search` |
| **离线** | 只读：`listOfflineTasks`；需要破坏性权限：`addOfflineTaskURIs`、`deleteOfflineTasks`、`clearOfflineTasks` |
| **分享** | `getShareSnap` |
| **回收站** | 只读：`listRecycleBin`；需要破坏性权限：`revertRecycleBin`、`cleanRecycleBin` |

### 配置 Claude Desktop

在 `claude_desktop_config.json` 中加入：

```json
{
  "mcpServers": {
    "115driver": {
      "command": "mcp",
      "args": ["--cookie=UID=xxx;CID=xxx;SEID=xxx;KID=xxx"]
    }
  }
}
```

## API 参考

详细 API 文档见 [pkg.go.dev](https://pkg.go.dev/github.com/SheltonZhu/115driver)。

## 故障排查

### 登录问题

1. 确认 Cookie 有效且未过期。
2. 确认包含必需字段：`UID`、`CID`、`SEID`、`KID`。
3. 如果失效，可先从浏览器或 115 客户端获取新的 Cookie。

### 上传/下载问题

1. 检查本地和远端路径是否正确。
2. 检查网络和代理是否稳定。
3. 确认账号有足够存储空间。
4. 查看返回错误中的具体信息。

### checkpoint 不恢复

确认以下条件：

- 本地文件名、大小和修改时间没有变化。
- checkpoint 版本为当前 `driver.CheckpointVersion`。
- 远端目标目录与 checkpoint 中的 `DirID` 一致。
- `~/.115driver/uploads/` 中存在可读的 JSON checkpoint。
- 小于分片最小阈值的文件不会进入分片上传路径，因此没有可恢复会话。

### OSS 会话失效

远端可能清理了 OSS upload session。SDK 会自动重试一次：使用 checkpoint 中保存的摘要重新初始化会话，旧分片状态不再复用。

### 响应解密失败

本分支已识别明文 JSON 响应，并增强 LZ4 解压边界处理。如果仍失败，请检查是否触发 WAF、Cookie 是否过期，以及网络代理是否稳定。

### 限速

115 API 可能存在限速。遇到限速时：

1. 在操作之间加入延迟。
2. 使用指数退避重试。
3. 必要时更换稳定代理。

## 项目结构

```text
115driver/                    # Go 1.23+
├── cmd/
│   └── 115driver/            # CLI 安装入口
├── cli/                      # CLI 实现
│   ├── cmd/                  # Cobra 命令
│   └── internal/
│       ├── auth/             # 认证、配置与 profile
│       ├── checkpoint/       # CLI 本地上传 checkpoint
│       ├── output/           # 表格、JSON、进度条输出
│       └── resolver/         # 远端路径解析
├── internal/                 # 应用级共享工具
├── pkg/
│   ├── driver/               # 核心 API 客户端（登录、文件、上传、下载、搜索、分享、离线）
│   └── crypto/               # 加密工具（ECDH、AES、RSA）
└── mcp/                      # MCP 服务（stdin/stdout JSON-RPC 2.0）
    ├── main.go               # 入口
    └── server/tools/         # 工具实现（账号、目录、文件、搜索、离线、分享、回收站）
```

## 开发与测试

```bash
# 格式化
gofmt -w .

# 默认离线测试套件
go test ./...

# 只运行上传和续传相关测试
go test ./pkg/driver -run 'Upload|Checkpoint'
go test ./cli/cmd -run 'Upload|Conflict'

# 构建
go build ./...
go build -o bin/115driver ./cmd/115driver
go build -o bin/115driver-mcp-server ./mcp/
```

`pkg/driver/driver_test.go` 中依赖真实 115 服务的用例受 `RUN_115_INTEGRATION` 控制。新增对外部 API 有副作用的测试时，应使用相同守卫，不要在默认测试中访问生产账号。

上传功能的架构、协议细节、联调记录和踩坑复盘见 [`DEVLOG.md`](DEVLOG.md)。

## 与上游同步

当前 fork remote 可能指向自己的 GitHub 仓库。如需同步上游：

```bash
git remote add upstream https://github.com/SheltonZhu/115driver.git
git fetch upstream
git merge upstream/main
```

合并 `pkg/driver/upload.go` 和 `cli/cmd/upload.go` 时需要注意：本分支包含断点续传架构，上游包含大文件 multipart 修复，二者应同时保留。

`--skip-non-rapid-over-gb` 按“新文件承载、钩子最少”实现，没有修改上游文件中的任何既有行。它的逻辑都在 `cli/cmd/upload_skip.go` 和 `pkg/driver/upload_fallback.go`，在 `cli/cmd/upload.go`（4 处）、`pkg/driver/upload_resume.go`（2 处）和 `pkg/driver/option.go`（1 个字段）只有插入式钩子；合并后请对照 [`DEVLOG.md`](DEVLOG.md) 第 10 节确认钩子仍在。

## 参与贡献

欢迎提交 Issue 和 Pull Request。新增功能请附带测试；涉及外部 API 副作用的行为请保持默认安全。

## 贡献者

<!-- readme: contributors -start -->
<table>
<tr>
    <td align="center">
        <a href="https://github.com/SheltonZhu">
            <img src="https://avatars.githubusercontent.com/u/26734784?v=4" width="100;" alt="SheltonZhu"/>
            <br />
            <sub><b>SheltonZhu</b></sub>
        </a>
    </td>
    <td align="center">
        <a href="https://github.com/xhofe">
            <img src="https://avatars.githubusercontent.com/u/36558727?v=4" width="100;" alt="xhofe"/>
            <br />
            <sub><b>xhofe</b></sub>
        </a>
    </td>
    <td align="center">
        <a href="https://github.com/Ovear">
            <img src="https://avatars.githubusercontent.com/u/1362137?v=4" width="100;" alt="Ovear"/>
            <br />
            <sub><b>Ovear</b></sub>
        </a>
    </td>
    <td align="center">
        <a href="https://github.com/power721">
            <img src="https://avatars.githubusercontent.com/u/2384040?v=4" width="100;" alt="power721"/>
            <br />
            <sub><b>power721</b></sub>
        </a>
    </td>
</tr>
</table>
<!-- readme: contributors -end -->

## Star History

[![Star History Chart](https://api.star-history.com/svg?repos=sheltonzhu/115driver&type=date&legend=top-left)](https://www.star-history.com/#sheltonzhu/115driver&type=date&legend=top-left)

## 许可证

[MIT](LICENSE)

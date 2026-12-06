# 115driver 上传功能增强 — 开发日志

> 范围：断点续传、目录上传、多文件上传三个功能的设计与实现全过程，以及真实账号联调中踩过的坑。
>
> 状态：功能已实现，并已合并上游 `main` 的 5GB multipart 上传修复。真实 115 API 集成测试默认关闭，需要显式设置 `RUN_115_INTEGRATION=1` 才会运行。
>
> 用户文档见 [`README.zh-CN.md`](README.zh-CN.md)；本文记录设计决策、实现细节、联调经验和已知边界。

---

## 1. 需求

| # | 需求 | 关键约束 |
|---|------|----------|
| 1 | 断点续传 | 续传时不重新校验 hash——文件名、大小、修改时间一致即可；续传时远程目录与上次不同则以**续传时**为准落盘 |
| 2 | 上传目录 | 远程存在同名目录时直接报错退出 |
| 3 | 多文件上传 | 一条 CLI 命令上传多个指定文件 |

优先使用本项目已有 SDK（`pkg/driver`），SDK 缺失能力参考 `~/tasks/115cli`（Python 实现）的思路移植。

## 2. 背景知识：115 上传协议要点

实现前必须理解的协议事实（决定了整个设计方案）：

1. **两段式上传**：先调 `uplb.115.com/4.0/initupload.php`（ECDH 加密请求/响应）做**闪传检测**——服务器按文件 SHA1 判断是否已有相同内容，有则秒传（status=2）；没有则返回 OSS 上传参数（status=1）。
2. **OSS 参数与目录绑定**：init 响应中的 `callback`/`callback_var` 携带目标目录信息。**复用旧 uploadId 完成 multipart，文件必然落在 init 时的目录**——这就是"目录变更续传"问题的根源。
3. **OSS 分片**：阿里云 OSS multipart 协议，本项目启用 `Sequential()` 顺序模式（片号必须连续），STS 临时 token 约 1 小时过期，`CompleteMultipartUpload` 时通过 callback 通知 115 落库。
4. **分片布局确定性**：`SplitFile` 只依赖文件大小（<1GB 切 1000 片，递增到 9GB；单片下限 100KB），因此 checkpoint 里的分片布局在续传时必然可复算。
5. **init 响应解密**：ECDH 派生密钥 + AES-CBC + lz4（前 2 字节小端序为压缩数据长度）。

## 3. 架构设计

```
┌─ cli/cmd/upload.go ─────────────────────────────────────┐
│ upload <path>... <remote_dir>（末位参数=远程目录）        │
│  ├─ 预校验：目录参数做顶层同名冲突检查（先于一切上传）    │
│  ├─ 文件：Match checkpoint → 传入非 nil ckpt             │
│  └─ 目录：Mkdir 后 WalkDir 递归，嵌套同名目录复用         │
├─ cli/internal/checkpoint ───────────────────────────────┤
│ Store：~/.115driver/uploads/<sha1(绝对路径)>.json        │
│  Match（文件名+大小+mtime）/ Save（tmp+rename 原子写）    │
├─ pkg/driver/upload_resume.go ───────────────────────────┤
│ UploadCheckpoint（可 JSON 序列化的会话状态）              │
│ RapidUploadOrByMultipartResumable：                      │
│  1. ckpt 有效且同目录 → 复用 uploadId，跳过已传分片       │
│  2. 目录变更 → 用存储 digest 重新 init（不重算 hash）     │
│  3. 全新 → GetDigestResult → RapidUpload → 分片上传      │
│  4. 每片完成回调 onSave 持久化；ListParts 服务端对账      │
└─────────────────────────────────────────────────────────┘
```

### 3.1 关键设计决策

**① 目录变更续传 = 重新 init，而非"传完再 Move"**

参考项目 115cli 的做法是把文件传完后用 115 Move API 挪到新目录。本实现选择了另一条路：目录变更时丢弃旧分片，用 checkpoint 里存的 SHA1 指纹向新目录重新 init。理由：

- 文件直接落在续传时目录，无中间状态；
- 不依赖"旧目录仍然存在"；
- 重新 init 顺带重做了一次闪传检测——若文件此时已在 115 服务器（比如上次其实传完了），直接秒传结束；
- 代价仅是"目录变更"这一少见场景下丢弃已传字节。

**② checkpoint 匹配 = 文件名 + 大小 + mtime，不算 hash**

按需求字面语义。checkpoint 按绝对路径的 SHA1 做 key 存储，但匹配时扫描全目录按三元组比对——本地文件改名/移动后依然能续传。副作用：同名同大小同 mtime 的不同文件会误匹配（概率极低，且服务端分片对账会兜底）。

**③ 服务端对账（ListParts）是续传正确性的兜底**

进程被 SIGKILL 时存在"分片请求已到达 OSS 但响应丢失、checkpoint 未记录"的窗口。顺序模式禁止重传已有片号（`PartAlreadyExist`），因此每次续传必须先 `ListUploadedParts` 以**服务端记录为准**修正本地 checkpoint——多传的部分直接跳过，还能省流量。

**④ CLI 始终传入非 nil checkpoint**

SDK 约定 `ckpt == nil` 时为纯上传模式（不落盘）。CLI 首次上传也要传预填了文件身份（路径/文件名/大小/mtime）的 checkpoint，SDK 才会填充会话信息并触发 onSave。（这个约定曾导致一个 bug，见踩坑 #2。）

## 4. 踩坑记录（真实联调发现）

### 坑 1：initupload 偶发返回非加密响应 → Decrypt 越界 panic

**现象**：`slice bounds out of range [:23869] with capacity 144`，上传随机失败。
**根因**：initupload 偶发返回 144 字节的普通响应（疑似 WAF 拦截页/限流），`ec115.Decrypt` 不做校验直接按"前 2 字节=长度"硬解，切片越界；`Decrypt` 里的 `recover` 把 panic 转成了含糊的错误字符串。
**修复**：解密前校验长度边界；响应体以 `{` 开头（普通 JSON）直接透传不硬解；解密失败时错误信息携带响应体长度与可打印预览；顺带修复 lz4 解压输出缓冲固定 8KB 的隐性上限（改为倍增扩容）。
**教训**：`recover` 兜底 panic 只能防崩溃，不能替代输入校验——它会把可诊断的协议异常变成一堆无信息量的 runtime error。

### 坑 2：`ckpt=nil` 导致 checkpoint 从未写盘

**现象**：上传中断后重跑，永远从头传；`~/.115driver/uploads/` 目录根本不存在。
**根因**：CLI 首次上传时 checkpoint 匹配为空，把 `nil` 传给了 SDK；而 SDK 所有"填充会话信息 + 调 onSave"的代码都在 `if ckpt != nil` 里。
**修复**：CLI 始终构造并传入预填身份信息的 checkpoint。
**教训**："可选参数的 nil 分支"是行为开关时，调用方很容易在"没有历史状态"的场景误传 nil。要么让 SDK 在 nil 时也落盘，要么让调用方永不传 nil——二选一，不能靠约定。

### 坑 3：`PartAlreadyExist` —— 被 SIGKILL 撕开的窗口

**现象**：续传第 37 片时报 409 `PartAlreadyExist: For sequential multipart upload, you can't overwrite uploaded parts`。
**根因**：kill 发生在"OSS 已收到分片数据"与"客户端记录 checkpoint"之间。顺序模式下重传同片号被服务端拒绝。
**修复**：续传起点和分片失败两处都接入 `ListUploadedParts` 服务端对账，以服务端为准补齐/跳过。
**教训**：客户端记录的进度永远只能当作"已确认"的下界，服务端才是唯一事实源。

### 坑 4：ListParts 403 InvalidAccessKeyId —— STS token 必须每个请求都带

**现象**：对账静默失败（代码里 lerr 被吞掉走了回退路径），续传仍然撞 `PartAlreadyExist`。
**根因**：`ListUploadedParts` 没有像 `UploadPart` 那样带 `x-oss-security-token` 头。115 用 STS 临时凭证访问 OSS，**每个 OSS 请求都必须带 token**，缺了报 `InvalidAccessKeyId`。
**修复**：对账请求补充 `oss.SetHeader(OssSecurityTokenHeaderName, token.SecurityToken)`。
**教训**：错误被"尽力而为"的回退逻辑吞掉时，排障方向全错。回退路径至少要打日志（本次靠独立诊断程序直连 OSS 复现 403 才定位）。

### 坑 5：小文件 `oss: chunkNum invalid`

**现象**：传 2 字节的文本文件直接报错。
**根因**：`SplitFile` 对 <100KB 的文件按 1000 片切分时单片大小取整为 0 / 片数为 0，阿里云 SDK 直接报错（原 SDK 的 `RapidUploadOrByMultipart` 同样存在此问题，只是旧 CLI 走 PutObject 路径没暴露）。
**修复**：分片失败自动回退普通上传（PutObject 单次直传，小于 100KB 无续传价值）。

### 坑 6：懒加载进度条丢失 nil 守卫

**现象**：改为"传输开始才创建进度条"后，非终端（管道）场景 `SetCurrent` 空指针 panic。
**根因**：`CreateProgressBar` 在非终端返回 nil，原代码用 `if bar := ...; bar != nil` 守卫，重构懒加载时丢了。
**教训**：重构"提前初始化"为"惰性初始化"时，原初始化点的防御逻辑要跟着搬家。

### 坑 7（诊断陷阱）：进程"静默死亡"其实是壳工具回收 + 服务端已完成

**现象**：后台上传进程看起来异常退出、无任何输出，文件却"凭空"出现在账号里；同文件再传时 900ms "秒传完成"。
**根因**：诊断用的 shell 后台进程在命令会话结束时被回收，输出丢失；但其中一次实际已把 Complete 请求发给 OSS，115 服务端完成落库——后续上传闪传命中。期间 `ls` 看不到文件只是索引延迟。
**教训**：
- 排障时把"程序没输出"和"程序没执行"分开验证——用 `search`/`stat` 查服务端状态，而不是只看本地日志；
- 临时测试文件用随机内容时，务必意识到它们也会进入 115 的全局 SHA1 去重池，干扰后续测试预期。

## 5. 可复用经验

### 5.1 OSS multipart 续传通用清单

1. 持久化最小集：`uploadId` + bucket + object + **callback 参数**（Complete 时必需，且绑定业务语义）+ 已完成分片（Number/ETag/Size）+ 文件身份（路径/大小/mtime）+ 分片布局指纹。
2. 续传前用 `ListParts` 对账，服务端优先；本地记录只取**连续前缀 1..N**（顺序模式），乱序/缺号一律截断。
3. STS token：每个 OSS 请求都要带 security-token 头；长传中定时刷新（本项目 50 分钟），token 过期错误按可重试处理。
4. 两个必须特判的 OSS 错误码：`NoSuchUpload`（会话被服务端清理 → 重新 init，可用存储的 hash 免重算）与 `PartAlreadyExist`（请求已达但响应丢失 → 对账后跳过）。
5. 分片布局必须确定性（只依赖文件大小），否则 checkpoint 里的进度无法对号入座。

### 5.2 115 平台特性

- initupload 的 callback 绑定目标目录 → 任何"复用上传会话"的方案都要考虑目录变更语义。
- 闪传（SHA1 去重）是全局的：同一文件任何人传过都可秒传；中断重传前先闪传检测常常"因祸得福"。
- initupload 接口可能返回未加密的普通 JSON（WAF/限流），解密层必须先嗅探再硬解。
- 上传接口对 UA / appversion / 签名（md5Salt+SHA1 链）敏感，升级时注意保持与官方客户端一致。

### 5.3 工程方法

- **协议级功能先建独立诊断程序**（本项目的 `/tmp/upload_diag`：直接调 SDK、每步打点 stderr），比在 CLI 里加日志快得多，还能用 `timeout -s KILL` 精确制造中断。
- **原子写状态文件**：tmp 文件 + `os.Rename`，任意时刻被 kill 都不会留下半截 JSON。
- 匹配类逻辑（checkpoint 三元组、分片连续前缀、目录冲突）全部抽成纯函数并单测，网络相关的留给真机联调。
- 验证"中断恢复"最可靠的方式是真实 kill：`timeout -s KILL 6 ./115driver upload ...`，然后检查 checkpoint 内容、重跑、对文件 SHA1。

## 6. 实测验证记录（真实账号）

| 场景 | 结果 |
|------|------|
| 闪传（244MB 热门 whl） | 2.3s 完成，`/models` 落盘 SHA1 一致 |
| 普通分片上传（5/20/30MB 随机文件） | 全部成功，~190ms/100KB 片 |
| 中断续传（6s SIGKILL → 重跑） | checkpoint 保存 37 片 → `Resuming — 3.61 MB already uploaded` → 完成，checkpoint 清理 |
| 服务端对账（kill 撕开窗口） | 重跑时 reconcile 发现 18.16MB 已传，直接跳过 |
| 目录变更续传 | `Re-uploading into the new target` → 文件仅落在新目录，旧目录无残留 |
| 多文件上传 | 一条命令 3 个文件，失败汇总退出码非 0 |
| 目录上传 | 递归 + 嵌套子目录创建正确 |
| 顶层同名目录冲突 | 预检报错退出，未上传任何文件 |
| 小文件（2 字节） | PutObject 回退成功 |
| `make check`（vet+test+build） | 全部通过（新增单测：分片前缀/会话校验/错误码识别/checkpoint 存取/冲突检测） |

## 7. 改动文件清单

```
pkg/driver/upload_resume.go        新增：断点续传核心（checkpoint 类型 + Resumable 方法 + 对账）
pkg/driver/upload_resume_test.go   新增：纯逻辑单测
pkg/driver/upload.go               修改：initupload 响应解密加固（JSON 嗅探 + 预览）
pkg/driver/option.go               修改：UploadMultipartWithProgressFunc 选项
pkg/crypto/ec115/cipher.go         修改：Decrypt 边界校验 + lz4 缓冲扩容
cli/internal/checkpoint/           新增：checkpoint 存储包 + 单测
cli/cmd/upload.go                  重写：多文件/目录/续传 + hash 提示 + 懒加载进度条
cli/cmd/upload_test.go             新增：目录冲突检测单测
README.md                          修改：upload 用法与可续传说明（保持与上游内容一致）
README.zh-CN.md                    新增：完整中文用户文档与 fork 增强说明
DEVLOG.md                          新增：开发日志（由本地上传开发文档整理而来）
pkg/driver/driver_test.go          修改：真实 API 集成测试增加 RUN_115_INTEGRATION 守卫
```

## 8. 已知边界（后续可改进）

- 续传时目录变更会丢弃已传分片（若要保留，可参考 115cli 的"传完 Move"方案，代价是依赖旧目录存在）；
- 目录上传遇到嵌套同名目录是复用语义（cp -r 风格），与顶层的报错语义不同——如需全层级报错可加开关；
- checkpoint 无过期清理，本地文件删除后的孤儿 checkpoint 会一直留存（体积极小，可在 upload 时顺手清理同 key 过期项）；
- 进度条粒度是"每片完成"（100KB~几 MB 一跳），如需字节级平滑进度可在 ProgressFunc 内改用流式 reader 统计。
- `--skip-non-rapid-over-gb` 只作用于 CLI 使用的 `RapidUploadOrByMultipartResumable`；`RapidUploadOrByMultipart` 和 `RapidUploadOrByOSS`（上游文件）不经过守卫，因此 MCP 的 `upload_from_url` / `upload_from_local` 也不受该参数影响。

## 9. 当前集成状态

### 与上游的关系

本分支已合并上游 `main` 提交 `1cfb0d6`：

```text
fix: upload files of 5GB or more via multipart (#100)
```

合并时保留了本地断点续传架构，同时吸收上游对大文件 multipart 上传路径的修复。上游改动与本地增强在 `cli/cmd/upload.go` 和 `pkg/driver/upload.go` 存在历史重叠，后续同步时应优先保留 `RapidUploadOrByMultipartResumable` 体系，再把上游对 multipart 边界的修复映射到该路径。

`--skip-non-rapid-over-gb` 的钩子清单与合并核对方法见第 10.4 节。

### 默认测试策略

`pkg/driver/driver_test.go` 中依赖真实账号和 115 服务的用例通过 `requireIntegration` 守卫控制：

```bash
# 默认：不访问 115 API，只运行离线单元测试。
go test ./...

# 显式启用真实 API 集成测试。
RUN_115_INTEGRATION=1 COOKIE="..." go test ./pkg/driver
```

这样做的目的是避免普通开发流程误用真实 Cookie 创建文件、操作离线任务或触发服务端风控。新增真实 API 测试时应使用同一守卫。

---

## 10. 增量：跳过无法秒传的大文件（`--skip-non-rapid-over-gb`）

### 10.1 需求

秒传失败（115 服务器上没有相同 SHA1）的文件默认会回退为普通上传。新增 CLI 参数 `--skip-non-rapid-over-gb N`（单位 GB，可用小数）：**秒传失败且大于 N GB** 的文件不再上传，直接跳过并输出提示。默认 `0` 表示不跳过，行为与之前完全一致。

### 10.2 设计

“是否秒传失败”只有在 `initupload` 返回后才知道，而这一步在 SDK 内部，CLI 无法提前判断，所以在 SDK 的回退点上加一个守卫回调，由 CLI 决定是否放行：

```
cli/cmd/upload.go  doUploadFile
  └─ opts += nonRapidSkipOptions()             ← 钩子 1（cli/cmd/upload_skip.go）
       └─ driver.UploadMultipartWithFallbackGuard(func(fileSize int64) error)
pkg/driver/upload_resume.go  resumableMultipartOnce
  ├─ 续传会话恢复前（params != nil）            ← 钩子 2
  └─ 秒传失败（status=1）后、Seek 之前           ← 钩子 3：guard 返回 error → 立即返回
cli/cmd/upload.go  record
  └─ asSkippedUpload(err) → recordSkipped      ← 钩子 4：不计入 failed，输出提示
```

- **SDK 只提供否决权，不内置策略**：guard 返回的 error 原样透传。CLI 用 `*skippedUpload` 标识“有意跳过”，`record` 据此记为非失败结果；其他调用方可以用同一选项实现不同策略。
- **续传会话同样经过 guard**：能续传的 OSS 会话必然来自一次失败的秒传，所以恢复传输前应用同一阈值。跳过时保留 checkpoint，之后不带参数重跑仍可续传。
- **秒传成功不触发 guard**：能秒传的文件再大也照常完成。
- **跳过不产生任何传输**：守卫在 `GetOSSToken` 之前返回，`onSave` 不会被调用。
- **非法值在参数解析阶段拒绝**：`nonNegativeFloat` 实现 `pflag.Value`，负数、NaN、Inf 早于鉴权和任何网络请求报错。

### 10.3 输出

文本模式，每个被跳过的文件一行，不算失败（退出码 0）：

```
Uploading movie.mkv (6.00 GB) — computing SHA1 checksum, please wait...
Skipped: /data/movie.mkv (6.00 GB): not eligible for rapid upload and larger than 5 GB (--skip-non-rapid-over-gb)
```

`--json`，`results` 中对应条目：

```json
{"local_path": "/data/movie.mkv", "remote_dir": "/remote/dir", "size": 6442450944,
 "skipped": true, "skip_reason": "not eligible for rapid upload and larger than 5 GB (--skip-non-rapid-over-gb)"}
```

### 10.4 为便于合并上游所做的拆分

本功能没有修改任何既有行，改动全部是“新文件 + 纯插入”：

| 文件 | 性质 | 改动 |
|------|------|------|
| `cli/cmd/upload_skip.go` | 新增 | 参数注册、阈值判断、`skippedUpload`、`recordSkipped` |
| `cli/cmd/upload_skip_test.go` | 新增 | 单测，以及走真实 `uploadFile` 流程的离线测试 |
| `pkg/driver/upload_fallback.go` | 新增 | `UploadMultipartWithFallbackGuard` 与 `checkFallbackGuard` |
| `pkg/driver/upload_fallback_test.go` | 新增 | canned transport 离线覆盖 5 条路径 |
| `cli/cmd/upload.go` | 与上游重叠 | 纯插入 4 处共 11 行（10.2 的钩子 1、4，`uploadOutcome` 两个字段，单文件汇总） |
| `pkg/driver/upload_resume.go` | 本分支独有 | 调用守卫 2 处（钩子 2、3）+ 文档 1 段 |
| `pkg/driver/option.go` | 上游文件 | 仅插入 `UploadMultipartOptions.FallbackGuard` 字段 |
| `pkg/driver/upload.go` | 上游文件 | **未改动** |

合并上游后如有冲突，按 10.2 的钩子编号逐个确认仍在；上游若改写了 `doUploadFile` 或 `record`，只需重新插入对应的那几行。

---

## 11. 增量：上传控制面偶发响应异常重试

### 11.1 现象

一次 619 个文件的上传任务中有 9 个失败，错误集中在三类：

1. `initupload` 响应解密失败，例如 `lz4 length ... out of bounds`；
2. OSS callback 返回体不是 JSON，导致 `invalid character ... looking for beginning of object key string`；
3. OSS 分片返回 `InvalidSecurityToken`，或 completion 阶段返回 `CallbackFailed`。

这些错误都具有偶发性。分片本身可能已经成功上传，旧逻辑却因为一次控制面响应异常直接终止整个文件。

### 11.2 修复

| 异常点 | 行为 |
|--------|------|
| `initupload` 加密响应解密失败 | 识别为 `errUploadControlResponse`，最多请求 3 次，按 2s、4s 退避 |
| `initupload` 响应 JSON 解析失败 | 同样进入控制面重试路径 |
| OSS 上传分片返回 `InvalidSecurityToken` | 下一次重试前刷新 STS token 并重建 OSS bucket |
| completion/callback 阶段返回 `CallbackFailed`、token 失效或 JSON 损坏 | 结束当前尝试前先重新调用 `initupload`；若文件已入库则命中秒传，否则开启新 OSS 会话 |

`CallbackFailed` 的重试方式有意不复用旧 `uploadId`：callback 失败时客户端无法确定 115 是否已经落库。重新执行 `initupload` 可以先做一次服务端去重检查；已入库的文件会立即秒传结束，避免盲目重传对象数据。若仍未入库，才重新发起 OSS 上传。

### 11.3 验证

新增离线单测覆盖可重试错误分类与 `initupload` 控制面错误标记：

```bash
go test ./pkg/driver -run 'Upload|Checkpoint|Fallback|Decrypt|Rapid|Retry'
go test ./pkg/crypto/... ./cli/...
go build ./...
```

完整 `go test ./pkg/driver` 会触发依赖 localhost HTTP test server 的 UA 用例；在受限沙箱中该测试因无法监听端口失败，与本次上传修复无关。

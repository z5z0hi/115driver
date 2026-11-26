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

## 9. 当前集成状态

### 与上游的关系

本分支已合并上游 `main` 提交 `1cfb0d6`：

```text
fix: upload files of 5GB or more via multipart (#100)
```

合并时保留了本地断点续传架构，同时吸收上游对大文件 multipart 上传路径的修复。上游改动与本地增强在 `cli/cmd/upload.go` 和 `pkg/driver/upload.go` 存在历史重叠，后续同步时应优先保留 `RapidUploadOrByMultipartResumable` 体系，再把上游对 multipart 边界的修复映射到该路径。

### 默认测试策略

`pkg/driver/driver_test.go` 中依赖真实账号和 115 服务的用例通过 `requireIntegration` 守卫控制：

```bash
# 默认：不访问 115 API，只运行离线单元测试。
go test ./...

# 显式启用真实 API 集成测试。
RUN_115_INTEGRATION=1 COOKIE="..." go test ./pkg/driver
```

这样做的目的是避免普通开发流程误用真实 Cookie 创建文件、操作离线任务或触发服务端风控。新增真实 API 测试时应使用同一守卫。

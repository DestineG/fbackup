# fbackup

`fbackup` 是一个纯 Go 标准库备份工具，支持本地目录和 Google Drive。用 `push` 保存可按时间点恢复的快照，用 `sync` 维护一份只新增或更新文件的目录副本。

## 本地快速开始

需要 Go 1.25 或更高版本。以下命令在项目根目录的 PowerShell 中运行。第一次初始化前应清空当前会话中指向其他绑定表的环境变量。

```powershell
go build -o build/fbackup.exe ./cmd/fbackup
$fb = ".\build\fbackup.exe"
$env:FBACKUP_PROVIDER = "local"
$env:FBACKUP_LOCAL_ROOT = Join-Path $env:TEMP "fbackup-backups"
$env:FBACKUP_BINDINGS_JSON = & $fb init --id funnie-blog --json
& $fb doctor --id funnie-blog
& $fb push --id funnie-blog --slot db/full --file README.md --meta source=manual --json
& $fb list --id funnie-blog --slot db/full
& $fb verify --id funnie-blog --slot db/full --latest --deep
& $fb pull --id funnie-blog --slot db/full --latest --out build/restored.md
& $fb sync --id funnie-blog --prefix source --dir internal --concurrency 2
& $fb list --id funnie-blog --sync-prefix source --json
& $fb pull --id funnie-blog --sync-prefix source --out-dir build/restored-source
& $fb prune --id funnie-blog --slot db/full --dry-run --json
```

`init` 只执行一次。请保存返回的 JSON，后续会话需要重新提供绑定表。使用多个备份或后端时，按 ID 和后端合并已有条目，避免覆盖其他绑定。推荐保存为工作区外的 UTF-8 文件。

```json
{
  "funnie-blog": {
    "gdrive": { "folder_id": "FOLDER_ID", "meta_file_id": "META_FILE_ID" },
    "local": { "root_dir": "D:\\Backups\\funnie-blog" }
  }
}
```

## 配置

| 环境变量 | 用途 |
| --- | --- |
| `FBACKUP_PROVIDER` | 必填，取 `local` 或 `gdrive` |
| `FBACKUP_BINDINGS_JSON` 或 `FBACKUP_BINDINGS_FILE` | 静态绑定表或文件路径，二选一 |
| `FBACKUP_LOCAL_ROOT` | 本地初始化的父目录，及无 ID 时 `doctor` 检查的目录 |
| `FBACKUP_GDRIVE_CREDENTIALS_JSON` 或 `FBACKUP_GDRIVE_CREDENTIALS_FILE` | 登录生成的凭据 JSON 或文件路径，二选一 |
| `FBACKUP_GDRIVE_ROOT_FOLDER_ID` | Drive 初始化的父目录 ID，优先于名称 |
| `FBACKUP_GDRIVE_ROOT_FOLDER_NAME` | 按名称查找或创建“我的云端硬盘”下的父目录，未指定 ID 和名称时直接使用根目录 |

运行期所有数据操作只接受已经绑定并验证的命名空间。缺少当前后端的绑定、绑定指向其他 ID、元数据文件不匹配或已移入回收站时，操作停止。更改初始化父目录不会改变已有绑定。

### Google Drive

准备启用了 Drive API 的桌面应用 OAuth 客户端配置，使用同一台计算机上的浏览器完成回环登录。

```sh
fbackup auth login --client-file /private/desktop.json --out /private/credentials.json
export FBACKUP_PROVIDER=gdrive
export FBACKUP_GDRIVE_CREDENTIALS_FILE=/private/credentials.json
export FBACKUP_GDRIVE_ROOT_FOLDER_NAME=Backups
fbackup doctor
fbackup init --id funnie-blog --json
```

保存并合并最后一条命令返回的绑定后，设置 `FBACKUP_BINDINGS_FILE`，再运行 `fbackup doctor --id funnie-blog`。使用相同的 OAuth 应用和账号，确保 `drive.file` 权限可以访问指定的目录。登录只申请该范围，终端显示一次性回环入口。授权请求使用 S256 PKCE 和随机状态值。凭据以 0600 创建并原子替换，Windows 上应同时使用仅本人可读的目录 ACL。不要将凭据放入备份源、命令参数、快照元数据或版本库。

初始化时，工具会先确认显式指定的父目录 ID 指向未删除的文件夹，再检查同名目录和相同的 `fbackup_id`，冲突时退出。元数据上传失败时，工具会尝试将刚创建且确认为空的命名空间目录移入回收站。Drive 允许同名目录，列表也可能暂时看不到其他进程刚创建的项。对同一父目录和 ID 请串行执行初始化，避免跨主机并发建库。若初始化中断，先检查目录与元数据再处理冲突。

运行期会分别读取已绑定的文件夹与 `.fbackup-meta.json` 的属性，并下载元数据验证内容。元数据文件必须带有 `managed_by=fbackup`、对应的 `fbackup_id` 和 `fbackup_role=namespace_meta`。新上传的文件在 `fbackup_rel_sha256` 中记录相对路径的 SHA-256，读取时兼容旧的 `fbackup_rel_path`。

## 命令和数据布局

```text
fbackup init --id ID
fbackup push --id ID --slot SLOT --file PATH [--meta KEY=VALUE ...]
fbackup sync --id ID --prefix PREFIX --dir DIR [--concurrency 2]
fbackup list --id ID [--slot SLOT | --sync-prefix PREFIX]
fbackup verify --id ID --slot SLOT [--run-id RID | --latest] [--deep]
fbackup prune --id ID --slot SLOT [--keep-daily 14] [--keep-monthly 12] [--min-keep 3] [--dry-run | --execute]
fbackup pull --id ID --slot SLOT (--run-id RID | --latest) --out FILE
fbackup pull --id ID --sync-prefix PREFIX --out-dir DIR
fbackup doctor [--id ID]
fbackup auth login --client-file PATH --out PATH
```

除登录以外的命令都支持 `--json`。成功结果写 stdout，失败信息写 stderr。JSON 错误含 `error` 和 `exit_code`。不回显底层 HTTP 错误正文或原始命令参数。

- ID 必须匹配 `^[a-z0-9][a-z0-9_-]{1,62}$`。槽位必须匹配 `^[a-z0-9][a-z0-9/_-]{0,62}$`，且不能以斜杠结尾或包含连续斜杠。
- 前缀和对象路径使用正斜杠分隔。禁止空段、点段、`..`、反斜杠、冒号、控制字符和保留名称，如 `.fbackup-meta.json`、`.trash`、`.fbackup-checksums` 和以 `.fbackup-tmp-` 开头的名称。源目录须由常规文件和目录组成。请把目标放在源目录以外。
- `push` 流式计算 SHA-256、MD5 和大小。运行 ID 采用 UTC 时间和 8 位随机十六进制后缀。载荷先写入 `snapshots/<slot>/<run_id>/<basename>`，核验通过才提交 `manifests/<slot>/<run_id>.json`。上传中断可能留下无清单的载荷，它不会出现在快照列表中。
- `list` 按清单创建时间倒序排列。指定槽位只匹配该完整槽位。指定 `--sync-prefix` 则返回文件列表、数量和总字节数。
- `verify` 默认选最新已提交快照，核对清单、路径、大小和哈希。加 `--deep` 会在下载过程中直接核对大小、SHA-256 和 MD5，无需临时文件。
- `sync` 每次建立一份远端索引，仅在大小、MD5 和 SHA-256 全部一致时跳过文件。更新 Drive 文件时创建新修订。文件与目录同名时拒绝写入。本地同步文件的原始校验值单独保存在 `.fbackup-checksums/`。源端移除文件不会触发远端删除。
- `pull` 先写同目录的临时文件，验证完整性后再替换目标。目录恢复按文件提交，先前已成功恢复的文件会保留。`pull` 和 `auth login` 的 `--out` 必须指定文件名，不能以路径分隔符结尾。
- `prune` 默认预演。保留集合取三项并集，即最新至少 3 份、最近指定天数内全部快照、从当前 UTC 自然月起向前指定月数内每月最新 1 份。天数或月数设为 0 可关闭该项。只有 `--execute` 才会依次软删每份过期快照的清单和载荷。回收站由本地 `.trash/` 或 Drive 提供。清理不会触及同步目录。
- Drive 上传遇到断连、限流或服务端暂时性错误时，先查询服务器确认的进度，再续传剩余字节。上传流在发送最后一段前核对源文件大小、SHA-256 和 MD5。若 Drive 返回的大小或 MD5 不符，工具只会尝试回收本次新建的文件，更新已有文件时保留原文件 ID 并报告错误。
- Drive 采用带随机抖动的指数退避。一次上传会话中，暂时性错误和无进展响应共用 4 次退避重试额度。数据传输和状态探测合计最多 32 轮。遇到 401 只强制刷新一次。存储配额不足、资源不存在时直接退出。

| 退出码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 1 | 参数、配置、文件操作或其他一般错误 |
| 2 | OAuth 认证失败，包括 `invalid_grant` |
| 3 | 资源不存在、命名空间未绑定、错配或初始化冲突 |
| 4 | 完整性校验失败 |
| 5 | 暂时性服务错误或重试耗尽 |

## 离线检查和构建

单元测试仅使用临时目录和回环 HTTP 服务。竞态检测需要平台支持和可用的 CGO 编译器。Linux 静态构建不依赖 CGO。

```sh
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o build/fbackup-linux-amd64 ./cmd/fbackup
```

Dockerfile 使用 `golang:1.25-alpine` 编译，最终镜像为 `scratch`，包含 `/fbackup`、CA 证书和临时目录。使用只读容器根文件系统时，为 `/tmp` 挂载可写卷。

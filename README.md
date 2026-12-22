# myqcloud-driver

腾讯云对象存储（COS）的命令行工具和 Go 驱动。使用腾讯云官方 [COS Go SDK v5](https://github.com/tencentyun/cos-go-sdk-v5) 发送请求、签名和传输数据。CLI 默认使用一个存储桶，日常命令只写对象路径。

## 安装与验证

需要 Go 1.25 或更新版本。在项目目录执行：

```bash
go build -o myqcloud-driver ./cmd/myqcloud-driver
./myqcloud-driver --help
```

在运行程序的环境中设置 `COS_SECRET_ID`、`COS_SECRET_KEY`；使用 STS 临时凭据时还要设置 `COS_SESSION_TOKEN`。密钥只从环境读取，不需要写进命令行参数或配置文件。建议用限制到目标桶或前缀的 CAM 子账号或临时凭据。

```bash
export COS_BUCKET='example-1250000000'  # 桶名必须带 APPID
export COS_REGION='ap-guangzhou'

./myqcloud-driver info                 # 检查当前桶的访问权限
./myqcloud-driver ls /                 # 列出当前桶根目录的一页结果
./myqcloud-driver buckets              # 列出可见的桶，不要求默认桶或地域
```

临时切换到另一个桶时使用 `--bucket other-1250000000 --region ap-shanghai`。这两个参数分别覆盖环境变量。`buckets` 需要 Get Service 权限；仅授权单桶的凭据可用 `ls` 验证对象列表权限，`info` 则需要 HEAD Bucket 权限。

## 日常操作

```bash
./myqcloud-driver mkdir -p /媒体/影片
./myqcloud-driver upload './电影 01.mp4' /媒体/影片/
./myqcloud-driver upload ./本地目录 /备份/             # 目录内容相对 /备份/ 上传
./myqcloud-driver ls -l /媒体/影片 --limit 50
./myqcloud-driver stat '/媒体/影片/电影 01.mp4'
./myqcloud-driver search '电影' --dir /媒体 --limit 20

./myqcloud-driver download '/媒体/影片/电影 01.mp4' ./
./myqcloud-driver download -r /媒体/影片/ ./影片          # 将前缀内容保存到 ./影片
./myqcloud-driver cp '/媒体/影片/电影 01.mp4' /备份/      # 保留原文件名
./myqcloud-driver mv '/备份/电影 01.mp4' /归档/片段.mp4   # 无尾斜杠：目标是完整对象键
./myqcloud-driver rename /归档/片段.mp4 重命名.mp4
./myqcloud-driver share /归档/重命名.mp4 --expires 30m

./myqcloud-driver rm /归档/重命名.mp4
./myqcloud-driver rm -r /备份/ --force                   # 批量删除前缀；禁止删桶根目录
```

- **路径与目录**：`/` 代表桶根；CLI 只去掉一个前导 `/`，其余按 COS 对象键传递，不把重复 `/` 合并。对象键里的 `.`、`..` 路径片段不支持。COS 目录是前缀，`mkdir` 只建立零字节目录标记，不需要逐级创建父目录。
- **列表与脚本**：`ls -r` 递归列出，但仍只返回一页。`--json` 把结果写入 stdout；错误以 `{"error":"…"}` 写入 stderr，并返回非零退出码。`ls` 的 `next_marker` 非空时，下一次原样传给 `--marker`。`search` 按文件名扫描前缀，不是服务端索引；桶很大时先限定 `--dir`。
- **传输**：目录上传递归，保留空目录但不跟随本地符号链接。大于 32 MiB 的对象走 SDK 分片 API；失败时尝试清理未完成分片。上传可能覆盖同名远端对象。下载默认不覆盖本地同名文件；通过 `--overwrite` 可替换。下载先暂存并检查长度及 COS 返回的 CRC64，再发布到目标文件；默认的原子防覆盖需要本地文件系统支持硬链接。递归下载遇到无法安全映射的对象名会报错，不会写出指定目录。
- **传输进度**：`upload` 和 `download` 默认在交互终端的 stderr 上显示当前文件的进度条、已传输字节和平均速度（MB/s，1 MB = 1,000,000 字节）。总大小已知且已有数据传输时，按平均速度估算当前文件的剩余传输时间；数据传完后等待 COS 确认或本地校验时显示「确认中」，不再估时。目录传输逐文件显示，不估算整个目录的剩余时间。下载未返回长度时只显示已传输字节和速度。`--no-progress` 可关闭进度条；`--json` 或 stderr 重定向到日志/管道时自动关闭。
- **复制、移动与删除**：`cp`、`mv`、`rename` 只处理同桶内单个不超过 5 GiB 的对象，可能覆盖目标。移动与重命名是“先复制、再删除”，不是原子操作；不要并发修改源和目标。`rm` 不加 `-r` 只删除指定的键。递归操作发生部分失败时不会回滚已完成项。版本控制桶里的删除遵循 COS 版本规则，本工具不清理历史版本。
- **分享**：临时链接在本地生成，不检查对象是否存在，也不修改公开权限。默认有效期 15 分钟；STS 凭据过期时，链接可能提前失效。不要把链接写入公开日志。

不包含 115 专属的扫码登录、离线下载或回收站功能。

## 大文件上传调速

大于 32 MiB 的文件默认以 2 路并发、32 MiB 分片上传。分片直接从文件读取，不会为每个 worker 分配一个分片大小的缓冲区；32 MiB 及以下仍走普通 PUT，目录仍逐个文件上传。`--concurrency 1` 可切回串行，允许 1–16；`--part-size-mib` 可设为 1–5120，超大文件会自动增大分片以满足 COS 的分片数量限制。

在斐讯 N1 等接机械硬盘的设备上，建议用同一个至少 128 MiB 的文件、同一个 COS 桶，对比 1、2、4 路的整次耗时。例如：

```bash
time ./myqcloud-driver upload /mnt/usb/backup.tar /speed-test/c1.tar --concurrency 1
time ./myqcloud-driver upload /mnt/usb/backup.tar /speed-test/c2.tar --concurrency 2
time ./myqcloud-driver upload /mnt/usb/backup.tar /speed-test/c4.tar --concurrency 4
```

先保持分片大小一致；如果测试文件只有 64–128 MiB，可另用 `--part-size-mib 16` 一起对照测试。分片更小会增加请求次数。测试会写入 COS 对象，建议用标准存储测试，测完按需清理。若提速不明显，先验证同设备的外网上行（8 Mbps = 1 MB/s）、同地域 COS 链路和磁盘读取。例如 `dd if=/mnt/usb/backup.tar of=/dev/null bs=4M count=128` 只读不写源盘；注意缓存可能掩盖实盘速度。若并发越高越慢，保留 1–2 路，排查机械盘寻道、USB 供电、网口或代理。

## 归档存储与恢复

```bash
./myqcloud-driver upload ./backup.tar /备份/backup.tar --storage-class DEEP_ARCHIVE
./myqcloud-driver upload ./本地目录 /归档/ --storage-class ARCHIVE

./myqcloud-driver restore /备份/backup.tar --days 3 --tier Standard
./myqcloud-driver stat /备份/backup.tar --json
# 确认可读后再下载
./myqcloud-driver download /备份/backup.tar ./
```

- `--storage-class` 适用于普通上传、分片上传和目录中的所有文件。省略时由 COS 选择默认类型，空目录标记也保持默认。可选 `STANDARD`、`STANDARD_IA`、`ARCHIVE`、`DEEP_ARCHIVE`、`INTELLIGENT_TIERING`、`MAZ_STANDARD`、`MAZ_STANDARD_IA`、`MAZ_ARCHIVE`、`MAZ_INTELLIGENT_TIERING`；实际可用性因桶和地域而异，参见 [COS 存储类型](https://cloud.tencent.com/document/product/436/33417)。
- `restore` 只提交一个对象的恢复请求，不等待完成；`download` 不会自动发起恢复。普通归档的临时可读副本可保留 1–365 天，默认 1 天。深度归档只支持 `Standard`（约 12–24 小时）和 `Bulk`（约 24–48 小时）；普通归档还支持 `Expedited`。智能分层的归档层或深度归档层用 `--days 0`，恢复后对象回到高频层，不生成临时副本。恢复需要 `cos:PostObjectRestore` 权限，可能产生取回和临时副本费用，详见 [COS 恢复接口](https://cloud.tencent.com/document/product/436/12633)。
- 对于归档对象，`stat` 中 `RESTORE`（JSON `restore`）显示 `ongoing-request="true"` 表示仍在恢复，`false` 时留意 `expiry-date` 是否仍有效；没有该字段不代表已经可读。如果 COS 返回预估信息，会显示 `RESTORE DETAILS`（JSON `restore_details`）。智能分层对象也可看 `STORAGE TIER`（JSON `storage_tier`），回到 `FREQUENT` 后可下载。参见 [HEAD Object](https://cloud.tencent.com/document/product/436/7745)。

## Go 驱动

```go
import "github.com/holll/myqcloud-driver/pkg/driver"
```

```go
client, err := driver.New(driver.Config{
    Bucket:       os.Getenv("COS_BUCKET"),
    Region:       os.Getenv("COS_REGION"),
    SecretID:     os.Getenv("COS_SECRET_ID"),
    SecretKey:    os.Getenv("COS_SECRET_KEY"),
    SessionToken: os.Getenv("COS_SESSION_TOKEN"),
})
if err != nil {
    return err
}
page, err := client.List(ctx, "媒体/", "", 100, false)
if err != nil {
    return err
}
for _, item := range page.Entries {
    fmt.Println(item.Key)
}
```

驱动层收原始 COS 键或前缀，不会删除 CLI 用作路径起点的 `/`。网络请求和传输接受 `context.Context`。指定存储类型可调用 `client.UploadWithOptions(ctx, local, key, driver.UploadOptions{StorageClass: "DEEP_ARCHIVE"})`；恢复调用 `client.Restore(ctx, key, 3, "Standard")`。需要获取传输进度时，可在 `UploadWithOptions` 或 `DownloadWithOptions` 的选项中设置 `Progress` 回调。

## 排障

- **403 / AccessDenied**：检查凭据、STS Token 是否过期，以及 CAM 是否授权具体动作（例如列目录需要 `GetBucket`，移动还需要复制与删除权限）。
- **找不到存储桶或地域错误**：`COS_BUCKET` 填完整的 `桶名-APPID`，`COS_REGION` 填桶实际所在地域。
- **文件夹为空或下载不到**：确认对象键是否大小写匹配；`download -r` 按 `路径/` 子树列举，普通 `download` 则只取精确对象。
- **上传中止**：程序会尝试终止分片；如果进程被强制结束或网络不可用，建议在 COS 为未完成分片配置生命周期清理规则。

本地测试使用模拟 COS HTTP 响应，无需真实凭据：

```bash
go test ./...
go vet ./...
```

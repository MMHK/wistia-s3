# 長視頻 HLS/TS 自動切片（ffmpeg）計畫

**Created**: 2026-11-25
**Status**: 🟡 In Progress（Phase 0 基礎設施升級進行中）
**Priority**: Medium

---

## Background & Goals

最終播放場景是 **PWA embed**。目前 S3 上全部是完整 mp4，播放器靠 `@silvermine/videojs-quality-selector` 在多個 mp4 之間換來源，Service Worker 若要離線快取，只能面對單一大檔 + Range request（206 partial），實作與失效管理都麻煩。

目標：

1. 提供**獨立的 patch API**（`POST /hls/{hash}`），針對已在 S3 的影片，用 **ffmpeg remux** 產出 HLS（m3u8 + ts）。
2. **不進入 `MoveToS3` 流程**：move/sync 行為完全不變，HLS 只在被明確呼叫時執行。
3. 觸發條件：影片長度 **> 20 分鐘（1200 秒）**，短於門檻預設跳過（可用 `forceRefresh=true` 強制）。
4. ts 切成小段且 URL 不可變 → Service Worker 可以 cache-first 逐段快取、逐段淘汰。
5. **mp4 保持不變**（同時保留），HLS 是增量產物，舊資料與舊客戶端完全不受影響。

---

## 前置：基礎設施升級（Dockerfile / Go / Logger）

HLS 需要 ffmpeg，順勢把映像與工具鏈整理乾淨。**注意：這幾項會影響全站，建議獨立成一個 PR 先上，不要跟 HLS 功能綁在一起。**

### 1. Dockerfile：alpine → debian slim

現狀：`golang:1.24-alpine`（builder）+ `alpine:latest`（runtime），runtime 用 `apk` 裝 `libintl tzdata dumb-init mailcap`。

改用 Debian：

```dockerfile
FROM golang:1.26.4-bookworm AS builder
...
# vendor/ 係 gitignored 且被 .dockerignore 排除 → 一定要在 builder 內重新 vendor
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git \
 && rm -rf /var/lib/apt/lists/* \
 && go mod vendor \
 && CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -trimpath -ldflags="-s -w" -o wistia-s3

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ffmpeg tzdata dumb-init media-types \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -r appgroup \
 && useradd -r -g appgroup -m -d /home/appuser -s /usr/sbin/nologin appuser
```

> ⚠️ `vendor/` 被 `.gitignore` 忽略（第 2 行 `/vendor`）且 `.dockerignore` 明寫 `vendor`，
> 所以 image build **必須**保留 `go mod vendor`（需要網路 + git + CA），不能假設 vendor 已提交。
> 本機 host 連不到 `proxy.golang.org`，故預設 `GOPROXY=https://goproxy.cn,direct`，CI 可用 `--build-arg GOPROXY=...` 覆寫。

重點差異：

| Alpine | Debian | 原因 |
|---|---|---|
| `apk add --no-cache` | `apt-get install --no-install-recommends` + `rm -rf /var/lib/apt/lists/*` | 控制映像大小 |
| `libintl` | **移除** | glibc 已內建 gettext，那是 musl 的補丁 |
| `mailcap` | `media-types` | 提供 `/etc/mime.types`；Go `mime.ExtensionsByType`（`wistia.go:490`）依賴它決定副檔名 |
| `addgroup -S` / `adduser -S` | `groupadd -r` / `useradd -r` | 語法不同 |
| — | `ca-certificates` | Debian slim 預設沒有 CA，S3/Wistia HTTPS 會失敗 |
| — | `ffmpeg`（bookworm 5.1.x） | HLS muxer 需求，`-c copy` 足夠 |

映像大小：**實測 801MB**（原 alpine 版約 30MB）。拆解：`/usr/lib/x86_64-linux-gnu` 約 459MB（ffmpeg 的 libav*/libx264 等共享庫為主），binary 僅 18MB。
若之後在意大小，可考慮靜態 ffmpeg build 或把 ffmpeg 移到獨立 worker image；現階段先接受（HLS 功能需要它）。

> ⚠️ 已知取捨與 follow-up（不在 Phase 0 範圍）：
> - `docker-compose.yml` 仍有 `extra_hosts: dl-cdn.alpinelinux.org` 的舊 workaround，轉 Debian 後已無作用，可刪。
> - Dockerfile ENV 有重複的 `S3_SECRET`，且缺 `S3_CLOUDFRONT_DIST_ID`（既有問題）。
> - `EXPOSE 3031` 與 `LISTEN=0.0.0.0:8843` 不一致（既有問題）。
> - `CMD` 是 shell form，signal 傳遞依賴 `dumb-init`（既有寫法，暫不動）。

### 2. Go 版本升級：1.21 → 1.26（pin 1.26.x）

不跟 1.27，鎖 **1.26 系列**。理由：1.27 太新（2026-08 才出），1.26 已進入 patch 穩定期，且本機 toolchain 就是 `go1.26.4`，Host 與 Docker 一致，本機跑 `go build` / `go test` 的結果可直接對照容器。

現狀嚴重不一致：

| 位置 | 目前 | 應改為 |
|---|---|---|
| `go.mod` | `go 1.21` | `go 1.26` + `toolchain go1.26.4` |
| `Dockerfile` builder | `golang:1.24-alpine` | `golang:1.26.4-bookworm` |
| `docker-compose.e2e.yml` | `image: golang:1.21` | `golang:1.26.4-bookworm` |
| `AGENTS.md`（多處指令） | `golang:1.21` | `golang:1.26.4-bookworm` |

> `golang:1.26.4-bookworm` 已確認存在（Docker Hub tag 清單含 `1.26.4-bookworm` / `1.26-bookworm` / `1.26.4`）。
> 建議釘到 patch 版 `1.26.4` 以便重現；若想自動收 patch 可改用 `1.26-bookworm`。

升級步驟（**第 0 步是硬阻塞，見下**）：

0. **先修 vendoring 不一致**：`vendor/modules.txt` 把 `github.com/op/go-logging` 標成 `## explicit`，但 `go.mod` 已無此 require，導致所有 package-loading 指令（`go build` / `go list` / `go test` / `go fix -diff`）在 1.21 與 1.26 下都直接失敗 `inconsistent vendoring`。程式碼已無 go-logging 引用，做法是 `go mod tidy` 後重新 `go mod vendor`，讓它從 vendor 移除；並確認 `opencc`、`aws-sdk-go` 等仍完整。
1. `go.mod` 改 `go 1.26`，加 `toolchain go1.26.4`
2. 用 `golang:1.26.4-bookworm` 重跑 `go mod vendor`，確認 `vendor/modules.txt` 與 `go.mod` 一致
3. `go build ./...`、`go vet ./...`、`go test ./pkg/...`（需 `.env`）
4. vendored 依賴風險：`aws-sdk-go v1.54.17`（已 EOL 但仍可編譯）、`boltdb v1.3.1`（老但純 Go）、`opencc v0.3.13`（已確認純 Go、無 cgo，`CGO_ENABLED=0` 可過）
5. **AGENTS.md 的 go fix 規則要同步改寫**：目前寫死「module is go 1.21，不准跑 `go mod vendor` / 不准套 1.25+ 的 fixer」。升到 1.26 後這段會自相矛盾，必須改成「module 是 go 1.26，`rangeint` / `stringsseq` / `omitzero` 等已可用；仍禁止直接跑 bare `go fix`，一律 `-diff` 後人工審」。這是 Task 0b 的一部分。

### 3. Logger：已經是 slog，不需要「遷移」

查證結果：`pkg/log.go` **已經** 是 `log/slog`（JSON handler + `LOG_LEVEL` 環境變數），
舊的 `go-logging` 早在 commit `7339ec5` 就移除了，全 repo 也找不到 logrus/zap 等殘留。

所以這項不是升級，而是**收尾與強化**，可選：

| 項目 | 現狀 | 建議 |
|---|---|---|
| handler 格式 | 固定 JSON | 支援 `LOG_FORMAT=json|text`，本機開發用 text 可讀性更好 |
| level 解析 | 手寫 switch | 改用 `slog.Level.UnmarshalText`，支援數字與大小寫 |
| 全域 default | 只有 `pkg.Log` | 加 `slog.SetDefault(Log)`，讓 `log.Printf` 也走同一格式 |
| 來源位置 | 無 | 可選 `AddSource: true`（debug 用，production 關閉） |
| context | 未使用 | 長流程（task/goroutine）可逐步改用 `Log.InfoContext`，非必要 |

### 4. ffmpeg：minimal static build（Option C，取代 ldd 閉包 copy）

背景：Debian `ffmpeg` 包 801MB；只 copy ldd 閉包仍有 517MB（閉包實測 236MB，因 `libavcodec`/`libavfilter` 把所有 codec 與 `libass → cairo/pango/glib → icu` 鏈標成 `DT_NEEDED`）。本專案只用 `-c copy` remux，唔需要 encoder / filter / 硬體加速，所以自建 minimal static 版本。

#### 版本與來源（pin）

| 項目 | 值 |
|---|---|
| 版本 | **ffmpeg 8.1.3**（2026 年的成熟分支；9.x 已出但暫不跟，避免 muxer 行為變動） |
| URL | `https://ffmpeg.org/releases/ffmpeg-8.1.3.tar.xz` |
| SHA256 | `7138d28c96d9d3e3af4ee3d8cad72741f8ffb40da90c1112235dea3ecd3178a3` |
| 大小 | 11,732,036 bytes |

> 升級節奏：只喺需要安全修補時 bump `FFMPEG_VERSION` + `FFMPEG_SHA256`，並重跑 remux 驗證。
> 官方 release 目錄冇提供 `.sha256` 檔（只有 `.asc`），所以 checksum 以首次下載實測值 pin 住，build 時用 `sha256sum -c` 驗證。

#### Builder stage

```dockerfile
FROM debian:bookworm-slim AS ffmpeg-build

ARG FFMPEG_VERSION=8.1.3
ARG FFMPEG_SHA256=7138d28c96d9d3e3af4ee3d8cad72741f8ffb40da90c1112235dea3ecd3178a3

RUN apt-get update && apt-get install -y --no-install-recommends \
      build-essential nasm pkg-config xz-utils ca-certificates curl \
 && rm -rf /var/lib/apt/lists/* \
 && curl -fsSL -o /tmp/ffmpeg.tar.xz \
      "https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" \
 && echo "${FFMPEG_SHA256}  /tmp/ffmpeg.tar.xz" | sha256sum -c - \
 && mkdir -p /src && tar -xJf /tmp/ffmpeg.tar.xz -C /src --strip-components=1

WORKDIR /src

RUN ./configure \
      --disable-everything \
      --disable-doc --disable-network --disable-autodetect --disable-debug \
      --disable-programs --enable-ffmpeg --enable-ffprobe \
      --enable-static --disable-shared --enable-small \
      --extra-ldflags="-static" \
      --enable-demuxer=mov,mpegts \
      --enable-muxer=hls,segment,mpegts \
      --enable-protocol=file,pipe \
      --enable-parser=h264,aac \
      --enable-bsf=aac_adtstoasc,h264_mp4toannexb \
 && make -j"$(nproc)" ffmpeg ffprobe \
 && strip ffmpeg ffprobe
```

#### 為什麼是這些 flag

| Flag | 原因 |
|---|---|
| `--disable-everything` | 由零開始，只開下面列出的組件 |
| `--disable-network --disable-autodetect` | 唔需要 http/tls/zlib/xlib/sdl，避免拉外部依賴 |
| `--disable-programs --enable-ffmpeg --enable-ffprobe` | 只編兩個 CLI，唔編 ffplay |
| `--enable-demuxer=mov` | 讀 `.mp4` / `.m4v`（Wistia asset） |
| `--enable-demuxer=mpegts` | 讀回 ts 做驗證 / 容錯 |
| `--enable-muxer=hls,segment,mpegts` | HLS 輸出（hls 需要 segment + mpegts） |
| `--enable-protocol=file,pipe` | 本地暫存檔與 pipe |
| `--enable-parser=h264,aac` | ffprobe 判斷 codec、muxer 切 segment 需要 |
| `--enable-bsf=aac_adtstoasc,h264_mp4toannexb` | MP4 → TS 必要 bitstream filter（ffmpeg 會自動套用） |
| `--enable-static --disable-shared --extra-ldflags="-static"` | 單一 binary，runtime 唔需要任何 `.so` |
| `--enable-small` + `strip` | 體積 |

#### Runtime stage

- 刪走 `ffmpeg-src` 與 wrapper，改為：
  ```dockerfile
  COPY --from=ffmpeg-build /src/ffmpeg /src/ffprobe /usr/local/bin/
  ```
- 唔需要 `LD_LIBRARY_PATH`、唔需要 `/usr/local/lib/ffmpeg`。
- runtime apt 維持 `ca-certificates tzdata dumb-init media-types`（無 ffmpeg 包）。

#### 實測結果（2026-11-27）

| 指標 | 結果 |
|---|---|
| Build | 首次即成功，**1 分 40 秒**（含下載 11MB source + 編譯），SHA256 gate `OK` |
| ffmpeg / ffprobe | **8.1.3**，`ldd` → `not a dynamic executable` |
| Binaries 合計 | **5.67 MB**（ffmpeg 2.92MB + ffprobe 2.74MB），單一 layer |
| image size | `docker image ls` **172MB**；`inspect .Size`（壓縮）**42.9MB**；rootfs 匯出 **103.1MB** |
| 對比 | 801MB → 172MB（`ls` 口徑 -78%）；壓縮 145.9MB → 42.9MB（-71%） |
| 真實 remux | `in.m4v`（h264+aac）→ `-c copy -f hls` → `out.m3u8` + `seg_000.ts`，ffprobe 報 `h264` / `aac` |
| 真實 22 分鐘素材 | `tests/example.m4v`（1334.73s / 32.2MB）→ **223 個 ts、37.58MB、5.14 秒完成**；playlist `EXTINF` 總和 = 1334.73s（零誤差）；首段 6.000s、末段 2.787s；segment 可被 ffprobe 讀出 h264+aac |
| B1 回歸 | `/app/temp.json`、`/app/wista-s3.db` 可寫，啟動 log 正常 |
| configure 調整 | **無**，計畫中的 flag 一次過通過 |

> 注意：Docker Desktop 用 containerd image store 時 `docker image ls` 會把「未壓縮 layer 總和 + 壓縮總和」相加（例如 `debian:bookworm-slim` 單獨顯示 116MB，但實際 layer 85.3MB / 壓縮 28.3MB）。所以 172MB 係顯示口徑，真實 footprint 為 **103MB rootfs / 42.9MB 壓縮**，低於原定 110~140MB 目標。
>
> ffmpeg 8.1.3 已移除 `-parsers` CLI 選項，驗證 parser 要改看 configure 輸出（`Enabled parsers: aac ac3 h264`）或直接跑真實 remux。

#### 風險與回退

- **風險**：flag 漏開會令 remux 失敗（例如缺 parser 或 bsf）。以真實 remux 測試作 gate。
- **風險**：build 時間增加（約 3~6 分鐘）；layer cache 只在 ffmpeg ARG 或 configure 改變時失效。
- **回退**：保留已驗證的 517MB ldd 閉包方案（`ffmpeg-src` stage）作為 fallback；若 minimal build 在 30 分鐘內無法通過 remux，改回 517MB 並記錄原因。

---

## Player 端現況 Review（m3u8 URL 定義）

被 embed 的播放器是 npm 套件 `wistia-s3-player`，原始碼在 **`F:\TestProject\javascript\wistia-s3-player`**（本機版本 1.3.0；`wistia-s3/web` 目前安裝 1.2.3）。`wistia-s3` 的 `web/src/main.js` 只是 import 它的 dist，**播放邏輯不在本 repo**。

### 目前 URL 契約（`src/httpService.js`）

```js
const BaseURL = window.MEDIA_ENDPOINT
  || 'https://s3.ap-southeast-1.amazonaws.com/s3.test.mixmedia.com/wistia-backup/media';

fetchIndexAI(hashId)  → `${BaseURL}/${hashId}/index-ai.json`
getSubtitlesUrl(hashId) → `${BaseURL}/${hashId}/subtitles.vtt`
fetchAssets(hashId)   → `${BaseURL}/${hashId}/index.json`
```

sources 映射（`httpService.js:45-52`）：

```js
sources: list.filter(item => item.type.includes("VideoFile"))
  .map(item => ({ src: item.url, type: item.contentType, label: item.height }))
```

### 結論：**目前完全沒有 HLS/m3u8 的 URL 定義**

- 沒有 m3u8 path 慣例、沒有 `application/vnd.apple.mpegurl` 判斷、沒有 ABR 邏輯。
- `@silvermine/videojs-quality-selector` 是 **source-list 型**（多個 mp4 + `label`），不是 HLS level 型；`videojs-contrib-quality-levels` 雖在依賴樹中但播放器沒用到。
- 預設畫質靠 `640 < label < 1080`（`WistiaPlayer.vue:396-400`）挑，`label` 是 `height`。
- video.js 8.12 **內建 VHS**，只要給對 type 的 m3u8 source 就能播，所以播放器只需改「來源選擇」這一小段。
- 隱患：`BaseURL` fallback 寫死 **test bucket**，正式環境若沒注入 `MEDIA_ENDPOINT` 會打錯站。

### 建議的新 URL 契約：per-rendition 就地替換

不做 master playlist，而是**把每個解析度 asset 的 `url` 換成該解析度的 variant m3u8**，原 mp4 移到新欄位 `mp4Url`。這樣現有播放器（source-list + 畫質選單）完全不用改。

```
{prefix}/media/{hashId}/hls/{version}/{height}/index.m3u8
{prefix}/media/{hashId}/hls/{version}/{height}/seg_00001.ts ...
{prefix}/cloudfront/media/{hashId}/hls/{version}/{height}/...   # 有 CloudFront 時的鏡像
```

`{version}` = 來源 mp4 的內容指紋（例如 `sha1(fileSize + 前後幾 KB)` 取前 8 碼），保證 segment URL 不可變 → SW 可永久 cache-first；重新同步時 version 改變，自然失效。

`index.json` 的 asset（additive，`type` 不變）：

```json
{
  "type": "HdMp4VideoFile",
  "url": "https://demo.static.mixmedia.com/wistia-backup/media/yohn02neog/hls/ab12cd34/720/index.m3u8",
  "mp4Url": "https://demo.static.mixmedia.com/wistia-backup/media/yohn02neog/720.m4v",
  "fileSize": 102595003,
  "contentType": "application/vnd.apple.mpegurl",
  "width": 1280,
  "height": 720
}
```

規則：

| 欄位 | 處理 |
|---|---|
| `url` | 換成 `.../hls/{version}/{height}/index.m3u8` |
| `contentType` | 改成 `application/vnd.apple.mpegurl`（**必須**，否則 video.js 會當 mp4 解而失敗） |
| `mp4Url` | **新增**，保留原 mp4 URL（Go 端 ASR/索引與降級用） |
| `type` | **不變**（`Mp4VideoFile` / `MdMp4VideoFile` / `HdMp4VideoFile` / `IphoneVideoFile`），避免動到 `GetVideoFiles()` 與畫質 filter |
| `fileSize` / `width` / `height` | 不變（`fileSize` 仍記來源 mp4 大小，播放器不用它） |
| `OriginalFile` | **不切**，`url` 保持 `original.m4v` |

HLS 產生失敗時：`url` 保持原 mp4、不寫 `mp4Url`、`contentType` 不變 → 自動降級，播放器與 ASR 都照常。

### 消費者影響

| 消費者 | 讀什麼 | 需要改動 |
|---|---|---|
| 播放器 `wistia-s3-player` | `url` + `contentType` + `height` | **不需要**（video.js 8 內建 VHS） |
| DashScope 索引 `handler_index.go:209-214` | `sortedFiles[0].Url` | **要改**：優先取 `Mp4Url`，空才退回 `Url` |
| `AssetList.GetVideoFiles()` | `type` 包含 `VideoFile` | **不需要**（type 未變） |
| CloudFront 鏡像 `wistia.go:549-551` | 逐個 asset 改寫 `Url` | **要改**：`Mp4Url` 也要改寫成 CloudFront 域名 |
| PWA Service Worker | `index.json` | 建議 network-first（內容會更新），ts 才是 cache-first |

> 註：曾在計畫中評估「新增 `HlsVideoFile` + master.m3u8」的方案，但 `HlsVideoFile` 會被
> `strings.Contains(type, "VideoFile")` 命中，讓 DashScope 拿到 m3u8，且 master playlist 需要改播放器
> 才能處理 ABR。per-rendition 替換不需改播放器、不需發新 npm 版本，故採用此方案。
> master playlist / 真 ABR 留待 Phase 2（若之後要跨 rendition 自動調畫質再做）。

---

## Technical Approach

### 1. 既有 `MoveToS3` 的 60s timeout（獨立議題，不在 Phase 1 範圍）

`pkg/wistia.go:478-486` 的 `http.Client{Timeout: 60 * time.Second}` 是**整體** deadline（含讀 body），長片在 60 秒內下不完就 `context deadline exceeded`，且只 `Log.Error` + `return`，asset 被靜默跳過。

Phase 1 **不修**這條路徑（move flow 零改動），原因：

- HLS patch flow 的來源是 **S3 上已存在的 mp4**（public-read），不經 Wistia，因此不受此 60s 限制。
- patch flow 自己的下載器**不設總時長**，改為 `context` + `io.Copy` 落地到 `conf.TempDir`，並每 64MB 打一次進度 log。
- 但這意味著「>20 分鐘的片若從未成功 move，就沒有 mp4 可切」→ 仍列為 Task 12（獨立議題），不阻塞 Phase 1。

### 2. 觸發條件

在 `MoveToS3` 已經取得 `video.Duration`（`WistiaRespVideo.Duration`，float32 秒）：

```go
if conf.HLS.Enabled && video.Duration > conf.HLS.DurationThreshold {
    // 對每個 VideoFile（排除 OriginalFile）產 HLS
}
```

門檻以**時長**為準（預設 1200s），與檔案大小無關；可用 `HLS_DURATION_THRESHOLD` 覆寫。

### 3. ffmpeg 指令（remux，不重編碼）

逐個 rendition 執行（`-c copy` 只重封裝，速度快、無畫質損失）：

```bash
ffmpeg -hide_banner -loglevel error -i {height}.mp4 \
  -c copy -map 0:v:0 -map 0:a:0? \
  -f hls -hls_time 6 -hls_playlist_type vod -hls_list_size 0 \
  -hls_flags independent_segments \
  -hls_segment_filename "{out}/{height}/seg_%05d.ts" \
  "{out}/{height}/index.m3u8"
```

- `-c copy` 只能在 keyframe 邊界切 → 實際 segment 長度會浮動（通常 4~8s）。若來源 GOP 過大導致平均 segment > 10s，記錄 warning（Phase 2 再考慮 `-force_key_frames` 重編碼）。
- 音軌 muxed 進每個 variant（不做 separate audio group）→ SW 快取與播放邏輯最簡。
- 每個 rendition 產出一份 `index.m3u8`（單一 variant）+ 自己的 ts，**不需要 master playlist**。

#### 為什麼 `-c copy` 不需要轉碼（也不需要 H.263）

HLS + MPEG-TS 的標準視訊編碼是 **H.264/AVC（HEVC 為新式選項）**，音訊是 AAC/MP3/AC-3；**H.263 唔屬於 HLS**（H.263 係 3GP 年代 codec）。`-c copy` 只做「換容器」，codec 完全不變：

| 動作 | 層級 | 是否重編碼 |
|---|---|---|
| `-c copy` | 封裝（MP4 → MPEG-TS） | ❌ |
| `h264_mp4toannexb` | bitstream filter：AVCC 長度前綴 → Annex-B start code | ❌ |
| `aac_adtstoasc` | bitstream filter：ADTS ↔ raw AAC | ❌ |
| 切 segment | 只喺 keyframe 邊界切 | ❌ |

**實測證明**（`tests/example.m4v` → HLS，再用完整 ffmpeg 解碼比對 `framemd5`）：

```
video: frames_in=40042  frames_out=40042  → IDENTICAL（逐幀 hash 完全一致）
audio: frames_in=57482  frames_out=57482  → payload hash 一致；只有首個 packet 的
       dts/pts 由 4096 變 4095（MPEG-TS 90kHz 時間戳精度取整，非音質變化）
```

輸出檔案由 32.2MB 增至 37.6MB（+16%）純粹係容器開銷（188-byte TS packet、PAT/PMT、PES header、ADTS header），**唔係重新壓縮**。

真正需要轉碼（重編碼）的情況，本設計一律**跳過**而唔轉碼：

- 來源 codec 唔係 h264+aac（例如 MPEG-4 Part 2、H.263、MPEG-2、部分 HEVC）→ `ffprobe` gate 拒絕
- 需要多碼率 ABR（要重新 encode 每個 rendition）→ 不在 Phase 1 範圍
- 需要修正旋轉矩陣 / 可變 frame rate → 需要 filter，`-c copy` 做唔到（列為已知限制）

### 4. 資料流（獨立 Patch Flow，不碰 `MoveToS3`）

> 本節為概念流程；**實作契約以「Phase 1 詳細設計」（1.1~1.14）為準**。

#### API

| Method | Path | 說明 |
|---|---|---|
| POST | `/hls/{hash}` | 單片 patch；回傳 task ID |
| POST | `/hls` | 批次 `{"media": ["hash1", ...]}`；回傳 task ID |
| GET | `/tasks/{id}` | 沿用既有輪詢（不新增） |

Query：`?forceRefresh=true` — 已 patch 過或短片也強制重切。

#### 流程（goroutine + task 狀態）

```
POST /hls/{hash}
  → 建立 Task(RUNNING) → 立即回傳 task
  → goroutine:
      1. 讀影片 metadata：BoltDB `media` bucket；沒有就從 S3 抓 index.json 並回寫 DB
      2. if video.Duration <= HLS_DURATION_THRESHOLD && !force → SKIPPED（not too short）
      3. if 已有 mp4Url && !force → SKIPPED（already patched）
      4. for each asset where strings.Contains(type, "VideoFile"):
           a. src := asset.Mp4Url，空則 asset.Url（永遠以 mp4 為來源，不可拿 m3u8 當輸入）
           b. version := sha1(fileSize | int(duration) | height | src)[:8]
           c. 取得 hlsQueue 信號（HLS_WORKER_LIMIT，預設 1）
           d. 下載 src 到 conf.TempDir/{hash}/{height}.mp4（無總 timeout，io.Copy）
           e. ffprobe：codec 必須 h264+aac，否則標記 skip（不轉碼）
           f. ffmpeg -c copy remux → {temp}/{hash}/hls/{height}/
           g. 上傳 ts（video/mp2t）與 index.m3u8（application/vnd.apple.mpegurl）
              到 media/{hash}/hls/{version}/{height}/
           h. 清理 temp
      5. 至少一個 rendition 成功 → patch:
           url        = .../hls/{version}/{height}/index.m3u8
           mp4Url     = 原 mp4 URL
           contentType= application/vnd.apple.mpegurl
         其餘（失敗/跳過）asset 保持原狀
      6. 寫 index.json（S3 + CloudFront 鏡像；鏡像版要把 url 與 mp4Url 都改寫成 CloudFront 域名）
      7. 回寫 BoltDB `media` bucket
      8. CloudFront invalidation：/{prefix}/cloudfront/media/{hash}/*
      9. Task → FINISHED（含每個 rendition 的結果）；全數失敗 → FAILED，index.json 不動
```

#### 設計要點

- **來源**：只接受已在 S3/DB 的影片；找不到就回錯誤「請先執行 /move」，patch flow 不負責搬運。
- **原子性**：以「影片」為單位，index.json 只寫一次；部分 rendition 失敗時只 patch 成功的那些，失敗者保留 mp4。
- **可重入**：`forceRefresh=true` 會重切並覆蓋同 version 的檔案；version 改變時舊目錄會殘留，清理留待後續（可選 task）。
- **不動 move flow**：`MoveToS3`、`/move`、`/sync/wistia` 完全不修改。
- **與 ASR 的關係**：patch 後 `url` 是 m3u8，因此 `handler_index.go` 取源必須改讀 `Mp4Url`（Task 2）。

### 5. 並發與資源

> 核心原則：**永不重編碼**。`-c copy` 只做 demux/remux，CPU 為 I/O bound（單核約 5~15%），
> 若來源不是 h264+aac 或 GOP 異常，寧可跳過 HLS 也不 fallback 到轉碼。

#### CPU 限制（五層）

| 層級 | 設定 | 作用 |
|---|---|---|
| 併發 | `HLS_WORKER_LIMIT=1`（預設） | 全機同時只跑一個 ffmpeg，**最主要**的控制手段 |
| 排程 | patch flow 獨立執行，不與 `/move`、`/index` 同時跑 | 不與下載/上傳搶 I/O 與網路 |
| 行程 | `nice -n 19` + `ionice -c 3` + `-threads 1` | CPU 讓路、idle I/O class |
| 容器 | `deploy.resources.limits.cpus: "1.0"`、`memory: 512M` | 硬上限，防止失控 |
| 來源體檢 | `ffprobe` 檢查 codec 與 keyframe 間隔 | codec 非 h264+aac → 跳過；GOP > 10s → 只 warning，不轉碼 |

#### 其他資源

- temp 空間：一支 20 分鐘 1080p 約 1GB；建議文件標註 ≥ 5GB 暫存，`defer` 清理（含 panic）。
- S3 PUT 次數：33 分鐘 × 4 解析度 ÷ 6s ≈ 1,300 個 ts（約 $0.007/片），可忽略但需監控。
- 儲存：ts 總量 ≈ 原 mp4 大小（長片多一份），只切 >20 分鐘的片以控制成本。
- CloudFront invalidation：既有 `/{prefix}/cloudfront/media/{hashId}/*` 已涵蓋 `hls/` 子路徑。
- 失敗策略：patch 失敗不影響既有 mp4 與原 `url`；不寫 `mp4Url`、index.json 不變。

### 6. PWA / Service Worker 配合（embed 端）

- **Segment（ts）**：URL 不可變 → `cache-first`，可 `Cache.put` 逐段寫入並設總量上限 LRU 淘汰。
- **Playlist（m3u8）**：會隨 version 改變 → `network-first` 或 `stale-while-revalidate`，TTL 短。
- VHS 取 ts 是完整 GET（非 Range），SW 不需實作 206；若瀏覽器送 Range 則 pass-through。
- S3/CloudFront CORS 需允許 `GET`/`HEAD` 與 `Range`（index.json 已在用 CORS，預期已開，需驗證 ts 路徑）。
- 容量參考：20 分鐘 720p ≈ 300~400MB/rendition；建議只快取「當前選中 rendition」。
- `Content-Type` 必須正確，否則 VHS 會拒絕：`application/vnd.apple.mpegurl`、`video/mp2t`。

---

## Phase 1 詳細設計（2026-11-27 定案）

> 本節是**實作契約**：sub agent 依此寫碼，review 依此驗收。Phase 0 已完成基建
> （static ffmpeg 8.1.3、Go 1.26.4、Debian runtime、slog），Phase 1 只做「長片 HLS patch flow」。

### 1.1 決策一覽

| 項目 | 決策 | 理由 |
|---|---|---|
| 觸發方式 | `POST /hls/{hash}`、`POST /hls`，獨立於 `/move` | move flow 除互斥檢查外零改動 |
| 切哪些 rendition | **全部 `VideoFile`**（`OriginalFile` 不切） | 畫質選單每一項都能播 HLS，行為一致 |
| segment 長度 | 6s（`HLS_SEGMENT_TIME`） | SW 快取粒度 vs request 數的平衡 |
| 是否轉碼 | **永不轉碼**（`-c copy`）；codec 不合就跳過 | CPU 成本；避免畫質損失 |
| CloudFront | **不需要鏡像**：CF distribution 的 origin 就是整個 bucket，`https://<cf>/{prefix}/media/.../hls/...` 直接命中 S3 物件（與 mp4 的做法完全相同）。只有 `cloudfront/media/{hash}/index.json` 需要另寫一份 | 省掉每片 ~1,300 次 `CopyObject` 與整份 ts 重複儲存 |
| e2e ffmpeg | 主 Dockerfile 加 `e2e` stage，compose 用 `build.target` | 複用同一份 ffmpeg build，不重複設定 |
| move/patch 併發 | 雙向偵測，busy 就 **409 拒絕** | 避免兩種流程互相覆蓋 index.json |
| 預設開關 | `HLS_ENABLED=false` | 先單支 hash 驗證再全量 |
| 版本指紋 | 含 `HLS_GENERATOR_VERSION` 常數 | 改 ffmpeg 參數即換 version，SW 快取自然失效 |

### 1.2 設定：`HLSConf`（`pkg/conf.go`）

```go
type HLSConf struct {
	Enabled           bool    `json:"enabled"`
	DurationThreshold float64 `json:"duration_threshold"` // 秒
	SegmentTime       int     `json:"segment_time"`       // 秒
	WorkerLimit       int     `json:"worker_limit"`       // 同時 ffmpeg 數
	UploadConcurrency int     `json:"upload_concurrency"` // 單片影片上傳/複製並行
	FFmpegPath        string  `json:"ffmpeg_path"`
	FFprobePath       string  `json:"ffprobe_path"`
}

// Config 新增欄位
HLS *HLSConf `json:"hls"`
```

`func (this *HLSConf) MarginWithENV() *HLSConf` 對照表：

| Env | JSON key | 預設 | 說明 |
|---|---|---|---|
| `HLS_ENABLED` | `enabled` | `false` | 總開關 |
| `HLS_DURATION_THRESHOLD` | `duration_threshold` | `1200` | 秒；`duration >` 此值才切 |
| `HLS_SEGMENT_TIME` | `segment_time` | `6` | 秒 |
| `HLS_WORKER_LIMIT` | `worker_limit` | `1` | 同時執行的 ffmpeg 行程數 |
| `HLS_UPLOAD_CONCURRENCY` | `upload_concurrency` | `4` | 單片影片的 ts 上傳/複製並行度 |
| `FFMPEG_PATH` | `ffmpeg_path` | `ffmpeg` | 可用絕對路徑 |
| `FFPROBE_PATH` | `ffprobe_path` | `ffprobe` | 同上 |

規則：

- `Config.MarginWithENV()` 若 `this.HLS == nil` 就 `new(HLSConf).MarginWithENV()`，**永遠非 nil**（避免到處 nil check）。
- 數值環境變數解析失敗 → `Log.Warn` + 用預設值，**不要**讓服務起不來。
- 布林值接受 `1/true/yes/on`（大小寫不敏感），其餘為 false。
- `worker_limit` / `upload_concurrency` < 1 時強制為 1。
- 設定以 `HLS_ENABLED=false` 出貨；`.env.example` 與 README 同步補上。

### 1.3 資料模型（`pkg/wistia.go`）

```go
type WistiaRespVideoAsset struct {
	Type        string `json:"type"`
	Url         string `json:"url"`
	Mp4Url      string `json:"mp4Url,omitempty"`      // 新增：原 mp4 URL
	HlsVersion  string `json:"hlsVersion,omitempty"`  // 新增：產生時的版本指紋
	FileSize    int    `json:"fileSize"`
	ContentType string `json:"contentType"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	S3Key       string `json:"-"`
}
```

- `mp4Url` / `hlsVersion` 都是 **additive**：舊 index.json 沒有這兩個 key，`omitempty` 保證舊資料 round-trip 後不會多出空欄位。
- `hlsVersion` 除了 idempotency，亦方便排查「這支片是用哪一版 ffmpeg 切的」。
- `S3Key` 維持 `json:"-"`，patch flow 會把它設成 hls m3u8 的 key，供 CloudFront 改寫使用。

### 1.4 版本指紋（不可變 URL 的關鍵）

```go
const HLS_GENERATOR_VERSION = "ffmpeg8.1.3-hls1"

func HLSVersion(asset *WistiaRespVideoAsset, duration float64, mp4Url string) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%d|%.3f|%d|%s",
		HLS_GENERATOR_VERSION, asset.FileSize, duration, asset.Height, mp4Url)))
	return hex.EncodeToString(sum[:])[:8]
}
```

- 同一份來源 + 同一版產生器 → 同一 version → 重跑覆蓋同一批 key（idempotent）。
- 來源換了、或 ffmpeg 參數改了（bump const）→ version 改變 → SW 自然 miss，無需清快取。
- `S3_KEY` 佈局：`media/{hash}/hls/{version}/{height}/index.m3u8`、`.../seg_00000.ts`。

### 1.5 API 契約

| Method | Path | Body | 說明 |
|---|---|---|---|
| POST | `/hls/{hash}` | 無 | 單片 patch |
| POST | `/hls` | `{"media":["hash1","hash2"]}` | 批次 patch |

Query：`?forceRefresh=true` — 忽略 `hlsVersion` 比對，強制重切。

同步錯誤（HTTP status，非 task）：

| 情況 | Status | Body |
|---|---|---|
| body 解析失敗 / `media` 為空 | 400 | `{"status":false,"error":"..."}` |
| 任一 hash 正在 running 的 move task | 409 | `{"status":false,"error":"hash is being moved"}`（hash 記在 Warn log） |
| `/move` 時任一 hash 正在 running 的 hls task | 409 | `{"status":false,"error":"hash is being patched"}`（hash 記在 Warn log） |

> 註：`APIStandardError` 只有 `status` / `error` 兩個 JSON 欄位，為免為此新增 struct，
> 409 的具體 hash 只寫入結構化 log（`"hash", hashId`），body 保持既有錯誤契約。

成功一律回 `APIResponse` 包住的 `Task`（沿用 `/move` 模式）：

```json
{
  "status": true,
  "data": {
    "id": "1764200000000000000",
    "kind": "hls",
    "status": "running",
    "hashes": ["yohn02neog"]
  }
}
```

Task 終態（`GET /tasks/{id}`）：

```json
{
  "status": true,
  "data": {
    "id": "...",
    "kind": "hls",
    "status": "finished",
    "hashes": ["yohn02neog"],
    "result": [
      {
        "hash": "yohn02neog",
        "status": "patched",
        "duration": 1334.73,
        "patched": 3,
        "skipped": 1,
        "renditions": [
          {
            "height": 720,
            "status": "patched",
            "reason": "",
            "version": "ab12cd34",
            "segments": 223,
            "bytes": 39412930,
            "elapsedMs": 1902,
            "url": "https://.../hls/ab12cd34/720/index.m3u8",
            "mp4Url": "https://.../720.mp4"
          },
          {
            "height": 224,
            "status": "skipped",
            "reason": "source_not_h264_aac"
          }
        ]
      }
    ]
  }
}
```

- 每支影片 `status` ∈ `patched` / `skipped` / `failed`。
- **rendition 狀態語義（2026-11-27 review 定案）**：
  - `skipped` = 政策決定，不是錯誤：`duration_below_threshold`、`already_patched`、`source_is_playlist`、`source_not_h264_aac`、`no_video_files`、`no_video_stream`。
  - `failed` = 嘗試過但壞了：`ffprobe_failed`、`download_failed`、`remux_failed`、`upload_failed`、`metadata_unavailable`、`source_missing`（asset 完全沒有 URL，屬資料損壞）。
  - 影片層 `failed` 時，至少有一個 rendition 必須是 `failed`（不可出現「全部 skipped 但影片 failed」）。影片層 `skipped` 只計 `skipped` 類 reason。
- 全部 rendition 失敗或影片層級失敗 → 該項 `failed`，Task 整體 `TASK_STATUS_ERROR`；部分成功 → Task `finished` + 逐項狀態。
- `reason` 固定字串（見 1.7），方便測試 assert 與前端顯示。

### 1.6 流程（patch flow）

```
POST /hls[...]
  → 併發閘：任一 hash 在 running move task → 409
  → 建 Task{Kind:"hls", Hashes:[...], Status:running}
  → 每個 hash 一個 goroutine（批次時全部平行，但 ffmpeg 受 hlsQueue 限制）
  → goroutine:
      1. metadata：BoltDB FindVideoInfo → 沒有就抓 S3 `media/{hash}/index.json` 並回寫 DB
         （URL 用 GenerateVideoInfoURL 的 S3 版本，不走 CloudFront）
      2. duration 閘：video.Duration > threshold，否則 skipped(duration_below_threshold)
      3. GetVideoFiles()（已自動排除 OriginalFile）
      4. 逐個 rendition（序列）：
         a. mp4 := asset.Mp4Url；空則 asset.Url
            - mp4 以 .m3u8 結尾 → skipped(source_is_playlist)（絕不可拿 playlist 當輸入）
         b. version := HLSVersion(asset, video.Duration, mp4)
            asset.HlsVersion == version && !force → skipped(already_patched)
         c. 取 hlsQueue（HLS_WORKER_LIMIT）
         d. 下載 mp4 → {TempDir}/hls-{hash}/{i}-{height}/src.mp4
            （`{i}` 是迴圈索引：同一支片可能有兩個 asset 同高度，只按 height 命名會共用 out/ 並把上一輪的 seg_*.ts 算進來）
         e. ffprobe gate（1.7）→ 失敗 failed(ffprobe_failed / <codec reason>)；codec 不合屬政策 → skipped(<reason>)，保留原 url
         f. ffmpeg remux（1.8）→ {TempDir}/hls-{hash}/{i}-{height}/out/（remux 前先 RemoveAll out/）
         g. 上傳 ts（先）+ index.m3u8（最後）（1.9）
         h. 釋放 hlsQueue；刪除該 rendition 的 temp
      5. 至少一個成功 → 就地 patch 該 asset：
            url         = .../hls/{version}/{height}/index.m3u8
            mp4Url      = 原 mp4
            hlsVersion  = version
            contentType = application/vnd.apple.mpegurl
            S3Key       = hls m3u8 的 key（供 CF 改寫）
      6. 全數失敗 → 不寫 index.json，Task 該項 failed
      7. 寫 S3 index.json（一次）
      8. 有 CloudFront：**不鏡像 hls 物件**（CF origin 就是 bucket）
                        → 只寫 cloudfront 版 index.json（url 與 mp4Url 都改寫成 CF 域名）
                        → InvalidatePaths(["/{prefix}/cloudfront/media/{hash}/*"])
      9. BoltDB SaveVideoInfo（用 patch 後的 S3 版 JSON）
     10. 清理 {TempDir}/hls-{hash}
```

不變式：

- **index.json 每支影片只寫一次**（若無任何 rendition 成功則完全不寫）。
- **先上傳 ts，最後才上傳 playlist** → 不會出現「playlist 指向不存在的 segment」的中間狀態。
- **S3 版 index.json 先寫，CF 版後寫** → CF 版失敗時 S3 仍自洽。
- patch 只動成功的那幾個 asset，其餘保持 mp4 → 天然降級。
- move flow（`MoveToS3`）完全沒有 HLS 邏輯。

### 1.7 ffprobe gate（fail-closed，必須在 remux 之前）

指令（60s timeout，`exec.CommandContext`）：

```
ffprobe -v error -show_entries format=format_name,duration \
  -show_entries stream=index,codec_type,codec_name -of json src.mp4
```

判定（任何一項不符合 → `skipped`，**不改 url、不寫 mp4Url**）：

| 條件 | result |
|---|---|
| 執行失敗 / 非 0 exit / timeout | `ffprobe_failed` |
| JSON 解析失敗 | `ffprobe_failed` |
| 沒有 video stream | `no_video_stream` |
| video stream codec ≠ `h264` | `source_not_h264_aac` |
| 任何 audio stream codec ≠ `aac` | `source_not_h264_aac` |
| 有 audio stream 但全部被排除（不可能，防禦） | `no_audio_stream` |
| `duration` ≤ 0 或缺 | 用 Wistia `video.Duration`，記 warning |

補充檢查（**warning only，不拒絕**）：

- `ffprobe -select_streams v:0 -show_entries packet=pts_time,flags -read_intervals %+120` 掃前 120 秒的 keyframe（`flags` 含 `K`），最大間隔 > 10s → `Log.Warn`（segment 會變長，仍可播）。
  - 用 **packet** 而非 frame：minimal build 沒有 decoder，`-skip_frame nokey` 的 frame 路徑不可靠。
- ffprobe 的 duration 與 Wistia duration 相差 > 5% → warning（可能係 Wistia metadata 過時）。

> 這條 gate 是 Phase 0 review 的 M3 收尾：HEVC / mp3 / MPEG-4 Part 2 一律跳過，**不 fallback 到轉碼**。

### 1.8 ffmpeg 指令

```
ffmpeg -hide_banner -loglevel error -nostdin \
  -i {temp}/src.mp4 \
  -map 0:v:0 -map 0:a:0? -c copy \
  -f hls -hls_time 6 -hls_playlist_type vod -hls_list_size 0 \
  -hls_flags independent_segments \
  -hls_segment_filename {temp}/out/seg_%05d.ts \
  {temp}/out/index.m3u8
```

- 用 `exec.CommandContext`，**30 分鐘** timeout（20 分鐘 4K 片仍足夠）。
- 外層包 `nice -n 19` / `ionice -c 3`（若 `ionice` 不存在則自動退回只加 `nice`，只 warn 一次）。
- 不用 `-threads 1`：`-c copy` 沒有 encoder thread，demux 本來就單執行緒，加了只會誤導。
- stdout / stderr 收進 ring buffer（最後 8KB）供失敗時寫 log，避免長片錯誤訊息爆記憶體。
- 成功後驗證：`index.m3u8` 存在、含 `#EXT-X-ENDLIST`、至少 1 個 `seg_*.ts`。

### 1.9 上傳（不需要 CloudFront 鏡像）

| 對象 | Key | Content-Type | 方式 |
|---|---|---|---|
| ts | `media/{hash}/hls/{v}/{h}/seg_%05d.ts` | `video/mp2t` | `PutStream`，pool = `upload_concurrency` |
| playlist | `media/{hash}/hls/{v}/{h}/index.m3u8` | `application/vnd.apple.mpegurl` | `PutStream`（最後） |

- 全部 `PublicRead: true`。
- **不要用 `IStorage.Upload`**：它用 `mime.TypeByExtension`，`.m3u8` 在 runtime 可能解析成 `application/octet-stream`（VHS 會拒絕），且 `.ts` 會變 `video/mp2t` 但不可控；一律明確指定。
- **不需要 `cloudfront/media/.../hls/` 鏡像**：CF distribution 的 origin 就是整個 bucket，`https://<cfdomain>/{prefix}/media/{hash}/hls/...` 直接命中 S3 物件 —— 這與 mp4 的做法完全一致（mp4 從來沒有鏡像到 `cloudfront/`）。只有 `cloudfront/media/{hash}/index.json` 需要另寫一份（因為播放器讀的是該路徑）。
- 因此 `IStorage.CopyObject` **不需要**（review 後移除；e2e 測試仍用私有 S3 client 做 fixture 複製）。

### 1.10 併發與互斥

`Task` 擴充（`pkg/http.go`）：

```go
type Task struct {
	ID     string      `json:"id"`
	Kind   string      `json:"kind,omitempty"`   // "move" | "hls" | ""（其他既有端點不填）
	Hashes []string    `json:"hashes,omitempty"`
	Status string      `json:"status"`
	Result interface{} `json:"result,omitempty"`
}
```

- `handler_move.go`：建立 task 時填 `Kind: "move"`、`Hashes: list.HashList`（**唯一**的 move 改動，2 行）。
- `pkg/http.go` 新增：

```go
// 回傳第一個正在 running/init 且 kind 相符、包含 hashId 的 task；沒有則 nil
func findBusyTask(kind string, hashId string) *Task
```

- `/hls` 逐個 hash 檢查 `findBusyTask("move", hash)` → 409。
- `/move` 逐個 hash 檢查 `findBusyTask("hls", hash)` → 409（對稱，防反向覆蓋）。
- 只計 `TASK_STATUS_RUNNING` / `TASK_STATUS_INIT`；finished/error 自然釋放（task map 無 TTL，維持現狀）。
- 資源五層限制沿用原設計：`HLS_WORKER_LIMIT=1`（channel semaphore `hlsQueue`）→ nice/ionice → compose `cpus`/`memory` → duration 門檻 → codec gate。

### 1.11 e2e image 補 ffmpeg

主 `Dockerfile` 新增一個 stage（放在 `ffmpeg-build` 之後）：

```dockerfile
# E2E: Go toolchain + the same static ffmpeg, for docker-compose.e2e.yml
FROM golang:1.26.4-bookworm AS e2e
COPY --from=ffmpeg-build /src/ffmpeg /src/ffprobe /usr/local/bin/
WORKDIR /app
```

`docker-compose.e2e.yml`：

```yaml
services:
  e2e:
    build:
      context: .
      target: e2e
    # 移除 image: golang:1.26.4-bookworm
```

驗證：`docker compose -f docker-compose.e2e.yml build` 後 `ffmpeg -version` / `ffprobe -version` 可用，且 `go version` 仍是 1.26.4。

### 1.12 檔案與函式（實作介面）

`pkg/hls.go`（新檔，純邏輯，不碰 HTTP）：

```go
const HLS_GENERATOR_VERSION = "ffmpeg8.1.3-hls1"

type HLSProbeResult struct {
	FormatName string
	Duration   float64
	VideoCodec string
	AudioCodecs []string
}

type HLSRemuxResult struct {
	Segments      int
	Bytes         int64
	PlaylistPath  string
	Elapsed       time.Duration
}

type HLSHelper struct {
	Conf    *HLSConf
	queue   chan bool
}

func NewHLSHelper(conf *HLSConf) *HLSHelper
func (this *HLSHelper) Acquire() / Release()          // 對應 hlsQueue
func (this *HLSHelper) Probe(ctx context.Context, path string) (*HLSProbeResult, error)
func (this *HLSHelper) Validate(p *HLSProbeResult) error   // 純函式，回傳固定 reason
func (this *HLSHelper) Download(ctx context.Context, url, dst string) (int64, error)
func (this *HLSHelper) Remux(ctx context.Context, srcPath, outDir string, segmentTime int) (*HLSRemuxResult, error)
func HLSVersion(asset *WistiaRespVideoAsset, duration float64, mp4Url string) string
```

`pkg/handler_hls.go`（新檔）：`PatchHLS`（handler）、`patchHLSVideos`（goroutine）、`patchOneVideo`、`uploadRendition`、`rewriteForCloudFront`。

`pkg/http.go`：註冊路由、`hlsQueue` 初始化（`NewHTTP` 內 `make(chan bool, conf.HLS.WorkerLimit)`）、`findBusyTask`。

`pkg/storage.go` + `pkg/storage_s3.go`：`CopyObject`。

### 1.13 測試計畫（具體）

| 測試 | 需要 S3？ | 內容 |
|---|---|---|
| `TestHLS_ValidateTable` | ❌ | 純函式表驅動：h264+aac 通過；hevc / mp3 / 無 video / 空結果 → 對應 reason |
| `TestHLS_ProbeAndRemuxLocal` | ❌ | 用 `tests/example.m4v`（缺失則 `t.Skip`）：probe 通過、remux 出 **220±10** 段、playlist 有 `VOD`+`ENDLIST`、`EXTINF` 總和 1334.73±0.5s、耗時 < 30s |
| `TestHLS_VersionStable` | ❌ | 同輸入 → 同 version；改 fileSize/height/url/GENERATOR → version 改變 |
| `TestHLS_PatchIntegration` | ✅ | `HLS_TEST_HASH`（>20min 已 move 的片）→ 跑 patch → 檢查 S3 物件、index.json 的 url/mp4Url/contentType/type、CF 鏡像（若啟用）；再跑一次 → 全部 `already_patched`（idempotent） |
| `TestHLS_ShortVideoSkip` | ✅ | `HLS_TEST_SHORT_HASH` → `duration_below_threshold`，`hls/` 前綴無新物件 |
| `TestHLS_FFmpegMissingDegrade` | ✅ | `FFMPEG_PATH=/nonexistent` → 該項 `failed`/`skipped`，index.json 完全不變 |
| `TestHLS_BusyConflict` | ❌ | 假造 running move task → `findBusyTask` 命中、handler 回 409 |

失敗路徑的斷言一律是「index.json byte-identical 或缺少 hls 欄位」，不可只看 API 回傳。

### 1.14 已知限制（寫入 `docs/video-hls.md`）

1. 沒有 master playlist / 真 ABR（Phase 2）。
2. 非 h264+aac 一律跳過，不轉碼。
3. ts 比 mp4 大 16~22%（容器開銷），長片儲存成本約 ×1.9。
4. 舊 version 目錄不會自動刪除（可另開 cleanup task）。
5. 依賴 S3 public-read + CORS 允許 `GET`/`HEAD`/`Range`。
6. patch flow 只處理「已在 S3/DB」的影片；從未 move 的長片仍受 Task 12（60s timeout）限制。

---

## Affected Files / Routes / S3 Paths

### 本 repo（wistia-s3）

| File | Change |
|---|---|
| `pkg/hls.go` | **新檔** — ffprobe gate、ffmpeg 執行、版本指紋、下載器（1.12 介面） |
| `pkg/handler_hls.go` | **新檔** — `POST /hls/{hash}`、`POST /hls` handler、task 建立、patch 流程 |
| `pkg/http.go` | `Task` 加 `Kind`/`Hashes`；註冊 `POST /hls/{hash}`、`POST /hls`；`hlsQueue` 初始化；`findBusyTask` |
| `pkg/handler_move.go` | 建立 task 時填 `Kind:"move"` + `Hashes`（2 行，加互斥檢查）；**`MoveToS3` 本身不動** |
| `pkg/wistia.go` | `WistiaRespVideoAsset` 加 `Mp4Url` / `HlsVersion`；CloudFront 鏡像時一併改寫（**不動 `MoveToS3`**） |
| `pkg/handler_index.go` | DashScope 取源改為 `Mp4Url`（空則退回 `Url`） |
| `pkg/conf.go` | 新增 `HLSConf` + `MarginWithENV`（1.2） |
| `pkg/storage.go` | `IStorage` 加 `CopyObject` |
| `pkg/storage_s3.go` | 實作 `CopyObject`（保留 metadata / Content-Type） |
| `Dockerfile` | 新增 `e2e` stage（`golang:1.26.4-bookworm` + 同一份 static ffmpeg） |
| `Dockerfile` | builder → `golang:1.26.4-bookworm`；runtime → `debian:bookworm-slim` + apt ffmpeg |
| `go.mod` / `vendor/` | `go 1.21` → `go 1.26`（+ `toolchain go1.26.4`），修 vendoring 不一致後重跑 `go mod vendor` |
| `docker-compose.yml` | `deploy.resources.limits.cpus/memory`（Task 7） |
| `docker-compose.e2e.yml` | 改用 `build: {context: ., target: e2e}`（1.11） |
| `AGENTS.md` | 所有 `golang:1.21` 指令、「Go 1.21 pinned」與 go fix 版本規則全部改為 1.26 |
| `pkg/log.go` | 已是 slog；可選加 `LOG_FORMAT` / `slog.SetDefault` |
| `.env.example` | `HLS_ENABLED`、`HLS_DURATION_THRESHOLD`、`HLS_SEGMENT_TIME`、`HLS_WORKER_LIMIT`、`HLS_UPLOAD_CONCURRENCY`、`FFMPEG_PATH`、`FFPROBE_PATH` |
| `docs/video-hls.md` | **新檔** — URL 契約與 SW 快取指引（給 PWA 端） |
| `webroot/swagger/*` | 補 `/hls/{hash}` 與 `/hls` 的 spec |
| `pkg/hls_test.go` | **新檔** — 見 1.13 |

### 播放器 repo（`F:\TestProject\javascript\wistia-s3-player`）

**不需要改動**。per-rendition 替換後，播放器拿到的仍是「多個 source + label=height」，
只是 `src` 變成 variant m3u8、`type` 變成 `application/vnd.apple.mpegurl`，video.js 8 內建 VHS 直接支援。
（`web/package.json` 目前 1.2.3 與本機 repo 1.3.0 的版本落差是另一個獨立問題，不在本計畫範圍。）

### S3 路徑

- 新增 `media/{hashId}/hls/{version}/{height}/...`、`cloudfront/media/{hashId}/hls/{version}/{height}/...`
- 既有 `media/{hashId}/{height}.mp4`、`cover.*`、`original.*`、`index.json`、`index-ai.json`、`subtitles.vtt` **不變**

### API

- 新增 `POST /hls/{hash}`、`POST /hls`（task 模式）；`GET /tasks/{id}` 不變。
- `GET /media` 與 `/media?hash=` 回傳的 JSON 中，已 patch 的資產 `url` 會指向 m3u8、多一個 `mp4Url` 與 `hlsVersion`（皆 additive）。
- `MoveToS3` 邏輯不變；`/move` 只多了「同一 hash 有 running 的 hls task → 409」互斥檢查。
- Task 物件多 `kind` / `hashes` 兩個 additive 欄位，既有呼叫端不受影響。

---

## Tasks

| # | Task | Status | Sub Agent | Notes |
|---|------|--------|-----------|-------|
| 0a | Dockerfile：alpine → `golang:1.26.4-bookworm` + `debian:bookworm-slim`，apt 安裝 ffmpeg/tzdata/dumb-init/media-types/ca-certificates | ✅ Complete | general | builder 保留 `go mod vendor`；build/ffmpeg/mime/appuser 全數驗證通過 |
| 0b | 修 vendoring 不一致（移除 go-logging）→ `go mod tidy` + `go mod vendor` | ✅ Complete | general | 依賴版本零變動；`go.sum` 無 diff |
| 0c | Go 1.21 → 1.26：`go.mod` + `toolchain go1.26.4`、AGENTS.md（含 go fix 規則改寫） | ✅ Complete | general | 待 review |
| 0d | Logger 收尾：`LOG_FORMAT`、`LOG_SOURCE`、`UnmarshalText`、`slog.SetDefault` | ✅ Complete | general | 待 review |
| 0e | 修 `go vet` 失敗：`pkg/handler_index.go` 5 處 `fmt.Errorf(errMsg)` | ✅ Complete | general | `go vet` / `go build` / `go test -c` 全綠 |
| 0f | 修 Dockerfile review BLOCKER（`/app` root-owned）+ 移除 builder 冗餘 apt + 固定 uid 999 + ffmpeg「binary + ldd 閉包」分層瘦身 | ✅ Complete | general | 801→517MB；閉包實測 236MB，未達標故改走 0g |
| 0g | ffmpeg minimal static build（8.1.3，`--disable-everything` 只留 remux 所需組件） | ✅ Complete | general | 801→172MB（壓縮 42.9MB）；static、remux 驗證通過 |
| 0h | 最終 review 修正：ASR model、exec CMD、依賴層 cache、curl retry、ENV 重複、LGPL 授權、`.dockerignore`、加 `hls` demuxer | ✅ Complete | general | 真實 22 分鐘素材全流程驗證通過 |
| 1 | `WistiaRespVideoAsset` 加 `Mp4Url` / `HlsVersion`；CF 鏡像同步改寫 `mp4Url` | ✅ Complete | general | 純 additive；另加 `CloudFrontURL()` 支援 6 種 S3 URL 形式 |
| 1b | ~~`IStorage.CopyObject`~~ | ⏭️ Skipped | general | review 後發現 CF origin 就是 bucket，HLS 物件無需鏡像 → 介面方法已移除 |
| 2 | `handler_index.go` 取源優先 `Mp4Url` | ✅ Complete | general | 加 `videoSourceURL` / `hasMP4Source`，m3u8 一律拒絕 |
| 3 | `pkg/conf.go` + `.env.example` 加 `HLSConf`（1.2） | ✅ Complete | general | scratch test 覆蓋 6 個解析分支 |
| 4 | `pkg/hls.go`：probe / validate / download / remux / version | ✅ Complete | general | 容器實測 223 段 / 0.94s；修過 nice/ionice argv bug |
| 4b | `pkg/hls_test.go` 離線測試（1.13 前三項） | ✅ Complete | general | 另加 throttle / download httptest |
| 5 | `pkg/http.go`：`Task.Kind`/`Hashes`、`hlsQueue`、`findBusyTask`、路由 | ✅ Complete | general | semaphore 改由 `HLSHelper` 擁有；move 端加 409 |
| 6 | `pkg/handler_hls.go`：handler + patch 流程 + 上傳/鏡像/回寫（1.6/1.9） | ✅ Complete | general | 4 個 httptest；rendition 錯誤用 skipped+reason（待 review 裁決） |
| 7 | compose `cpus` / `memory` 上限 | ✅ Complete | general | `config` 解析為 cpus=1 / 512MiB |
| 7b | Dockerfile `e2e` stage + `docker-compose.e2e.yml` build target（1.11） | ✅ Complete | general | stage 必須在 runtime 之前，否則預設 build 會出錯 |
| 8 | Swagger spec 補 `/hls` 端點 | ✅ Complete | general | 只改 `js/swagger.json`；`swagger.yaml` 為過時 stub |
| 9 | 寫 `docs/video-hls.md`（URL 契約 + SW 快取策略 + 1.14 限制） | ✅ Complete | general | 350 行 |
| 10 | HLS e2e（獨立 testcase、隔離 S3 prefix、teardown 清理） | ✅ Complete | general | 5/5 子測試 PASS；`HLS_E2E=1` opt-in；teardown 因 IAM 無 `s3:DeleteObject` 受阻（已加 preflight，見 Open Questions #10） |
| 11 | 播放器改動 | ⏭️ Skipped | — | per-rendition 替換不需要改播放器 |
| 12 | 修 `MoveToS3` 60s timeout（獨立議題） | ⬜ Pending | — | 不在 Phase 1 範圍（見 Technical Approach 1） |

### Status Legend
- ⬜ Pending — not started
- 🔄 In Progress — sub agent working on it
- 🔍 Review — implemented, awaiting reviewer sign-off
- ✅ Complete — implemented and reviewed
- 🔴 Blocked — dependency or issue, needs resolution
- ⏭️ Skipped — not needed, with reason

---

## Testing Strategy

全部為整合測試（真實 Wistia API + S3，需 `.env`）：

> **標準測試素材**：`tests/example.m4v` — 22 分 14 秒（1334.73s）、h264 400x224 @30fps + aac 125kbps、32,227,103 bytes。
> 呢個正好命中「>20 分鐘」門檻，用嚟做 remux / segment 數 / 體積的基準。
> 檔案未入 git（32MB），測試前需自行放入；不存在時相關測試應 `t.Skip`。

1. **長片（>20min）**：`go test ./pkg/ -run TestHLS` → 檢查 S3 上 `hls/{version}/{height}/index.m3u8` 與 ts 存在、ts 數量 ≈ duration/segment、`Content-Type` 正確、index.json 的 `url` 指向 m3u8 且 `mp4Url` 保留原檔。
2. **短片（≤20min）**：確認完全沒有 `hls/` 前綴產物，index.json 與舊版一致（`url` 仍是 mp4、無 `mp4Url`）。
3. **降級**：故意讓 `FFMPEG_PATH` 指向不存在執行檔 → sync 仍成功、mp4 存在、`url` 仍是 mp4、僅 warning。
4. **ASR 不受影響**：長片跑 `indexVideoToS3`，確認 DashScope 拿到的是 `mp4Url` 而非 m3u8。
5. **播放器**：本機 `yarn serve`（web/）+ PWA demo，確認 m3u8 能播、seek 正常、畫質切換、字幕/章節不受影響。
6. **SW cache**：在 embed 端 DevTools 確認 ts 全部 cache-first 命中、m3u8 與 index.json network-first。
7. **CPU 上限**：`HLS_WORKER_LIMIT=1` 下同時觸發多支長片，確認 ffmpeg 始終只有一個行程、容器 CPU 不超過 `cpus` 上限。
8. **驗證順序**：`docker build` → `go test ./pkg/...` → `yarn build` → `docker compose -f docker-compose.e2e.yml up --build`。

### HLS e2e 隔離規則（獨立 testcase）

HLS e2e 會真實寫入 S3，因此與一般測試完全分離，規則如下：

| 項目 | 規則 |
|---|---|
| 執行門檻 | 只認 `HLS_E2E=1`（未設 → `t.Skip`），避免日常 `go test ./pkg/...` 意外上傳 32MB |
| 檔案 | 獨立 `pkg/hls_e2e_test.go`（+ 測試專用 S3 helper），不混入 `pkg/hls_test.go` 的離線測試 |
| S3 前綴 | 每次執行 `hls-e2e-<UnixNano>`，**嵌套在 `HLS_E2E_PREFIX_ROOT`（預設 `S3_PREFIX`）之下** → `<root>/hls-e2e-<ts>/`。測試直接建 `S3Config`，不從 `LoadS3ConfigWithEnv` 取 bucket root，故不會碰到 root 層其他 key |
| 安全閥 | 刪除前硬斷言：`path.Base(prefix)` 以 `hls-e2e-` 開頭、不含 `/`、且 prefix 至少兩層；list/delete 一律用 `prefix + "/"`，確保兄弟目錄（如 `hls-e2e-1234x/`）不可能被匹配。違反即 `t.Fatal` |
| CloudFront | 測試 `S3Config` 的 `CloudFrontDomain` 一律為空 → 不鏡像、不 invalidation，避免影響正式 distribution |
| 素材 | `tests/example.m4v`（缺失則 skip）；**整個 run 只上傳一次**，其餘 fixture 用 `CopyObject` 複製 |
| Teardown | `t.Cleanup` 以 prefix 列出 → 分批刪除（≤1000/批）→ 重新列出直到為空（上限 30s），失敗要 `t.Fatal` 而非靜默 |
| 臨時檔 | DB / remux 產物全部在 `t.TempDir()`，隨測試回收 |
| 覆蓋 | 長片 patch、重跑 idempotent、短片 skip、ffmpeg 缺失降級、HTTP 非同步任務 |

---

## Review Log

| Date | Reviewer | Findings | Action Taken |
|------|----------|----------|--------------|
| 2026-11-26 | code-reviewer | Phase 0 Go 改動：0 blocker / 0 major。Minor：AGENTS.md 環境變數清單缺 `LOG_FORMAT`/`LOG_SOURCE`（L160, L143）；`-c N` 誤述為通用 flag（實際只配 `-diff`）；`omitzero` 行描述不精確；`tests/testing.go` 重複實作舊 logger；README logging 文件過時 | 已派 agent 修正四份文件 + 統一 `tests/testing.go` 解析 + 補 `pkg/log.go` 註解 |
| 2026-11-26 | code-reviewer | 驗證通過：`go mod tidy -diff` 空 diff、依賴版本零變動、`go build`/`go vet`/`go test -c` 全綠、`LOG_*` 行為與預設相容、`slog.SetDefault` 無重複 handler | 無需行動 |
| 2026-11-26 | code-reviewer | 備註：`errors.New(errMsg)` 對含 `%` 的錯誤字串會保留原文（舊 `fmt.Errorf` 會產生 `%!s(MISSING)`），屬行為改善 | 建議寫入 commit message |
| 2026-11-27 | code-reviewer | Dockerfile review：**BLOCKER** `/app` 為 root:root，預設 CMD 寫 `temp.json` 失敗導致 container exit 1（移除舊 `chown -R` 的 regression）；MAJOR builder 重複安裝 git/ca-certificates（base 已內建）；805MB 體積；MINOR uid 未固定、base image 未 pin digest、e2e image 無 ffmpeg | 新增 Task 0f：修 B1 + 移除冗餘 apt + 固定 uid 999 + ffmpeg 改「binary + ldd 閉包」分層 |
| 2026-11-27 | code-reviewer | 量測確認：`ldd` 閉包僅 53MB / 213 libs，801MB 主要來自 libLLVM-15(112MB)、mesa dri、libicudata、libz3、libmfx、libx265 等 `-c copy` 用不到的依賴 | 採納為瘦身依據 |
| 2026-11-27 | code-reviewer | 最終 Dockerfile review：**BLOCKER** image ENV `DASHSCOPE_ASR_MODEL="qwen3-asr-flash"` 與程式碼 filetrans 路徑矛盾（會令 AI 索引必失敗）；MAJOR shell-form CMD 令 SIGTERM 無法轉發、依賴層無 cache、curl 無 retry；MINOR ARG 位置、ENV 重複 `S3_SECRET`、缺 LGPL 授權檔、`.dockerignore` 漏 `config.json` | 全部排入修正；M3（HEVC/mp3）維持「非 h264+aac 一律跳過」並寫入 Task 4 acceptance |
| 2026-11-27 | code-reviewer | 確認 static ffmpeg 為 LGPL 2.1+（無 GPL 組件）、`ldd` 完全靜態、`--disable-network` 唔影響本地 remux | 無需行動 |
| 2026-11-27 | code-reviewer | e2e image (`golang:1.26.4-bookworm`) 不含 ffmpeg；Phase 1 的 HLS e2e 會 `exec: ffmpeg: not found` | 列為 Phase 1 前置，未開工 |
| 2026-11-27 | main agent（複驗） | 最終 image `phase0-final`：ffmpeg 8.1.3 static（`ldd` not dynamic）、`ffprobe index.m3u8` duration=1334.733333、ASR model/LISTEN/LOG_* ENV 正確、LGPL 檔存在、壓縮 42.96MB；`.dockerignore` 已排除 `config.json`/`tests`/compose | Phase 0 完成 |
| 2026-11-27 | main agent（Phase 1 設計） | 讀碼後發現 5 個計畫缺口：(1) API 表寫 POST 但 Affected Files 寫 PATCH；(2) 缺 `hlsVersion` 導致「已 patch」判斷只能靠 `mp4Url`，無法處理來源更新；(3) `IStorage` 無 `CopyObject`，CF 鏡像若重傳會令 PUT 數 ×2；(4) move/patch 併發無互斥機制；(5) e2e image 無 ffmpeg 的解法未定 | 使用者定案：全 rendition / CopyObject / Dockerfile e2e stage / busy 就 409。已補「Phase 1 詳細設計」1.1~1.14 + 任務 1b/4b/7b |
| 2026-11-27 | code-reviewer | 整體 Phase 1 review：**0 blocker**、3 MAJOR、16 MINOR。MAJOR：(1) `hashId` 未驗證，可經 `../` 走出 temp 並污染 S3 key；(2) rendition 永不回 `failed`，與 swagger/文件矛盾；(3) 缺 hls↔hls 互斥且檢查與插入非原子。MINOR 含：move task 終態丟 `Kind`/`Hashes`、同高度共用 temp 目錄、CF 鏡像完全不被引用（白做 ~1,300 CopyObject）、`SEGMENT_TIME=-5` clamp 成 1s、DashScope 取最小檔失敗即 abort、下載無截斷檢查 | 全部派工修正：`normalizeHLSHashes` + `reserveTask` 原子預留 + `renditionStatusFor` 語義表 + `{i}-{height}` temp + 移除 CF 鏡像與 `IStorage.CopyObject` + conf clamp + DashScope 取首個可用 asset + 共用 http client/CL 檢查。計畫 1.5/1.6/1.9 同步改寫 |
| 2026-11-27 | main agent（e2e 實測） | HLS e2e 5/5 子測試 PASS（223 段、EXTINF 1334.733s、Content-Type 正確、index.json 欄位正確、重跑 idempotent、短片 byte-identical、ffmpeg 缺失降級、非同步任務 finished）；正式 `media/` key 數 4289→4289 未變。但 IAM 無 `s3:DeleteObject`，teardown 無法刪除，洩漏 457 個物件於 `wistia-backup/hls-e2e-1795751867964360580/` | 已加 preflight（上傳前試刪，被拒即 0 物件上傳）；殘留待使用者以有刪除權限的憑證清理；要再跑 e2e 需授予 `wistia-backup/hls-e2e-*` 的 `s3:DeleteObject` |

---

## Open Questions

> 1~5 已於 2026-11-27 定案，見「Phase 1 詳細設計」1.1；保留原文以便追溯。

1. **要切哪些 rendition？** → **定案：全部 `VideoFile`（排除 `OriginalFile`）**。畫質選單每個選項行為一致，代價是長片儲存約 ×1.9。
2. **segment 長度？** → **定案：6s**（`HLS_SEGMENT_TIME` 可調）。
3. **HLS 預設開關？** → **定案：`HLS_ENABLED=false`**，先單支 hash 手動驗證。
4. **短片未來是否也切？** → 架構上只需調 `HLS_DURATION_THRESHOLD`；Phase 1 不做。
5. **是否接受 codec 不合就跳過？** → **定案：是，永不 fallback 到轉碼。**

仍未定案（Phase 1 不阻塞）：

6. **舊 version 目錄清理**：重切後 `hls/{oldVersion}/` 會殘留。是否加 `?cleanup=true` 或獨立 task？
7. **批次上限**：`POST /hls` 一次丟 50 支長片會排很久（worker=1）。是否加 `HLS_BATCH_LIMIT`（預設 10）？
8. **`upload_concurrency` 預設 4 是否足夠**：一支 4 解析度長片約 900~1300 個 PUT/Copy，4 並行約 3~6 分鐘。可在 Task 10 量測後調整。
9. **播放器是否要顯示 HLS 標記**：目前 per-rendition 對播放器透明，可考慮在 UI 顯示「已最佳化」，屬播放器 repo 的另一個議題。
10. **e2e 的 IAM 刪除權限（阻塞）**：`wistia-s3-user` 無 `s3:DeleteObject`，teardown 無法清理；已洩漏的
    `wistia-backup/hls-e2e-1795751867964360580/`（457 物件）需以有權限的憑證刪除。要讓 e2e 可重複執行，
    需授予 `arn:aws:s3:::s3.test.mixmedia.com/wistia-backup/hls-e2e-*` 的 `s3:DeleteObject`。

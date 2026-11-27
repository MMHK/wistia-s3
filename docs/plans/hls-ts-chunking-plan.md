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

### 1. 前置修復（必須，否則 20 分鐘以上根本同步不進來）

`pkg/wistia.go:478-486` 的 `http.Client{Timeout: 60 * time.Second}` 是**整體** deadline，含讀 body 的時間；長片在 60 秒內下不完就 `context deadline exceeded`，而且只 `Log.Error` + `return`，asset 被靜默跳過。

改法：下載先落地到 `conf.TempDir/{hashId}/{height}.mp4`，client 不設總時長（或設 30 分鐘對齊 `storage_s3.go:105`），用 `io.Copy` + 進度 log；上傳改用既有 `storage.Upload(localPath)`（multipart），完事刪檔。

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

## Affected Files / Routes / S3 Paths

### 本 repo（wistia-s3）

| File | Change |
|---|---|
| `pkg/hls.go` | **新檔** — ffprobe 體檢、ffmpeg 執行、片段/playlist 上傳、version 指紋 |
| `pkg/handler_hls.go` | **新檔** — `PATCH` 端點 handler（單片/批次）、task 建立、patch 流程 |
| `pkg/http.go` | 註冊 `POST /hls/{hash}`、`POST /hls`；`hlsQueue` 初始化 |
| `pkg/wistia.go` | `WistiaRespVideoAsset` 加 `Mp4Url`；CloudFront 鏡像時一併改寫 `Mp4Url`（**不動 `MoveToS3`**） |
| `pkg/handler_index.go` | DashScope 取源改為 `Mp4Url`（空則退回 `Url`） |
| `pkg/conf.go` | 新增 `HLSConf`（enabled / threshold / segment time / worker limit / ffmpeg path） |
| `pkg/storage_s3.go` | 若需要，加 `PutBytes`/content-type 專用 helper（現有 `PutStream` 可重用） |
| `Dockerfile` | builder → `golang:1.26.4-bookworm`；runtime → `debian:bookworm-slim` + apt ffmpeg |
| `go.mod` / `vendor/` | `go 1.21` → `go 1.26`（+ `toolchain go1.26.4`），修 vendoring 不一致後重跑 `go mod vendor` |
| `docker-compose.e2e.yml` | `golang:1.21` → `golang:1.26.4-bookworm` |
| `AGENTS.md` | 所有 `golang:1.21` 指令、「Go 1.21 pinned」與 go fix 版本規則全部改為 1.26 |
| `pkg/log.go` | 已是 slog；可選加 `LOG_FORMAT` / `slog.SetDefault` |
| `.env.example` | `HLS_ENABLED`、`HLS_DURATION_THRESHOLD`、`HLS_SEGMENT_TIME`、`HLS_WORKER_LIMIT`、`FFMPEG_PATH` |
| `docs/video-hls.md` | **新檔** — URL 契約與 SW 快取指引（給 PWA 端） |
| `webroot/swagger/*` | 補 `/hls/{hash}` 與 `/hls` 的 spec |
| `pkg/hls_test.go` | **新檔** — 整合測試（需 `.env`） |

### 播放器 repo（`F:\TestProject\javascript\wistia-s3-player`）

**不需要改動**。per-rendition 替換後，播放器拿到的仍是「多個 source + label=height」，
只是 `src` 變成 variant m3u8、`type` 變成 `application/vnd.apple.mpegurl`，video.js 8 內建 VHS 直接支援。
（`web/package.json` 目前 1.2.3 與本機 repo 1.3.0 的版本落差是另一個獨立問題，不在本計畫範圍。）

### S3 路徑

- 新增 `media/{hashId}/hls/{version}/{height}/...`、`cloudfront/media/{hashId}/hls/{version}/{height}/...`
- 既有 `media/{hashId}/{height}.mp4`、`cover.*`、`original.*`、`index.json`、`index-ai.json`、`subtitles.vtt` **不變**

### API

- 新增 `POST /hls/{hash}`、`POST /hls`（task 模式）；`GET /tasks/{id}` 不變。
- `GET /media` 與 `/media?hash=` 回傳的 JSON 中，已 patch 的資產 `url` 會指向 m3u8、多一個 `mp4Url`（additive）。
- `MoveToS3`、`/move`、`/sync/wistia` 完全不受影響。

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
| 1 | `WistiaRespVideoAsset` 加 `Mp4Url`；CloudFront 鏡像同步改寫 `Mp4Url` | ⬜ Pending | — | 不動 `MoveToS3` |
| 2 | `handler_index.go` 取源優先 `Mp4Url` | ⬜ Pending | — | DashScope 不能吃 m3u8 |
| 3 | `pkg/conf.go` + `.env.example` 加 HLS 設定（含 CPU/併發限制） | ⬜ Pending | — | 預設 disabled |
| 4 | 新增 `pkg/hls.go`：ffprobe 體檢 + ffmpeg `-c copy` remux + 片段/playlist 上傳 | ⬜ Pending | — | 依賴已 static 化的 ffmpeg 8.1.3；**必須 fail-closed**：codec 非 h264+aac 或 ffprobe 失敗 → 跳過、不改 `url`、不寫 `mp4Url` |
| 5 | 新增 `pkg/handler_hls.go` + `pkg/http.go` 註冊 `POST /hls/{hash}`、`POST /hls` | ⬜ Pending | — | 獨立 patch flow，task 模式 |
| 6 | patch 流程：讀 DB/S3 metadata、duration 門檻、已 patch 判斷、URL 替換、index.json 回寫、CF invalidation | ⬜ Pending | — | 原子性以影片為單位 |
| 7 | compose `cpus` / `memory` 上限 | ⬜ Pending | — | 搭配 `HLS_WORKER_LIMIT` |
| 8 | Swagger spec 補 `/hls` 端點 | ⬜ Pending | — | 與 `swagger-update.md` 慣例一致 |
| 9 | 寫 `docs/video-hls.md`（URL 契約 + SW 快取策略） | ⬜ Pending | — | 交付給 PWA 端 |
| 10 | 整合測試：patch 成功、短片 skip、重跑 idempotent、ffmpeg 失敗不動 index.json、CPU 上限 | ⬜ Pending | — | 需真實 S3 |
| 11 | 播放器改動 | ⏭️ Skipped | — | per-rendition 替換不需要改播放器 |
| 12 | 修 `MoveToS3` 60s timeout（獨立議題） | ⬜ Pending | — | 見 Open Questions #1 |

### Status Legend
- ⬜ Pending — not started
- 🔄 In Progress — sub agent working on it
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

---

## Open Questions

1. **要切哪些 rendition？** 全部 VideoFile（除 Original，等於長片儲存 +100%）；或只切 224/360/540/720 中的某幾個（省成本，但畫質選項變少）。
2. **segment 長度？** 6s（預設，SW 粒度細、request 多）vs 10s（request 少、單段大）。PWA 快取目標下建議 6s。
3. **HLS 預設開關？** 初次上線建議 `HLS_ENABLED=false`，先針對單一 hash 手動驗證再全量。
4. **短片未來是否也切？** 若 PWA 離線是主要賣點，之後可能想全面 HLS；架構上保留開關即可。
5. **是否接受 codec 不合就跳過？** 目前設計是「非 h264+aac 一律不切、不重編碼」。若業務上必須覆蓋這類影片，才需要另外規劃轉碼佇列（成本完全不同）。

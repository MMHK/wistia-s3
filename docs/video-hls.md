# 長視頻 HLS 切片（video-hls.md）

**對象**：PWA / embed 播放器團隊（`wistia-s3-player`）、維運 ・ **狀態**：Phase 1 設計定案（實作進行中）
**相關文件**：[plans/hls-ts-chunking-plan.md](./plans/hls-ts-chunking-plan.md)（1.1~1.14 為實作契約）

---

## 1. 概觀

長視頻 HLS patch flow 針對**已經在 S3 / BoltDB 的影片**，用 `ffmpeg` 額外產出一份 HLS（`index.m3u8` + 一連串 `seg_*.ts`）放在旁邊，**原本的 mp4 完全不動**。

| 項目 | 內容 |
|---|---|
| 觸發 | **明確呼叫 API**（`POST /hls/{hash}` 或 `POST /hls`），不會被 `/move` 自動觸發 |
| 資格 | `video.Duration > HLS_DURATION_THRESHOLD`（預設 `1200` 秒）；短片預設跳過，可用 `?forceRefresh=true` 強制 |
| 處理方式 | `ffmpeg -c copy` **remux**（MP4 → MPEG-TS），**永不轉碼** |
| 產物 | 每個 rendition 一份 `index.m3u8` + 該 rendition 的 ts；**沒有 master playlist** |
| 失敗策略 | 單一 rendition 失敗只保留該 rendition 的 mp4，其餘照常 patch；**全部** rendition 都失敗時才完全不寫 index.json（byte-identical），見第 3 節 |
| 開關 | `HLS_ENABLED=false`（出貨預設關閉） |

`/move`、`/sync/wistia` 的行為零改動，只在同一 hash 有 running task 時多一個 409 互斥檢查。

---

## 2. URL 契約

### 2.1 S3 佈局

| 用途 | Key | Content-Type |
|---|---|---|
| variant playlist | `media/{hashId}/hls/{version}/{height}/index.m3u8` | `application/vnd.apple.mpegurl` |
| segment | `media/{hashId}/hls/{version}/{height}/seg_%05d.ts` | `video/mp2t` |
| CloudFront 版 index.json | `cloudfront/media/{hashId}/index.json`（既有路徑，非 hls 專用） | `application/json` |
| 原始 mp4 | `media/{hashId}/{height}.mp4`（**不變**） | `video/mp4` 等原值 |
| 原始上傳檔 | `media/{hashId}/original.{ext}`（**不切**） | 原值 |

- 實際檔名從 `seg_00000.ts` 起算（`printf` 的 `%05d` 從 0 開始），數量 ≈ `ceil(duration / 6)`；所有新物件皆 `PublicRead: true`。
- 只有 `cloudfront/media/{hashId}/index.json` 會寫兩次（設定 `S3_CLOUDFRONT_DOMAIN` 時才寫 CF 版）；`hls/` 下的 ts / m3u8 **只存在** `media/...` 之下，透過 CloudFront 由同一個 origin 直接供應（`https://<cfdomain>/{prefix}/media/{hashId}/hls/{version}/{height}/...` 就是這些 S3 物件），與 mp4 一直以來的做法完全相同，因此沒有 `cloudfront/media/.../hls/` 鏡像。

### 2.2 `{version}` 的定義

`{version}` 是 **SHA-1 前 8 碼十六進位**，輸入為：

```
sha1( HLS_GENERATOR_VERSION | fileSize | duration(%.3f) | height | mp4Url )[:8]
```

例：`ab12cd34`

| 性質 | 說明 |
|---|---|
| 不可變 | 同一來源 + 同一版產生器 → 同一 version → 重跑覆蓋同一批 key（idempotent） |
| 會變 | 來源檔內容/大小改變、或 ffmpeg 參數改變（bump `HLS_GENERATOR_VERSION`，目前 `ffmpeg8.1.3-hls1`）→ version 改變 |
| 對 SW 的意義 | segment URL 一旦產生就**永遠不會被覆寫**，可以 cache-first 永久快取；version 換了自然 miss |

播放器只需要讀 `index.json` 的 `url`，**不需要自己組 `{version}`**。

---

## 3. index.json 的變化

patch 成功後，該 asset 就地改寫（additive；`type` 不變）。

**Before**

```json
{
  "type": "HdMp4VideoFile",
  "url": "https://demo.static.mixmedia.com/wistia-backup/media/yohn02neog/720.m4v",
  "fileSize": 102595003,
  "contentType": "video/mp4",
  "width": 1280,
  "height": 720
}
```

**After**

```json
{
  "type": "HdMp4VideoFile",
  "url": "https://demo.static.mixmedia.com/wistia-backup/media/yohn02neog/hls/ab12cd34/720/index.m3u8",
  "mp4Url": "https://demo.static.mixmedia.com/wistia-backup/media/yohn02neog/720.m4v",
  "hlsVersion": "ab12cd34",
  "fileSize": 102595003,
  "contentType": "application/vnd.apple.mpegurl",
  "width": 1280,
  "height": 720
}
```

| 欄位 | 處理 |
|---|---|
| `url` | 改成 `.../hls/{version}/{height}/index.m3u8` |
| `contentType` | 改成 `application/vnd.apple.mpegurl` |
| `mp4Url` | **新增**，保留原 mp4 URL（ASR / 降級用） |
| `hlsVersion` | **新增**，產生時的版本指紋（排查 + idempotency） |
| `type` | **永不改變**（`Mp4VideoFile` / `MdMp4VideoFile` / `HdMp4VideoFile` / `IphoneVideoFile`） |
| `fileSize` / `width` / `height` | **不變**（`fileSize` 仍是來源 mp4 大小） |
| `OriginalFile` | **永不切**，`url` 保持 `original.{ext}` |

未成功時（該 rendition 沒過 gate 或執行失敗）：

- `url` 保持 mp4、**不寫** `mp4Url` / `hlsVersion`、`contentType` 不變。
- `patched` 為 0 時 index.json **完全不寫**（byte-identical）：全部 rendition 都是 `skipped` → 影片層 `skipped`；至少一個 `failed` → 影片層 `failed`（見 §8.3）。

---

## 4. 播放器行為

**結論：`wistia-s3-player` 不需要改動，也不必發新版本。**

| 事實 | 影響 |
|---|---|
| video.js 8 內建 VHS | 給 `application/vnd.apple.mpegurl` 的 source 就能播，無需 `videojs-contrib-hls` |
| per-rendition 就地替換 | 播放器拿到的仍是「多個 source + `label=height`」，只是 `src` 變成 m3u8 |
| `label` 仍是 `height` | `@silvermine/videojs-quality-selector` 的畫質選單照常運作（預設挑 `640 < label < 1080` 的邏輯不受影響） |
| `type` 未變 | `AssetList.GetVideoFiles()` 與所有 `type` 過濾器不需調整 |

`Content-Type` 對照：

| 資源 | MIME |
|---|---|
| `.m3u8` | `application/vnd.apple.mpegurl` |
| `.ts` | `video/mp2t` |
| `.mp4` / `.m4v`（降級） | 原 `contentType`（`video/mp4` 等） |

注意事項：

- `contentType` 必須正確，否則 VHS 會拒絕（m3u8 被當 mp4 解會直接失敗）；播放器**不要**把 `url` 與 `mp4Url` 混用，`mp4Url` 只在需要原始檔（下載、除錯、降級）時使用。
- 字幕 / 章節 / `index-ai.json` 的路徑不受影響，仍在 `media/{hashId}/` 下。

---

## 5. Service Worker 快取策略

### 5.1 策略表

| 資源 | 策略 | TTL / 上限 | 理由 |
|---|---|---|---|
| `index.json`（`.../{hashId}/index.json`） | network-first，失敗回快取（或 stale-while-revalidate，短 TTL） | 不快取超過 5 分鐘 | 內容會被 patch 改寫，`url` 可能從 mp4 換成 m3u8 |
| `index.m3u8` | network-first / stale-while-revalidate | TTL 短（≤ 5 分鐘），不快取超過 1 份/rendition | URL 隨 `{version}` 改變，不必長期保存；同 version 時內容不變 |
| `seg_*.ts` | **cache-first，immutable** | 依位元組上限 LRU 淘汰（建議 300~500MB） | URL 一旦產生就永不改寫，可永久命中 |
| Range 請求（任何資源） | pass-through，不快取 | — | VHS 取 segment 是完整 GET；瀏覽器若送 Range 直接放行 |
| 4xx / 5xx | 不快取 | — | 避免把暫時性錯誤固化 |

建議只快取**當前選中 rendition** 的 ts（20 分鐘 720p 單一 rendition 已 300~400MB）。

### 5.2 Segment cache-first 範例

```js
const SEG_CACHE = 'hls-seg-v1';
const SEG_MAX_BYTES = 400 * 1024 * 1024; // 400MB LRU 上限
const IS_SEGMENT = /\/hls\/[0-9a-f]{8}\/\d+\/seg_\d{5}\.ts$/;

self.addEventListener('fetch', (event) => {
  if (!IS_SEGMENT.test(new URL(event.request.url).pathname)) return;
  if (event.request.headers.has('range')) return; // Range 原樣放行，不進快取

  event.respondWith((async () => {
    const cache = await caches.open(SEG_CACHE);
    const hit = await cache.match(event.request);
    if (hit) return hit;
    const resp = await fetch(event.request);
    if (resp.ok) {
      await cache.put(event.request, resp.clone());
      await evictLRU(cache, SEG_MAX_BYTES);
    }
    return resp;
  })());
});
```

### 5.3 LRU 淘汰提示

Cache Storage 沒有內建 LRU 與大小查詢，需自行維護索引（例如存在 IndexedDB）：

```js
// meta: { url, size, lastAccess }（IndexedDB）
async function evictLRU(cache, maxBytes) {
  const meta = await loadMeta();              // 依 lastAccess 升序
  let total = meta.reduce((n, m) => n + m.size, 0);
  for (const m of meta) {
    if (total <= maxBytes) break;
    await cache.delete(m.url); total -= m.size; await dropMeta(m.url);
  }
}
```

- `size` 可用 `Content-Length` 或 `(await resp.clone().blob()).size` 取得。
- 命中時更新 `lastAccess`；淘汰時先刪 ts，不要刪 `index.m3u8`（重建成本高）。
- 若採 `Cache.addAll` 預抓，注意會放大流量與 PUT 讀取成本，非必要不要預抓整片。

### 5.4 其他注意

- VHS 取 ts 使用**完整 GET**（非 Range），SW 不需實作 206 partial；若請求帶 `Range`（Safari 某些路徑會），直接 pass-through，**不要** `cache.put`。
- **不要快取** 4xx / 5xx 回應，也不要快取 `opaqueredirect`。

---

## 6. CORS / 部署要求

| 項目 | 要求 |
|---|---|
| Bucket CORS | 必須允許 `GET`、`HEAD`，且 `AllowedHeaders` 含 `Range`（`ExposeHeaders` 建議含 `Content-Length`、`Content-Range`、`Accept-Ranges`） |
| `Content-Type` | m3u8 必須**恰好**是 `application/vnd.apple.mpegurl`；ts 必須是 `video/mp2t` |
| CloudFront invalidation | `/{prefix}/cloudfront/media/{hashId}/*`（只需讓 CF 版 `index.json` 失效；hls 物件不鏡像，不需 invalidation） |
| 容器 ffmpeg | `ffmpeg` / `ffprobe` 必須在 `PATH`（`FFMPEG_PATH` / `FFPROBE_PATH` 可覆寫為絕對路徑）；出貨 image 已內建 minimal static build（8.1.3） |
| 暫存磁碟 | ≥ 2 × 最大 rendition 大小（20 分鐘 1080p 量級約 1GB，建議留 ≥ 5GB 餘裕） |
| 併發 | `HLS_WORKER_LIMIT=1`（預設），全機同時只有一個 ffmpeg |
| 上傳併發 | `HLS_UPLOAD_CONCURRENCY=4`（單片影片的 ts 上傳並行度） |

- 上傳**不使用** `mime.TypeByExtension`：`.m3u8` 在某些 runtime 會解析成 `application/octet-stream`，VHS 會拒絕，因此一律明確指定 Content-Type。HLS 物件**不做** CloudFront 鏡像（CF origin 就是整個 bucket，直接命中 `media/...`），只有 `cloudfront/media/{hashId}/index.json` 另外寫一份。

---

## 7. 容量與成本

| 指標 | 數值 |
|---|---|
| ts 相對 mp4 體積 | **+16%~22%**（188-byte TS packet、PAT/PMT、PES header、ADTS header 等容器開銷，非重新壓縮） |
| 20 分鐘 720p 單一 rendition | 約 **300~400 MB** |
| 22 分鐘素材實測（400x224） | 1334.73s → **223 個 ts**、37.58 MB、remux 約 5.1 秒 |
| PUT 數 | 約 **1 PUT / segment**；4 rendition 的 22 分鐘片約 **900~1300 PUTs** |
| CloudFront | **0 次額外請求**：ts / m3u8 不鏡像，只快取同一個 `media/...` 物件；每片僅多 1 次 `cloudfront/media/{hashId}/index.json` 寫入 |
| 長片總儲存 | 約 **×1.9**（mp4 + HLS 並存） |

長片多一份儲存是刻意取捨：只切 > 20 分鐘的片以控制成本。

---

## 8. API

| Method | Path | Body | 說明 |
|---|---|---|---|
| POST | `/hls/{hash}` | 無 | 單片 patch |
| POST | `/hls` | `{"media":["hash1","hash2"]}` | 批次 patch |
| GET | `/tasks/{id}` | — | 沿用既有輪詢（無新增端點） |

Query：`?forceRefresh=true` — 忽略 `hlsVersion` 比對，強制重切（也適用於低於門檻的短片）。

### 8.1 範例

```bash
# 單片
curl -X POST "http://localhost:3031/hls/yohn02neog"
# 單片，強制重切
curl -X POST "http://localhost:3031/hls/yohn02neog?forceRefresh=true"
# 批次
curl -X POST "http://localhost:3031/hls" \
  -H "Content-Type: application/json" \
  -d '{"media":["yohn02neog","abc123def"]}'
# 輪詢 task
curl "http://localhost:3031/tasks/1764200000000000000"
```

### 8.2 回應

建立成功（HTTP 200，`APIResponse` 包裹）：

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

Task 終態（`GET /tasks/{id}`，節錄）：

```json
{
  "status": true,
  "data": {
    "id": "1764200000000000000",
    "kind": "hls",
    "status": "finished",
    "hashes": ["yohn02neog"],
    "result": [{
      "hash": "yohn02neog", "status": "patched", "duration": 1334.73,
      "patched": 1, "skipped": 1,
      "renditions": [
        { "height": 720, "status": "patched", "version": "ab12cd34",
          "segments": 223, "bytes": 39412930, "elapsedMs": 1902,
          "url": "https://.../hls/ab12cd34/720/index.m3u8", "mp4Url": "https://.../720.mp4" },
        { "height": 224, "status": "skipped", "reason": "source_not_h264_aac" }
      ]
    }]
  }
}
```

### 8.3 rendition / 影片狀態語義

`status` 只有三個值，語義固定（實作見 `pkg/handler_hls.go` 的 `renditionStatusFor`）：

| status | 含義 | 對應 `reason` |
|---|---|---|
| `patched` | 成功：ts + playlist 已上傳，該 asset 已就地改寫 | （空） |
| `skipped` | **政策決定**，不是錯誤；來源維持 mp4 | `duration_below_threshold`、`already_patched`、`source_is_playlist`、`source_not_h264_aac`、`no_video_files`、`no_video_stream` |
| `failed` | **嘗試過但失敗**（下載 / ffprobe / remux / 上傳 / 取 metadata） | `ffprobe_failed`、`download_failed`、`remux_failed`、`upload_failed`、`metadata_unavailable`、`source_missing` |

影片層不變式：

- 影片層 `failed` 且 `renditions` 非空時，**必定至少有一個** `failed` rendition；若在 rendition 迴圈前就失敗（`metadata_unavailable`、panic），`renditions` 為空。
- 全部 rendition 都是 `skipped` 的影片，影片層才是 `skipped`（`patched` 計數為 0，index.json 不寫）。
- 影片層 `patched` = 至少一個 rendition 成功。

### 8.4 同步錯誤（非 task）

| 情況 | Status | Body |
|---|---|---|
| `HLS_ENABLED=false`（或 `config.HLS` 為 nil） | 400 | `{"status":false,"error":"hls is disabled (set HLS_ENABLED=true)"}` |
| body 解析失敗 / `media` 為空 | 400 | `{"status":false,"error":"..."}` |
| hash 不合法（不符 `^[A-Za-z0-9_-]{1,64}$`） | 400 | `{"status":false,"error":"invalid hash: <value>"}` |
| 任一 hash 有 running 的 **move** task | 409 | `{"status":false,"error":"hash is being moved"}` |
| `/move` 時任一 hash 有 running 的 **hls** task | 409 | `{"status":false,"error":"hash is being patched"}` |

- hash 校驗在建立 task 之前：hash 會拼進 `TempDir` 路徑與 S3 key，因此 `../` 或含 `/` 的值一律 400；重複的 hash 會靜默去重（保留原順序）。
- 409 只針對 `running` / `init` 狀態；`finished` / `error` 自動釋放（task map 無 TTL）。具體 hash 只寫進結構化 log（`"hash", hashId`），body 維持既有 `APIStandardError` 契約。
- Task 整體：全部影片失敗 → `TASK_STATUS_ERROR`；部分成功 → `finished` + 逐項狀態。

---

## 9. 故障排查

### 9.1 reason 字串

| reason | status | 成因 | 處置 |
|---|---|---|---|
| `ffprobe_failed` | `failed` | ffprobe 執行失敗 / 非 0 exit / 60s timeout / JSON 解析失敗 | 檢查 `FFPROBE_PATH` 與檔案是否完整下載；重跑 patch |
| `no_video_stream` | `skipped` | 檔案沒有任何 video stream（音檔或壞檔） | 確認來源 asset 是否正確；必要時重跑 `/move` |
| `source_not_h264_aac` | `skipped` | video codec ≠ h264，或任何 audio codec ≠ aac（HEVC / mp3 / MPEG-4 Part 2 等） | **設計上跳過，不轉碼**；接受 mp4 降級，或另行轉檔後重上傳 |
| `source_is_playlist` | `skipped` | 來源 mp4 欄位實際指向 `.m3u8`（拿 playlist 當輸入） | 檢查 index.json 的 `url` / `mp4Url` 是否被錯改；修資料後重跑 |
| `source_missing` | `failed` | `mp4Url` 與 `url` 皆為空，或 S3 上的來源檔不存在 | 先執行 `/move`（patch flow 不負責搬運） |
| `duration_below_threshold` | `skipped` | 影片長度 ≤ `HLS_DURATION_THRESHOLD`（預設 1200s） | 正常跳過；確實要切就加 `?forceRefresh=true` |
| `already_patched` | `skipped` | `hlsVersion` 與本次計算結果相同（已切過且來源未變） | 正常 idempotent 行為；要重切加 `?forceRefresh=true` |
| `download_failed` | `failed` | 從 S3 下載來源 mp4 失敗（網路 / 404 / 中斷） | 檢查 S3 權限與物件是否存在；查看 log 的 bytes 進度 |
| `remux_failed` | `failed` | ffmpeg 非 0 exit、30 分鐘 timeout、缺 `#EXT-X-ENDLIST` / 無 `seg_*.ts`，或取不到 worker slot | 看 log 尾端 8KB stderr；多為來源時間戳或 GOP 異常，必要時改用其他來源檔 |
| `upload_failed` | `failed` | ts / playlist / index.json 的 PUT 失敗（權限、`S3_PREFIX` 錯），或 storage 未設定 | 檢查 IAM（`s3:PutObject` / `s3:PutObjectAcl`）、bucket、prefix；重跑 patch |
| `metadata_unavailable` | `failed` | BoltDB 無此 hash，且 S3 的 `media/{hash}/index.json` 抓不到或解析失敗（亦作為 panic 的 fallback reason） | 先 `/move/{hash}` 或 `POST /refresh/media` 重建 DB 後再 patch |
| `no_video_files` | `skipped` | `GetVideoFiles()` 為空（只有 `OriginalFile` 或 type 皆不含 `VideoFile`） | 檢查 index.json 的 asset `type`；`OriginalFile` 依設計不切 |

- 上表為固定字串，供測試 assert 與前端顯示。`skipped` 不會讓 Task 失敗；只有「全部 rendition 失敗」才是 `failed`（語義見 §8.3）。

### 9.2 常見現象

| 現象 | 可能原因 |
|---|---|
| 回 409 `hash is being moved` / `hash is being patched` | 同一 hash 的 `/move` 或 `/hls` task 仍在 running，等它結束再呼叫 |
| Task 顯示 `patched` 但播放 404 | S3 物件被清掉但 index.json 仍指向 m3u8；用 `?forceRefresh=true` 重切 |
| 播放器黑屏 / VHS 報錯，或舊 m3u8 快取不失效 | `Content-Type` 不是 `application/vnd.apple.mpegurl`、CORS 未允許 `Range`，或來源變更後 `{version}` 未改變（檢查 `HLS_GENERATOR_VERSION` 與 `fileSize`） |

---

## 10. 已知限制

1. **沒有 master playlist / 真 ABR**：每個 rendition 一份獨立 variant m3u8，跨解析度自動調畫質留待 Phase 2。
2. **不轉碼**：來源非 h264 + aac（HEVC、mp3、MPEG-4 Part 2 等）一律跳過，該 rendition 保持 mp4。
3. **舊 `{version}` 目錄不會刪除**：重切後 `hls/{oldVersion}/` 會殘留；清理機制（`?cleanup=true` 或獨立 task）**（未定案）**。
4. **`mp4Url` 是降級路徑**：HLS 失敗、播放器不支援或需要原始檔時一律退回 `mp4Url`；它永遠存在於已 patch 的 asset。
5. **patch flow 只處理已在 S3/DB 的影片**：從未成功 `/move` 的長片仍受既有 60s 下載 timeout 限制。
6. **批次無上限**：`POST /hls` 一次丟大量長片會長時間排隊（worker=1）；是否加批次上限（預設 10）**（未定案）**。
7. **依賴 S3 public-read + CORS**：bucket 未開 `GET`/`HEAD`/`Range` 時，播放器端會直接失敗。

---

## 測試

HLS e2e 會真實寫入 S3，預設不跑，必須明確開啟（映像已含 static ffmpeg）：

```bash
docker run --rm -v "${PWD}:/app" -w /app --env-file .env -e HLS_E2E=1 \
  wistia-s3:e2e go test ./pkg/ -run TestE2E_HLS -count=1 -v -timeout 30m
```

- 每次執行建立唯一葉前綴 `<root>/hls-e2e-<UnixNano>/`，`root` 取 `HLS_E2E_PREFIX_ROOT`，未設則用 `S3_PREFIX`（兩者皆空則 `t.Skip`）。IAM 只授權 `S3_PREFIX` 之下，故**必須**嵌套（`HLS_E2E_PREFIX_ROOT` 要放在 `S3_PREFIX` 之內），測試不會猜測 root。
- **刪除權限（preflight）**：測試在上傳任何 fixture **之前**會先對 run 前綴做一次 delete 檢查（刪一個不存在的 key，無副作用）。沒有 `s3:DeleteObject` 時直接 `t.Fatal`，**0 個物件被上傳**；反之任何無法刪除的 run 都會把整個前綴留在 bucket 裡，所以請確保 IAM 對 run 前綴有刪除權。
- `CloudFrontDomain` / `CloudFrontDistID` 一律留空：測試不鏡像、不 invalidation。
- Teardown 由 `t.Cleanup` 執行：只列舉／刪除本次建立的葉前綴（`<prefix>/`，避免 `hls-e2e-1/` 誤中 `hls-e2e-10/`）→ 分批刪除（≤1000/批）→ 重新列出直到清空（上限 30s）。root 本身從不被列舉或刪除。
- 素材 `tests/example.m4v` 整個 run 只上傳一次（32MB），其餘 fixture 用 `CopyObject`；BoltDB 與 remux 產物都在 `t.TempDir()`。
- 缺少 `HLS_E2E=1`、`tests/example.m4v`、任何 `S3_*` 憑證或 prefix root 時自動 `t.Skip`。


# Wistia S3

[![Go Report Card](https://goreportcard.com/badge/github.com/MMHK/wistia-s3)](https://goreportcard.com/report/github.com/MMHK/wistia-s3)
[![Docker Pulls](https://img.shields.io/docker/pulls/mmhk/wistia-s3)](https://hub.docker.com/r/mmhk/wistia-s3)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)
[![GitHub issues](https://img.shields.io/github/issues/mmhk/wistia-s3)](https://github.com/mmhk/wistia-s3/issues)

## 一句話簡介

把 Wistia 上的影片與素材搬到自己的 Amazon S3，並產生可直接嵌入的播放頁面；之後的播放、索引與快取都不再依賴 Wistia。

## 背景與目的

Wistia 的影片嵌在自家網站時，播放體驗、載入速度、成本與可控制性都不理想。影片放在第三方平台上，也意味著無法自建 CDN、無法做離線快取，流量與計費方式都受制於人。

這個服務把 Wistia 的影片與素材（各解析度 mp4、封面、原始檔）搬到自己控制的 S3，並產生可直接嵌入的播放頁面。索引資料同時寫入 S3 的 `index.json` 與本機 BoltDB，之後可以完全脫離 Wistia 播放。

長片（超過 20 分鐘）另外支援切成 HLS/TS，讓 PWA 的 Service Worker 可以逐段快取。切片段只做 remux（`-c copy`），不重新編碼，所以幾乎不吃 CPU、畫質也無損。

## 主要功能

- 搬移 Wistia 影片到 S3，支援單支與批次。
- 產生播放頁與示範頁，可直接嵌入既有網站。
- 提供媒體清單 API，從 BoltDB 讀回已搬移的影片。
- AI 索引：轉錄、摘要與章節，使用 DashScope（Qwen）。
- 長片 HLS 切片，供 PWA 離線快取。
- Swagger UI 與管理介面，方便操作與除錯。
- 播放器 JS 打包（`wistia-s3.min.js`），供播放頁使用。

## 運作方式（簡化）

```
Wistia API
   → 下載各解析度 mp4 / 封面 / 原始檔
   → 上傳 Amazon S3
   → 寫入 index.json 與 BoltDB
   → 播放頁 / 播放器
```

長片可另外呼叫 `POST /hls/{hash}` 產生 HLS，不影響原本的 mp4。

## 快速開始

最短路徑是 Docker Compose。先在專案根目錄準備 `.env`：

```sh
S3_KEY=your-access-key
S3_SECRET=your-secret-key
S3_BUCKET=your-bucket
S3_REGION=ap-southeast-1
S3_PREFIX=wistia-backup
WISTIA_API_KEY=your-wistia-api-key
LISTEN=0.0.0.0:3031
DB_FILE_PATH=/app/data/wista-s3.db
```

接著啟動服務：

```sh
docker compose up -d wistia-s3
```

服務啟動後，打開 `http://localhost:3031/swagger/index.html` 即可看到 API 文件；管理介面在 `http://localhost:3031/ui`。完整的 compose 設定請參考專案內的 `docker-compose.yml`。

如果想從原始碼執行，需要 Go 1.26 以上：

```sh
go build -o wistia-s3
./wistia-s3
```

## 使用方式

| 方法 | 路徑 | 用途 |
|------|------|------|
| GET | `/media` | 列出已搬移的影片，可用 `?hash=` 查單支。 |
| POST | `/move/{hash}` | 搬移單支 Wistia 影片到 S3。 |
| POST | `/move` | 批次搬移，body 為 `{"media": ["hash1", "hash2"]}`。 |
| POST | `/hls/{hash}` | 為長片產生 HLS 切片。 |
| GET | `/tasks/{id}` | 查詢非同步任務的進度與結果。 |
| GET | `/index/{hash}` | 讀取影片的 AI 索引結果。 |
| POST | `/index/{hash}` | 建立 AI 索引（轉錄、摘要、章節）。 |
| POST | `/sync/wistia` | 從 Wistia 同步影片清單到本機資料庫。 |

完整規格見 Swagger UI `/swagger/index.html`。HLS 的 URL 契約與 PWA 快取策略見 `docs/video-hls.md`。

## 典型操作流程

1. 呼叫 `POST /sync/wistia`，把 Wistia 上的影片清單同步到本機資料庫。
2. 用 `GET /media` 確認要搬移的影片與 hash。
3. 呼叫 `POST /move/{hash}` 或 `POST /move` 批次搬移，並用 `GET /tasks/{id}` 追蹤進度。
4. 需要 AI 索引時呼叫 `POST /index/{hash}`；需要 HLS 時呼叫 `POST /hls/{hash}`。
5. 完成後以 `index.json` 內的 URL 或產生的播放頁嵌入網站。

## 取得 Wistia API 金鑰

1. 登入 Wistia 帳戶。
2. 點擊右上角頭像，選擇 **Account**。
3. 進入 **API** 頁籤。
4. 若沒有現成的金鑰，點擊 **Create New Token**。
5. 命名並選擇所需權限後產生金鑰，妥善保存。

API 金鑰屬於敏感資訊，請勿公開分享或提交到版本控制。

## 設定

以下是最常用的環境變數：

| 變數 | 說明 |
|------|------|
| `S3_KEY` | AWS S3 存取金鑰。 |
| `S3_SECRET` | AWS S3 秘密金鑰。 |
| `S3_BUCKET` | 儲存影片的 S3 bucket。 |
| `S3_REGION` | S3 bucket 所在的 region，例如 `ap-southeast-1`。 |
| `S3_PREFIX` | 物件鍵前綴，例如 `wistia-backup`。 |
| `WISTIA_API_KEY` | Wistia API 金鑰。 |
| `LISTEN` | 服務監聽位址，例如 `0.0.0.0:3031`。 |
| `DB_FILE_PATH` | BoltDB 檔案路徑。 |

其餘設定（CloudFront、日誌、DashScope、HLS 調校）見 `.env.example`。

## 部署注意事項

- S3 bucket 需要允許公開讀取，播放頁與播放器才能直接載入素材。
- 若透過 CloudFront 播放，請確認 bucket 的 CORS 允許 `GET`、`HEAD` 與 `Range`。
- HLS 預設關閉；啟用前請確認執行環境有 `ffmpeg` 與 `ffprobe`（正式映像已內建）。
- BoltDB 檔案需要持久化，容器部署時請把 `DB_FILE_PATH` 指向掛載的磁碟區。
- 播放器 JS（`wistia-s3.min.js`）需先上傳到 S3；`/move` 不會自動處理這一步。

## 前端

`web/` 使用 rspack 打包，執行 `yarn install && yarn build`，產物輸出到 `web/dist`，由 Go 服務當作模板使用。

## 相關專案

播放器是獨立的專案：[MMHK/wistia-s3-player](https://github.com/MMHK/wistia-s3-player)。

它負責前端的播放體驗（多畫質切換、字幕、長片 HLS 播放），讀取本服務產生的 `index.json` 與 `wistia-s3.min.js`。兩邊可以分開部署，也可以只用本服務產生的播放頁面，不引入該專案。

## 文件

| 文件 | 內容 |
|------|------|
| `docs/video-hls.md` | 長片 HLS 切片的 URL 契約與播放器、Service Worker 快取策略。 |
| `docs/video-indexing.md` | AI 索引流程與輸出格式。 |
| `docs/plans/` | 各項功能的設計與實作計畫。 |
| `.env.example` | 完整環境變數範例。 |
| `AGENTS.md` | 開發者與 agent 的工作指引。 |

## 問題回報

遇到問題或想提出建議，歡迎在 GitHub Issues 回報，並附上重現步驟與相關日誌。

## 授權

本專案以 Apache 2.0 授權釋出，詳見 [LICENSE](LICENSE)。

容器內的 FFmpeg 以 LGPL 靜態連結，授權檔複製方式見 `Dockerfile`。

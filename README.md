# MyLive Web

独立提取自 [margbug01/MyDouyin](https://github.com/margbug01/MyDouyin) 聚合直播模块的轻量单二进制网页端（零 Node.js、零前端构建），内置 `hls.js` 与 `mpegts.js`。

## 支持平台与能力

| 平台 | 开播状态 | 播放流 (H.264) | 搜索 | 实时弹幕 (匿名) |
| --- | :---: | :---: | :---: | :---: |
| 虎牙 (`huya`) | ✅ | FLV / HLS 多线路 | ✅ | ✅ |
| 斗鱼 (`douyu`) | ✅ | FLV 多清晰度 | ✅ *(视 IP)* | ✅ |
| B站 (`bilibili`) | ✅ | FLV / HLS 多线路 | ✅ | ✅ *(WBI + zlib/brotli)* |
| 抖音 (`douyin`) | ✅ | FLV / HLS 多清晰度 | — | — *(需登录/签名)* |
| Twitch (`twitch`) | ✅ | HLS 多清晰度 | ✅ | ✅ *(匿名 IRC)* |

## 主要功能

- **多宫格布局**：`1×1`、`1×2`、`2×1`、`1+2`、`2×2` 一键切换，双击/按钮全屏，支持与 `#1` 主画面互换
- **单格独立播控**：FLV 优先（`mpegts.js`）并自动回退 HLS（`hls.js`），画质与线路切换、适应/铺满、单格静音、Web Audio `0%–300%` 音量增益
- **SSRF 安全代理**：服务端通过随机 token（`/proxy/<token>`）转发上游流与改写 HLS `.m3u8` 分片地址，避免暴露开放代理
- **实时弹幕**：画面滚动弹幕 + 可折叠右侧互动栏（支持虎牙、斗鱼、B站、Twitch）
- **订阅源导入/导出**：兼容 MyDouyin `yourown-live-backup-v1` JSON 格式，一键备份与合并去重导入
- **可选访问口令**：设置 `MYLIVE_PASSWORD` 后启用全站会话 Cookie 鉴权
- **快捷键**：`1`–`4` 独听、`M` 静音当前窗格、`R` 重连、`Tab` 切换选中窗格、`F5` 刷新状态

## 快速启动

### Docker Compose（推荐）

```bash
git clone https://github.com/zjlovezxy/mylive-web.git
cd mylive-web
MYLIVE_PASSWORD=你的强口令 docker compose up -d --build
```

访问 `http://<IP>:8080`。不设置 `MYLIVE_PASSWORD` 时为免密模式（请仅在可信内网或反代鉴权后使用）。

### 本地编译运行

需要 Go 1.26+：

```bash
go build -o mylive-web .
ADDR=127.0.0.1:8080 DATA_DIR=data MYLIVE_PASSWORD=可选口令 ./mylive-web
```

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADDR` | `127.0.0.1:8080` *(Docker 内为 `0.0.0.0:8080`)* | 监听地址 |
| `DATA_DIR` | `data` *(Docker 内为 `/data`)* | 订阅文件 `live-follows.json` 存储目录 |
| `MYLIVE_PASSWORD` | 空 | 可选访问口令，留空不启用鉴权 |
| `TZ` | `Asia/Shanghai` | Docker 容器时区 |

## API 概览

- `GET /api/health`：健康检查与支持平台列表
- `GET /api/session` / `POST /api/login` / `POST /api/logout`：口令会话管理
- `GET /api/follows` / `POST /api/follows` / `DELETE /api/follows/{id}`：关注管理
- `GET /api/follows/export` / `POST /api/follows/import`：订阅源 JSON 导出/导入
- `GET /api/status`：并发刷新全部关注开播状态
- `GET /api/search?q=...&platform=...`：跨平台搜索
- `GET /api/stream?platform=...&roomId=...&qualityId=...&lineId=...`：解析播放地址并返回代理 URL
- `GET /ws/danmaku?platform=...&roomId=...`：实时弹幕 WebSocket 桥接
- `GET /proxy/{token}`：token 化流与 HLS 分片代理

## 致谢

核心平台取流与弹幕协议实现提取自 [margbug01/MyDouyin](https://github.com/margbug01/MyDouyin)。

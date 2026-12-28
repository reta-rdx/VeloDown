# VeloDown

一款替代迅雷的现代开源多协议桌面下载器（**Wails v2 + 纯 Go 下载内核 + React/TS/Tailwind UI + Chrome/Edge MV3 浏览器接管扩展**），Windows 平台全程零 CGO 依赖，轻量单文件部署。

## 核心特性

- **自研 HTTP/HTTPS 动态多线程分片引擎**：支持 1–32 并发连接、IDM 式动态分片窃取（Work Stealing）、随机偏移直写免合并（`.vdlpart`）、断点续传、Cookie/Referer/User-Agent 透传、令牌桶限速与非 Range 服务器自动回退。
- **BitTorrent / 磁力链接**：纯 Go 集成 `anacrolix/torrent` + BoltDB 进度存储，支持 `.torrent` 文件拖拽与 `magnet:?` 链接、DHT/PEX、实时节点/分享率统计与下完自动停种。
- **网页流媒体嗅探与 HLS (m3u8) 引擎**：扩展端自动捕获网页 `m3u8` / `MP4` / `WebM` / `FLV` / `MP3` / `M4A` 并携带鉴权头；客户端支持多清晰度主列表解析、AES-128 加密切片解密、并发拉取及 FFmpeg 无损合流为 `.mp4`。
- **Chrome / Edge 浏览器下载接管**：按最小体积、后缀白名单/排除列表、域名黑名单智能拦截，支持弹窗确认与静默极速接管两种模式；客户端离线时无缝回退浏览器原生下载，或通过 Native Messaging 自动唤醒桌面端。
- **剪贴板监听 & 批量导入**：低占用监听 Windows 剪贴板自动捕获可下载链接/磁力/m3u8；内置多行粘贴与序号通配符生成器（如 `https://example.com/file_[001-050].jpg`）。
- **Windows 系统托盘保活**：关闭窗口最小化至系统托盘，随时响应浏览器接管。

## 快速使用

### 1. 运行桌面客户端
已完成编译的 Windows 可执行文件位于：
- `build/bin/velodown.exe`（主程序）
- `build/bin/velodown-native-host.exe`（Chrome/Edge 离线自动唤醒桥接程序）

直接双击运行 `build/bin/velodown.exe` 即可使用。

### 2. 安装 Chrome / Edge 浏览器接管扩展
1. 打开浏览器地址栏输入 `chrome://extensions`（Edge 输入 `edge://extensions`）。
2. 开启右上角 **开发者模式**。
3. 点击 **加载已解压的扩展程序**，选择本项目中的 `extension` 目录。
4. 在 VeloDown 桌面端进入 **偏好设置 & 扩展配对**，复制 **API Token**。
5. 点击浏览器右上角 VeloDown 扩展图标 → **设置**，粘贴 API Token 并点击 **测试连接** → **保存全部设置**。
6. （可选，强烈推荐）在扩展设置页复制 **扩展 ID**，粘贴回 VeloDown 桌面端的「一键注册唤醒」并点击注册，即可实现“客户端没开时点下载也能自动唤醒”。

## 开发与构建命令

```powershell
# 运行全部后端单元测试（HTTP分片/断点续传/HLS加密流/本地BT传输/接管API）
$env:CGO_ENABLED='0'
go test -v ./internal/...

# 开发模式（热重载前端 + Go 后端）
wails dev

# 生产打包（生成 build/bin/velodown.exe 与 velodown-native-host.exe）
$env:CGO_ENABLED='0'
go run ./cmd/gen-icons
wails build
go build -o build/bin/velodown-native-host.exe ./cmd/native-host
```

# 网盘、Telegram、磁力下载核心

这个目录移植自 [link-downloader](https://github.com/MoyerZhang-Claude/link-downloader) 的 `pan/internal`（作者 MoyerZhang-Claude，GPL-3.0），
原来是它的后台进程 `pan-engine.exe` 的核心。流光下载（AGPL-3.0）把它作为库直接调用，界面在 `internal/ui`，接线在 `internal/core`。

- `core`：串起链接识别、分享解析、下载队列、账号登录和验证码
- `share`：链接识别；`provider/*`：百度网盘、夸克网盘、123云盘、Mega、直链、Telegram、BT 种子
- `engine`：多连接下载、续传、校验；`queue`：下载队列；`account`：账号加密保存（Windows 用 DPAPI）

改动：导入路径换成本仓库的模块路径。编译和测试要带标签 `nowebtorrent,purego_utp`（BT 不带 WebRTC、uTP 用纯 Go 实现），CI 已经设好。

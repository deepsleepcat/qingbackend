# 轻后端（云仓库本地版 · Windows）

铁锈工坊桌面客户端的配套本地后端，支持云仓库、本地账号和基础管理。仅适用于可信局域网或私有组网，不支持独立公网部署。

Windows x64 发行包包含主机版、代理版、README 和 `LICENSE`，解压后按角色运行。桌面客户端需另行获取。升级前请关闭主机并备份整个 `data` 目录，再替换程序。

采用「单主机 + 每人本机代理」模式：

- **主机**：运行 `轻后端-主机版.exe`（或 `host.bat`），持有 SQLite、云仓库对象和本地账号。
- **玩家**：本机运行 `轻后端-代理版.exe`（或 `agent.bat`），把 `localhost:3000` 转发到主机。
- **客户端**：使用纯客户端便携版 `铁锈工坊-本地便携版.exe`，端点固定为 `http://localhost:3000`，只负责连后端，不内置、不自动启动任何后端。主机版和代理版是两个独立程序，需要时分别启动。

## 管理页面

![主机管理页面](docs/images/admin-page.png)

## 目录说明（源码仓库）

```
轻后端\
├─ 轻后端-主机版.exe         便携版主机端，双击即启动 host 模式
├─ 轻后端-代理版.exe         便携版本机代理，双击后按提示输入主机地址
├─ 铁锈工坊-本地便携版.exe   纯客户端便携版（不含后端），双击即用
├─ dist\qingbackend.exe      原始双模式可执行文件（host / agent，供脚本使用）
├─ host.bat                  主机启动脚本
├─ agent.bat                 玩家本机代理启动脚本
├─ scripts\build-windows.sh  WSL 交叉编译脚本
├─ scripts\build-client-portable.ps1  客户端便携版构建脚本
├─ cmd\qingbackend\          双模式入口
├─ internal\localapi\        管理页面（admin.html）与管理 API
├─ internal\                 复用的社区后端源码（已含本地模式改动）
└─ data\                     运行时数据目录（首次启动自动生成）
```

## 快速开始（主机）

1. 双击 `轻后端-主机版.exe`（或 `host.bat`），默认监听 `0.0.0.0:3000`，数据放在程序同目录的 `data`。
2. 首次启动会自动创建管理员账号，用户名默认 `admin`，随机密码写入 `data\root-password.txt`；启动时控制台会直接打印管理员账号、密码、管理页地址、局域网地址和玩家接入地址。
   - 也可在启动前设置环境变量 `QING_ROOT_USER` / `QING_ROOT_PASSWORD` 指定管理员账号。
3. 浏览器打开 `http://localhost:3000/admin`，用管理员账号登录。
   - 管理页可查看服务器信息、局域网地址、账号列表、创建账号、仓库列表和代理接入命令。
4. 主机上自己的客户端：先启动 `轻后端-主机版.exe`，再双击 `铁锈工坊-本地便携版.exe`，客户端会连接 `localhost:3000`。

## 玩家接入（局域网 / 组网）

1. 确认主机防火墙放行 TCP 3000，且双方在同一局域网或组网（如 Tailscale / ZeroTier）内。
2. 玩家把 `轻后端-代理版.exe` 和 `铁锈工坊-本地便携版.exe` 复制到自己电脑即可（不需要复制整个后端目录）。
3. 双击 `轻后端-代理版.exe`，按提示输入主机地址，例如 `http://192.168.1.10:3000`。
   - 也可以在 exe 同目录放一个 `host.txt`，里面只写主机地址，双击代理版就会自动读取。
   - 命令行方式：`轻后端-代理版.exe -host http://192.168.1.10:3000`。
   - 代理监听 `127.0.0.1:3000`，转发到主机。
4. 保持代理窗口运行，然后双击 `铁锈工坊-本地便携版.exe`。

## 账号

- 本地模式开放注册：客户端注册页可直接创建账号，不校验邮箱验证码，注册即自动写入已验证邮箱（默认 `<用户名>@local.invalid`）。
- 也可以在管理页直接创建账号。
- 所有新注册/创建的账号角色为普通用户；管理员账号角色为 100。

## 客户端本地版

如有配套客户端源码和已安装的依赖，可从后端仓库根目录运行，按实际位置指定客户端源码目录：

```powershell
pwsh -File ./scripts/build-client-portable.ps1 -ClientDir ../ohmytx
```

脚本会自动构建渲染层、构建主进程、把主进程默认地址补丁为本地地址，并用 electron-builder 生成便携版 exe。

## 数据与备份

所有主机数据都在程序同目录的 `data`：

- `qing.db`：SQLite 数据库（账号、仓库、版本、成员、会话）
- `cloudbag\`：云仓库内容寻址对象
- `resources\`、`avatars\`：资源与头像目录
- `session.key`：会话签名密钥（勿丢失，否则登录态失效）
- `root-password.txt`：首次启动生成的管理员密码文件

停服后备份整个 `data` 目录，妥善保管其中的口令和密钥。

## 重新编译

在 WSL 中执行：

```bash
bash scripts/build-windows.sh
```

默认从 PATH 查找 go，也可通过 `GO_BIN` 或第一个参数指定。构建完成后用 `host.bat` 或 `agent.bat` 启动。

## 范围与限制

- 只兼容云仓库与账号接口；帖子、仪表盘、审核、AI、邮件验证码不在范围内。
- 管理页只做最基础的管理：查看信息、开号、查看仓库；不做仓库编辑、成员管理、改密码等。
- 当前是单主机模式，不是无主机多节点同步；主机需要保持在线。
- 建议只在局域网或组网内使用，不要直接暴露到公网。

## 许可协议

Source-Available License（源码可见，非 OSI 认证开源协议）

SPDX-License-Identifier: LicenseRef-MITNC-1.1

Copyright (c) 2026 猫猫sama

本项目采用 **MITNC-1.1（MIT + No Capture License）**，完整协议见 `LICENSE`。

- 协议原文来源：[the-shop/mitnc](https://github.com/the-shop/mitnc)。

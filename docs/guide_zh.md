# TARS 安装、使用与部署手册

> [English](guide.md) | **中文**  
> 适用平台：macOS Apple Silicon（本地开发 / 本地多模态推理）与 Linux ARM64（如树莓派 5 Ubuntu 24.04 24/7 常驻）

---

## 1. 环境准备

| 依赖 | 用途 | 安装建议 |
| :--- | :--- | :--- |
| **Go 1.24+** | 编译纯 Go 零 CGo 主核 `tars` | [go.dev/dl](https://go.dev/dl/) 或 `brew install go` |
| **uv**（可选） | 隔离运行 Python 多模态/家居 Workers（零污染系统 Python） | `brew install uv` 或官方脚本 |
| **OpenAI 兼容 LLM 端点** | 推理大脑（支持 Ollama / `mlx_lm.server` / DeepSeek / OpenAI / 本地 Codex CLI） | 按第 3 节任选其一 |

> 仅使用 Go 主核（文字 CLI、待办、长期记忆、沙箱文件工具、Siri 接口、Cron）**不需要安装 Python 或 `uv`**。

---

## 2. 编译与初始化

```bash
# 1. 进入项目目录并编译 Go 主核（零 CGo 单二进制）
cd /path/to/tars
make build

# 2. 初始化 ~/.tars/config.json 与 ~/.tars/workspace/
./bin/tars init
```

`tars init` 会在你的用户目录下释放：
- `~/.tars/config.json`（权限 `0600`，运行期配置文件）
- `~/.tars/workspace/SOUL.md`（人设、坦诚度/幽默度参数）
- `~/.tars/workspace/USER.md`（个人偏好档案）
- `~/.tars/workspace/memory/MEMORY.md`（长期软记忆）
- `~/.tars/workspace/skills/document_triage/SKILL.md`（示例按需技能）

---

## 3. 配置大模型后端（4 选 1）

编辑 `~/.tars/config.json` 的 `llm` 字段，或通过环境变量注入（**推荐 API Key 走环境变量，不落盘**）：

1. **本地 Ollama / `mlx_lm.server`（默认）**
   ```json
   "llm": {
     "base_url": "http://127.0.0.1:8080/v1",
     "api_key": "",
     "model": "qwen2.5-7b-instruct",
     "temperature": 0.2,
     "max_iterations": 8,
     "timeout_sec": 60
   }
   ```
2. **云端 OpenAI 兼容 API（如 DeepSeek / OpenAI）**
   ```bash
   export TARS_LLM_BASE_URL="https://api.deepseek.com/v1"
   export TARS_LLM_MODEL="deepseek-chat"
   export TARS_LLM_API_KEY="sk-your-key"   # 也兼容 OPENAI_API_KEY / ANTHROPIC_AUTH_TOKEN
   ```
3. **本机已登录 Codex CLI（零额外 API Key）**
   ```bash
   TARS_LLM_BASE_URL=codex://local ./bin/tars
   ```

常用环境变量覆盖表：
- `TARS_CONFIG`：指定配置文件路径（默认 `~/.tars/config.json`）
- `TARS_WORKSPACE`：覆盖工作区目录（默认 `~/.tars/workspace`）
- `TARS_DB_PATH`：覆盖 SQLite 路径（默认 `~/.tars/tars.db`）
- `TARS_PLUGINS_DIR`：覆盖插件目录（默认 `~/.tars/plugins`）
- `TARS_AUTO_SPEAK`：`on` / `off` 覆盖自动语音播报
- `TARS_SIRI_TOKEN` / `TARS_BRIDGE_TOKEN`：覆盖 Siri 与 Bridge Bearer Token

---

## 4. 启动与日常使用

### 4.1 交互式终端模式
```bash
./bin/tars
```

### 4.2 Fast-Path 确定性命令（零 LLM 调用，毫秒响应）

| 命令 | 说明 |
| :--- | :--- |
| `/help` | 查看全部快路径命令 |
| `/status` | 显示 LLM 端点、工作区、已挂载 MCP 工具数、静音状态与 `SOUL.md` 参数 |
| `/briefing` | 生成本地简报（时间、静音状态、未完成待办、最近记忆、最近 OCR 归档） |
| `/todo list` / `add <内容>` / `done <id>` | 管理 SQLite 待办账本 |
| `/memory [关键词]` | 检索或列出长期个人记忆（支持中英文） |
| `/ocr <工作区内相对路径>` | 调用 OCR Worker 识别并幂等归档 |
| `/ocr inbox` | 批量识别 `~/.tars/workspace/inbox/` 下新增文件（按文件 SHA-256 自动跳过已归档文件） |
| `/say <文本>` | 直接调用本地 TTS 播报 |
| `/voice [on\|off]` / `/tts mute [on\|off]` | 开关自动语音播报并同步状态到智能家居桥接 |
| `/quit` | 优雅退出 |

### 4.3 长期记忆与自定义技能
- **长期记忆**：对话中直接说 *“记住我喝美式不加糖不加奶”* 或 *“我快递平时放哪来着？”*，模型会自动调用内置工具 `remember_fact` / `recall_memory`（写入 SQLite FTS5 并自动同步到 `workspace/memory/MEMORY.md` 标记块，删除记忆 `forget_memory` 需本地 CLI 人工确认）。
- **自定义 Skill**：在 `~/.tars/workspace/skills/<技能名>/SKILL.md` 添加带 YAML frontmatter 的说明文档：
  ```markdown
  ---
  name: weekly_report
  description: Format weekly engineering updates from pending todos and recent memories.
  always: false
  ---
  # 正文仅在模型按需调用 read_file 时才加载
  ```

---

## 5. 开启本地多模态能力（离线语音唤醒 / STT / TTS / OCR）

所有 Python 依赖均安装在独立虚拟环境 `workers/.venv/` 中，不污染系统环境：

```bash
# 1. 同步 Python 3.12 虚拟环境与全部多模态依赖
uv sync --project workers --python 3.12 --all-extras

# 2. 下载离线 ONNX 权重到 ~/.tars/models/（支持 --only tts|stt|kws|all）
uv run --project workers python workers/download_models.py
```

下载完成后，在 `~/.tars/config.json` 中启用 `voice`、`auto_speak` 并在 `mcp_servers` 挂载 `ocr` / `tts` / `stt`（路径可参考 [config.example.json](../config.example.json)，建议将 `command` 指向 `<repo>/workers/.venv/bin/python` 以加快按需拉起速度）：

- **语音唤醒**：默认支持中文 `塔斯` 与英文 `Hey TARS`（双 KWS 模型 + 自适应 VAD），可在配置中调节 `kws_threshold`（macOS 麦克风推荐 `0.25`–`0.5`）。
- **双引擎离线 TTS**：英文自动走 Kokoro (`af_heart`)，中文自动走 Matcha + Vocos，播放期间自动半双工暂停麦克风防回声自唤醒。
- **离线验证（无需下载权重）**：所有 Worker 均支持 `--dry-run` 自检。

---

## 6. 对接 Siri / Apple 快捷指令（iPhone & HomePod）

### 6.1 签发局域网/WireGuard HTTPS 证书（生产推荐）
```bash
mkcert -install
mkdir -p ~/.tars/certs
mkcert \
  -cert-file ~/.tars/certs/tars.pem \
  -key-file  ~/.tars/certs/tars-key.pem \
  192.168.xx.xx 10.8.0.2 127.0.0.1
chmod 600 ~/.tars/certs/tars-key.pem

# 查看 rootCA.pem 路径并发送给 iPhone 安装 + 开启完全信任
mkcert -CAROOT
```
> 若仅在家庭 Wi-Fi 临时联调或纯 WireGuard 加密隧道内部运行，可显式设置 `"allow_insecure_http": true`；默认非回环明文 HTTP 会被 fail-closed 拒绝启动。  
> 启用 TLS 后，TARS 会在启动时与每日自动检测证书剩余有效期，不足 30 天时幂等写入一条 `[TLS提醒]` 待办。

### 6.2 在 `~/.tars/config.json` 开启 `siri`
```json
"siri": {
  "enabled": true,
  "listen_addr": "192.168.xx.xx:8787",
  "token": "",
  "tls_cert": "~/.tars/certs/tars.pem",
  "tls_key": "~/.tars/certs/tars-key.pem",
  "allow_insecure_http": false,
  "cert_warn_days": 30,
  "sync_timeout_seconds": 30
}
```
生成 Token 并通过环境变量注入：`export TARS_SIRI_TOKEN="$(openssl rand -hex 24)"`。

### 6.3 iPhone「快捷指令」配置（支持中英文自动切音色）
新建快捷指令并命名为 **`问塔斯`**（英文 Siri 可命名为 `Ask TARS`）：
1. **Ask for Input（要求输入）**：类型 `Text`，提示词 `请说指令`（不要用「听写文本」，否则锁屏/HomePod 易失败）。
2. **URL**：`https://192.168.xx.xx:8787/v1/ask`
3. **Get Contents of URL（获取 URL 内容）**：
   - Method：`POST`
   - Headers：`Authorization: Bearer <TARS_SIRI_TOKEN>`、`Content-Type: application/json`
   - Request Body（`JSON`）：
     - `text` → 第 1 步的 **`Provided Input`**（切勿误选 `Shortcut Input`）
     - `session` → `siri:iphone`
     - `mode` → `voice`
4. **Get Dictionary Value**：从 `Contents of URL` 分别提取键 `reply` 与 `lang`。
5. **If** `lang` **is** `zh` → **Speak** `reply`（中文语音）；**Otherwise** → **Speak** `reply`（英文语音）。

> **HomePod 支持**：在 iPhone「家庭 App → 家庭设置 → 你的头像」中开启 **识别我的声音** 与目标 HomePod 的 **个人请求**，确保「设置 → Apple ID → 查找 → 使用此 iPhone 作为我的位置」已打开，且 HomePod 语言与快捷指令名称语言一致。

---

## 7. 对接智能家居桥接（Apple Home / 未来 Matter / Home Assistant）

### 7.1 模拟开关端到端体验
可将参考插件 [`examples/plugins/mock_switch/`](../examples/plugins/mock_switch/) 拷入 `~/.tars/plugins/mock_switch/`（或在 `config.json` 的 `mcp_servers` 中挂载 `examples/plugins/mock_switch/mock_switch_mcp.py`，支持 `stdio` 按需或 `Streamable HTTP` 常驻 `127.0.0.1:8766/mcp`，默认提供模拟开关并持久化状态在 `~/.tars/runtime/mock_switches.json`），即可通过语音或 Siri 测试端到端设备控制。

### 7.2 启用 Apple Home（HomeKit Bridge）
1. 在 `~/.tars/config.json` 中启用 `bridge` 并填写 `bridge.workers.homekit`（必须指定真实局域网 `bind_ip` 与符合规则的 8 位强配对 PIN，格式 `XXX-XX-XXX`，参考 [config.example.json](../config.example.json)）。
2. 运行协议自检（不启动 mDNS）：
   ```bash
   uv run --project workers python workers/homekit_hap.py --dry-run
   ```
3. 通过第 9 节的 `make up` 拉起全栈，首次启动会在日志中打印一次 8 位配对码。
4. 打开 iPhone **家庭 App → `+` → 添加配件 → 更多选项… → 选中 `TARS Bridge` → 仍然添加 → 输入配对码**，即可获得 3 个虚拟开关（早间简报、收件箱 OCR 归档、静音播报双向同步）。

---

## 8. 进程外插件扩展（支持任意语言）

无需修改 Go 主核，在 `~/.tars/plugins/<plugin-name>/` 下放入 `plugin.json` 即可接入任意语言（Python / Node.js / Go / Rust / Shell）的 `mcp`、`bridge` 或 `skill` 插件：

```json
{
  "name": "home-assistant",
  "version": "0.1.0",
  "enabled": true,
  "kind": "mcp",
  "transport": "stdio",
  "command": "./run.sh",
  "on_demand": false,
  "requires_confirm": false,
  "env_allowlist": ["HA_URL", "HA_TOKEN"],
  "skills_dir": "./skills"
}
```

使用内置 CLI 管理插件：
```bash
./bin/tars plugin list
./bin/tars plugin enable home-assistant
./bin/tars plugin disable home-assistant
./bin/tars plugin doctor
```
> 安全隔离：主核拉起任何 `stdio` MCP Worker 或插件时都会清空默认环境，只保留基础系统变量与 `env_allowlist` 声明的变量，绝不泄露主核 API Key 或 Token。

---

## 9. 部署方案

### 方案 A：用户态一键启停（macOS / Linux 推荐，零系统污染）

所有 PID 与日志存放在 `~/.tars/runtime/`（`0700`），不修改 `systemd` 或 `launchd`：

```bash
cd /path/to/tars
make up        # 按 config.json 自动按序拉起 mock_switch -> tars --daemon -> homekit
make status    # 查看运行状态、PID、监听地址与日志路径
make logs      # 实时查看主核日志（或 ./scripts/tars-ctl.sh logs homekit）
make restart   # 优雅重启全栈
make down      # 逆序 SIGTERM 优雅停止全部进程
```

### 方案 B：树莓派 5（Ubuntu 24.04 ARM64）24/7 常驻部署

1. **在开发机交叉编译静态二进制（零 CGo）**：
   ```bash
   make build-arm64   # 产出 bin/tars-linux-arm64
   ```
2. **拷贝到树莓派**（如 `/opt/tars/`），同步 `workers/` 并创建隔离环境：
   ```bash
   uv sync --project /opt/tars/workers --python 3.12 --all-extras
   ```
3. **配置 `ufw` 防火墙（仅放行家庭内网，禁止暴露回环 Bridge 端口）**：
   ```bash
   sudo ufw allow from 192.168.xx.0/24 to any port 5353 proto udp comment "HomeKit mDNS (LAN only)"
   sudo ufw allow from 192.168.xx.0/24 to any port 51826 proto tcp comment "TARS HomeKit HAP (LAN only)"
   sudo ufw allow from 192.168.xx.0/24 to any port 8787 proto tcp comment "TARS Siri HTTPS (LAN only)"
   sudo ufw status numbered
   ```
4. **选择运行方式**：
   - 不想配置系统服务：直接在 `tmux` 中运行 `make up`。
   - 需要开机自启与进程隔离：参考并按需安装 [deploy/systemd/](../deploy/systemd/) 下的 `tars.service`、`tars-homekit.service`、`tars-switch-mcp.service`。

---

## 10. 常见问题排查

| 现象 | 常见原因 | 处理方式 |
| :--- | :--- | :--- |
| iPhone 快捷指令点击运行没反应（静默） | `text` 误绑了 `Shortcut Input`（为空导致 400）或 Token 少了 `Bearer ` 空格 | 改为绑定第 1 步的 `Provided Input`；查看 `~/.tars/runtime/logs/tars.log` 的 `[siri]` 访问日志 |
| iPhone「家庭」App 搜不到 `TARS Bridge` | macOS 15+ 后台进程无「本地网络」权限，导致 `homekit.log` 报 `[Errno 65] No route to host` | 在本机终端执行 `make restart`，并在「系统设置 → 隐私与安全性 → 本地网络」放行终端与 Python |
| 远程 Siri 调用写文件/删记忆被拒绝 | 设计如此：高危工具（`write_file`、`forget_memory`）在 `--daemon` 或非 `cli:` 通道一律 fail-closed 拦截 | 在本机交互 CLI 中执行并确认 |
| 语音唤醒过于灵敏或不触发 | 环境底噪与麦克风增益差异 | 调整 `~/.tars/config.json` 中的 `kws_threshold`（越低越灵敏，推荐 `0.25`–`0.5`） |
| 校验全部功能是否正常 | 升级代码或配置后回归检查 | 运行 `make race`（Go 全量竞态测试）与 `cd workers && uv run pytest` |

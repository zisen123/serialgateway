# ADR-0001：移除 Windows Toast 通知

## 状态

已接受。取代 `docs/superpowers/specs/2026-06-11-toast-notification-api-design.md` 与 `docs/superpowers/plans/2026-06-11-toast-notification-api.md` 中的通知能力设计。

## 背景

SerialGateway 曾提供 `POST /api/notify`，由 `internal/notify` 通过 PowerShell + WinRT 弹出 Windows 桌面 toast。该能力只服务于外部脚本（例如 Claude Code 的 stop hook），与串口转 SSH 的核心职责无关，却带来了额外的平台分支、PowerShell 进程开销、交互式会话依赖和测试成本：headless 服务账户、Session 0、Focus Assist 等场景都无法保证弹出，接口返回 `dispatched` 也不代表用户真的看到通知。

客户端改造后，网关的定位收敛为“串口映射 + SSH + 管理 API”，通知不再作为产品能力维护。

## 决策

移除 toast 通知能力：

- 删除 `internal/notify` 包及其测试。
- 删除 `POST /api/notify` 路由、handler 和 handler 测试。
- 从 README、CLAUDE.md、`run-serialgateway` skill 与调试 references 中删除 toast 相关说明、冒烟项和故障排查条目。
- 不新增替代的通知端点；有通知需求的调用方改用其所在平台自己的通知渠道。

历史设计文档保留在 `docs/superpowers/` 作为记录，不再作为现行契约。

## 后果

正向：

- 去掉 Windows/WinRT/PowerShell 专属路径，减少平台分支和进程创建开销。
- HTTP API 面收窄，客户端与测试环境不再需要为 toast 保留 Windows 例外。
- skill 与文档少一类无法在 Linux 测试、也无法在服务账户下可靠验证的能力。

负向：

- 原先调用 `/api/notify` 的外部脚本会失效，需要改为本地通知方案。
- 已经部署的旧网关仍可能暴露该端点；客户端不得假设所有服务端都已升级，也不应再依赖它。

## 备选方案

- **保留但默认关闭**：仍要维护实现、测试和文档，收益不足。
- **跨平台通知抽象**：需要为 Linux/macOS 分别实现，超出串口网关职责。
- **保留旧端点返回 410**：会继续扩大 API 面，且没有兼容价值；直接移除并在本文档记录即可。

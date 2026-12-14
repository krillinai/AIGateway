# DeepSeek Harness 授权

[English](../en/integration/dsh.md) · **简体中文**

新版 DeepSeek Harness（DSH）登录插件沿用浏览器授权交互，使用与 ClaweeAgent 共用的 Agent 会话。升级后请重新授权一次。

- `GET /api/v1/auth/dsh` 在支持 Agent 会话的 Gateway 返回 `data.agent_session: true`。新版插件使用回调 `http://127.0.0.1:<port>/oauth/aigateway/callback/agent-session`，沿用下文的 PKCE 授权和兑换流程。
- 兑换返回账号、绑定的 DSH Agent（`data.agent.agent_id`）、Agent 会话 JWT 和到期时间。插件通过 `GET /api/v1/auth/me` 读账号、`POST /api/v1/auth/session/renew` 续期、`POST /api/v1/auth/logout` 退出。同一账号下的 DSH 安装各自拥有独立会话。
- Host 通过 `POST /api/v1/app/model-configuration` 自动取得账号级模型密钥，调用现有 `/v1/*` 接口。Agent 动态使用同一登录会话和已有 `/api/v1/app/activity/*` 接口。登录会话按安装撤销，账号级密钥按账号轮换。

## 知识库

文件列表使用 Agent 会话访问 `GET /api/v1/app/knowledge-bases` 和 `GET /api/v1/app/knowledge-bases/documents?knowledge_base_id=…`。安装 MCP 时，Host 通过 `POST /api/v1/app/mcp/token/reveal` 获取账号级 Token。

启用知识库 MCP 的 Gateway 在 `OPTIONS /mcp/knowledge` 返回 `204` 和 `X-Knowledge-Scope: 1`。客户端在该 MCP 连接上发送 `X-Knowledge-Base-ID` 指定检索库。Gateway 每次检索都核对该库的 `mcp` 权限，包括确认后重新执行的请求。省略请求头的调用使用账号已有的检索范围。

## 旧版安装凭据

旧版 DeepSeek Harness（DSH）插件沿用原回调和 DSH 安装凭据访问托管模型、账号资料及 Agent 动态。每次批准和兑换生成独立的安装凭据。

1. **探测支持**：无需登录调用 `GET /api/v1/auth/dsh`，成功返回 `{"data":{"version":1}}`。只有连接 PostgreSQL 并启用 `platform_managed` 模型网关的实例才提供这组接口。
2. **开始授权**：客户端仅在 `127.0.0.1` 监听可用端口，生成随机 `state` 和 PKCE 验证器，在系统浏览器打开下列同源 Gateway 地址。`state` 与 `code_challenge` 均为 32 字节的无填充 base64url 编码（43 字符）；S256 挑战为 `BASE64URL(SHA256(code_verifier))`。验证器接受 RFC 7636 的 43–128 个不保留字符。回调仅允许 `http://127.0.0.1:<port>/oauth/aigateway/callback`，端口 `1`–`65535`，不得附带查询、片段或用户信息。

   ```text
   GET /api/v1/auth/dsh/authorize?redirect_uri=<url-encoded-loopback-uri>&state=<43-char-state>&code_challenge=<43-char-challenge>&code_challenge_method=S256
   ```

3. **批准或拒绝**：Gateway 复用已有登录页面及密码或已启用的钉钉登录。短期、仅浏览器可用的 HttpOnly Cookie 将用户带回原始授权请求，10 分钟后失效。登录不等于批准；必须在防 CSRF 的页面点击批准。批准后 `303` 到原回调并附带 `?code=<43字符>&state=<原值>`；拒绝后附带 `?error=access_denied&state=<原值>`，不生成授权码。客户端必须核对 `state`，然后关闭监听器。
4. **兑换授权码**：`POST /api/v1/auth/dsh/token`，`Content-Type: application/json`，发送如下内容。授权码有效期一分钟，只能兑换一次，必须携带相同回调 URI 和正确 PKCE 验证器。无效、已经使用或过期的授权码返回 `400 invalid_grant`。

   ```json
   {"grant_type":"authorization_code","code":"<code>","redirect_uri":"http://127.0.0.1:49153/oauth/aigateway/callback","code_verifier":"<verifier>"}
   ```

   ```json
   {"data":{"access_token":"<opaque-token>","token_type":"Bearer","expires_at":"2026-12-20T12:00:00Z","account":{"user_id":"usr_example","name":"Example"}}}
   ```

5. **调用及撤销**：使用 `Authorization: Bearer <access_token>` 访问 `GET /v1/models`、`POST /v1/chat/completions` 和 `POST /v1/responses`。Gateway 复用账户状态检查、模型组路由与模型审计；审计记录的密钥 ID 归属该安装凭据，而不是账户密钥。凭据 30 天失效，不提供刷新，仅能通过重新授权换领。`POST /api/v1/auth/dsh/revoke` 使用同一个 Bearer，返回 `204`（已撤销或找不到也返回 `204`）；不读取登录 Cookie。过期／已撤销的已知模型凭据会按现有策略返回 `403 api_key_inactive`。模型端点只在 Gateway 自身拒绝 DSH 凭据时返回 `X-AI-Gateway-Auth-Status: rejected`；上游响应中的同名头不会转发。安装凭据的访问范围为本文列出的模型、账号资料和 Agent 动态接口。

6. **读取当前账户**：使用同一个 `Authorization: Bearer <access_token>` 调用 `GET /api/v1/dsh/me`。仅接受 `dsh_v1_` 安装凭据，不读取 Cookie，也不接受账户密钥或查询参数中的凭据。成功返回 `200`，响应带 `Cache-Control: private, no-store`：

   ```json
   {"data":{"user_id":"usr_example","name":"Example","avatar":null}}
   ```

   有可用头像时，`avatar` 为 `{"content_type":"image/png","data_base64":"<base64>"}`，其中 `content_type` 为 `image/jpeg`、`image/png` 或默认头像使用的 `image/svg+xml`。PNG/JPEG 缩略图保持原始宽高比，不放大，最长边不超过 96 像素；头像不会因为 96 KiB 的额外限制被丢弃。头像缺失、不可用或无法安全解码时，仍返回账户资料，`avatar` 为 `null`。无效、已撤销、过期凭据或非活跃账户返回 `401`，并带 `X-AI-Gateway-Auth-Status: rejected`；认证服务故障返回 `503`，不带此标记。此接口不产生模型审计记录。

7. **查看 Agent 动态**。沿用当前登录的安装凭据，调用与 ClaweeAgent 共享的四个接口：

   - `GET /api/v1/app/activity/runtime` 返回团队实时状态和当前任务。
   - `GET /api/v1/app/activity/statistics?range=7d` 返回团队统计、用量和 Agent 列表。
   - `GET /api/v1/app/activity/detail?collector_id=...&agent_id=...` 返回 Agent 详情和最近上报的会话交互。
   - `GET /api/v1/app/activity/agent-usage?collector_id=...&agent_id=...&range=7d` 返回 Agent 个人使用统计。

   Gateway 每次请求检查当前账号的 `agent_activity/read` 权限。详情及个人统计沿用采集来源归属校验。数据视图权限不足返回 `403 data_view_forbidden`，凭据失效返回 `401` 和 `X-AI-Gateway-Auth-Status: rejected`。早期插件可继续使用 `GET /api/v1/dsh/activity/runtime` 读取精简运行状态。

## 运行与安全边界

升级后仍可使用有效的 DSH 安装凭据。账号具备 Agent 动态的读取权限时，用户可以用现有凭据访问运行状态。

[迁移 00105](../../db/migrations/00105_dsh_model_authorization.sql) 增加 DSH 专用表和一个随账户禁用执行的数据库触发器，不修改既有账户、会话、MCP Token 或模型审计数据。禁用账户会在同一事务中撤销该账户的 DSH 凭据并清除未兑换的授权码；重新启用账户不会恢复它们。回滚会移除该触发器并删除 DSH 授权记录和安装凭据。授权码、浏览器流程密钥与 Bearer 按 SHA-256 保存，不存明文。反向代理应保持 Gateway HTTPS 与 Secure 会话 Cookie，不记录授权查询、响应 Location、请求体或认证头；仅回调地址使用本机 HTTP。DSH 授权路由按进程和来源 IP 合计限流 60 次/分钟；`/api/v1/dsh` 下的资料和动态接口共用另一组 60 次/分钟限额。超过限额返回 `429` 和 `Retry-After`。已有受信代理地址设置允许安全解析转发来源，否则使用连接对端 IP。多实例部署可在入口设置额外限流。

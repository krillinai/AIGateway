# DeepSeek Harness Authorization

**English** · [简体中文](../../integration/dsh.md)

The updated DeepSeek Harness (DSH) sign-in plugin keeps browser authorization and shares the Agent session service with ClaweeAgent. Authorize once again after upgrading.

- `GET /api/v1/auth/dsh` advertises Agent session support as `data.agent_session: true`. The updated plugin uses `http://127.0.0.1:<port>/oauth/aigateway/callback/agent-session` with the PKCE authorization and exchange below.
- The exchange returns the account, the bound DSH Agent ID in `data.agent.agent_id`, the Agent session JWT, and its expiration. The plugin uses `GET /api/v1/auth/me` for account details, `POST /api/v1/auth/session/renew` to renew, and `POST /api/v1/auth/logout` to sign out. Each DSH installation has its own session.
- The Host obtains the account model key via `POST /api/v1/app/model-configuration` and calls the existing `/v1/*` model API. Agent Activity uses the same sign-in session with `/api/v1/app/activity/*`. Session revocation applies to an installation and key rotation applies to the account.

## Knowledge bases

The Agent session authenticates `GET /api/v1/app/knowledge-bases` and `GET /api/v1/app/knowledge-bases/documents?knowledge_base_id=…` for browsing. To install MCP, the Host obtains the account token with `POST /api/v1/app/mcp/token/reveal`.

When knowledge MCP is enabled, `OPTIONS /mcp/knowledge` returns `204` with `X-Knowledge-Scope: 1`. The client sends `X-Knowledge-Base-ID` on this MCP connection to specify the search scope. The Gateway checks that library's `mcp` permission on each search, including execution after confirmation. Calls that omit the header use the account's existing search scope.

## Legacy installation credentials

Older DeepSeek Harness (DSH) plugins use the original callback and a DSH installation credential to access managed models, account details, and Agent Activity. Each approved exchange creates an independent installation credential.

1. **Detect support:** Call `GET /api/v1/auth/dsh` without authentication. A supported Gateway returns `{"data":{"version":1}}`. The endpoints are available only on PostgreSQL-backed Gateways with `platform_managed` model access.
2. **Start authorization:** Listen on an available port bound only to `127.0.0.1`, generate random `state` and a PKCE verifier, then open the same-origin Gateway URL below in the system browser. `state` and `code_challenge` must be the unpadded base64url encoding of 32 bytes (43 characters). For S256, compute `BASE64URL(SHA256(code_verifier))`. The verifier may contain 43–128 RFC 7636 unreserved characters. The only allowed callback is `http://127.0.0.1:<port>/oauth/aigateway/callback` with port `1`–`65535` and no query, fragment, or user information.

   ```text
   GET /api/v1/auth/dsh/authorize?redirect_uri=<url-encoded-loopback-uri>&state=<43-char-state>&code_challenge=<43-char-challenge>&code_challenge_method=S256
   ```

3. **Approve or deny:** The Gateway reuses its login page with password sign-in or DingTalk where enabled. A short-lived, browser-only HttpOnly cookie resumes the original authorization request and expires after ten minutes. Signing in does not approve the grant; the user must approve it on a CSRF-protected page. Approval returns `303` to the original callback with `?code=<43-char-code>&state=<original-value>`. Denial returns `?error=access_denied&state=<original-value>` and issues no code. The client must verify `state` before closing the listener.
4. **Exchange the code:** Send the following JSON to `POST /api/v1/auth/dsh/token` with `Content-Type: application/json`. The code is valid for one minute and may be redeemed only once. The redirect URI must match exactly and the PKCE verifier must be correct. An invalid, consumed, or expired code returns `400 invalid_grant`.

   ```json
   {"grant_type":"authorization_code","code":"<code>","redirect_uri":"http://127.0.0.1:49153/oauth/aigateway/callback","code_verifier":"<verifier>"}
   ```

   ```json
   {"data":{"access_token":"<opaque-token>","token_type":"Bearer","expires_at":"2026-12-20T12:00:00Z","account":{"user_id":"usr_example","name":"Example"}}}
   ```

5. **Call models and revoke:** Use `Authorization: Bearer <access_token>` for `GET /v1/models`, `POST /v1/chat/completions`, and `POST /v1/responses`. The Gateway applies the existing account-status policy, model-group routing, and model audit; the audit key ID identifies the installation credential, not the account key. The credential expires in 30 days and cannot be refreshed; authorize again to replace it. `POST /api/v1/auth/dsh/revoke` with the same Bearer returns `204`, including for an already revoked or unknown token. It does not use login cookies. Known expired or revoked model credentials return the existing `403 api_key_inactive` error. Model endpoints send `X-AI-Gateway-Auth-Status: rejected` only when the Gateway itself rejects a DSH credential; the same header is stripped from upstream responses. The installation credential grants access to the model, profile, and Agent Activity endpoints listed here.

6. **Read the current account:** Call `GET /api/v1/dsh/me` with the same `Authorization: Bearer <access_token>`. The endpoint accepts only a `dsh_v1_` installation credential. It does not use cookies, account keys, or credentials in query parameters. A successful response has status `200` and `Cache-Control: private, no-store`:

   ```json
   {"data":{"user_id":"usr_example","name":"Example","avatar":null}}
   ```

   When an avatar is available, `avatar` is `{"content_type":"image/png","data_base64":"<base64>"}`, with `content_type` set to `image/jpeg`, `image/png`, or `image/svg+xml` for the generated default avatar. PNG/JPEG thumbnails preserve the aspect ratio, do not upscale, and have a longest side of at most 96 pixels. Avatars are not discarded because of an additional 96 KiB limit. If the avatar is missing, unavailable, or cannot be safely decoded, the profile still succeeds with `avatar: null`. Invalid, revoked, or expired credentials and inactive accounts receive `401` with `X-AI-Gateway-Auth-Status: rejected`. Authentication service failures receive `503` without that marker. This endpoint does not create model audit records.

7. **Read Agent Activity.** Use the existing installation credential for the four endpoints shared with ClaweeAgent:

   - `GET /api/v1/app/activity/runtime` returns team runtime status and current tasks.
   - `GET /api/v1/app/activity/statistics?range=7d` returns team usage statistics and the Agent list.
   - `GET /api/v1/app/activity/detail?collector_id=...&agent_id=...` returns Agent details and recently reported interactions.
   - `GET /api/v1/app/activity/agent-usage?collector_id=...&agent_id=...&range=7d` returns individual Agent usage statistics.

   The Gateway checks the active account’s `agent_activity/read` permission on every request and checks collector ownership for Agent details and individual usage. Missing permissions return `403 data_view_forbidden`. Invalid credentials return `401` with `X-AI-Gateway-Auth-Status: rejected`. Earlier DSH plugin versions can continue using `GET /api/v1/dsh/activity/runtime` for the reduced runtime snapshot.

## Operation and Security Boundaries

Active DSH installation credentials continue to work after an upgrade. An account with Agent Activity read permission can use its existing credential to read runtime status.

[Migration 00105](../../../db/migrations/00105_dsh_model_authorization.sql) adds DSH-specific tables and an account-disable trigger, without rewriting existing account, session, MCP token, or model audit data. Disabling an account revokes its DSH credentials and invalidates outstanding codes in the same transaction. Re-enabling the account does not restore them. Rolling the migration back removes the trigger, DSH grants, and installation credentials. Authorization codes, browser flow secrets, and Bearers are stored as SHA-256 hashes, never plaintext. Reverse proxies should preserve Gateway HTTPS and Secure session cookies and avoid logging authorization queries, response Location headers, bodies, or authentication headers. Only the loopback callback uses local HTTP. DSH authorization routes share a per-process rate limit of 60 requests per minute per source IP. The profile and activity endpoints under `/api/v1/dsh` share a separate 60-per-minute limit. Requests over a limit receive `429` and `Retry-After`. An existing trusted-proxy configuration enables safe forwarded IP resolution; otherwise the peer IP is used. Multi-instance deployments can add an ingress rate limit.

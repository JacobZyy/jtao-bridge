# jtao-bridge

`jtao-bridge` is a zero-CGO Go single-binary external bot gateway and Feishu/Meegle Bug Specialist bridge for [`jtao`](https://github.com/JacobZyy/jtao) and [`t3code`](https://github.com/JacobZyy/t3code).

## Capabilities

- **Generic Bot Gateway (`internal/gateway`)**: Channel-agnostic ingress with 4 hard safety gates (allowlist + `@me` match, SQLite deduplication, single-purpose handler lock, and scoped single-use approvals for external writes).
- **Feishu & Meegle Channels (`internal/channel`)**: Dual-mode Feishu IM ingress (`lark-cli event consume` default + `oapi-sdk-go/v3/ws` long-connection) and `meegle` CLI integration for scheduled bug imports, automatic fix-start updates and human-confirmed resolutions.
- **3-Tier Frontend/Backend Boundary Classifier (`internal/boundary`)**: Workspace ownership manifest + deterministic signal extraction + read-only Codex code verification with fail-safe `needs_human` and `out_of_scope_backend` routing.
- **Bug Specialist Engine (`internal/bug`)**: 6-column Bug lifecycle (`triaging` → `fixing` → `needs_human` / `out_of_scope` → `pending_verify` → `resolved`), dispatching fixes via `jtao` CLI (`jtao work create` + `jtao solo run`) and reconciling completion.
- **Control Plane (`internal/server`, `internal/mcp`, `cmd/jtao-bridge`)**: Loopback HTTP + SSE API for T3 Code, stdio MCP server, and CLI (`serve`, `init`, `auth`, `doctor`, `bug`, `mcp`).

See [`docs/architecture.md`](./docs/architecture.md) for the locked wire contracts and boundary rules.

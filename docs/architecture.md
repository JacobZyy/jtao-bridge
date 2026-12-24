# jtao-bridge M1 Architecture & Wire Contract

This document locks the shared process, HTTP/SSE, thread triage, and security-gate contracts between `jtao-bridge` (Go) and `t3code` (TypeScript/React).

## 1. Process Contract

`jtao-bridge serve --addr 127.0.0.1:0` MUST print the listening line to stdout as soon as the TCP listener is bound:

```text
jtao-bridge listening on http://127.0.0.1:<port>
```

T3 Code's `JtaoBridgeRuntime` parses this line (matching the `jtao ui` pattern) to discover the managed loopback URL.

### Bot onboarding

`jtao-bridge init` initializes the config and database. In an interactive terminal without SDK credentials, it starts QR registration. Use `--create-bot` to start registration explicitly or `--skip-bot` to initialize locally, including from a terminal. Non-interactive `init` proceeds without registration by default.

`jtao-bridge bot create` and `jtao-bridge auth login lark --new` run the same registration flow. Use `--name` and `--desc` to prefill the app details, `--brand feishu|lark` to choose the registration service (default `feishu`), and `--timeout` to set the time limit (default `10m`). The CLI prints the scan URL to stderr and draws a terminal QR when `lark-cli auth qrcode <url> --ascii` is available. After confirmation it writes a JSON summary to stdout with `appId`, `ownerOpenId`, `tenantBrand`, `configPath`, and `credentialsPath`.

## 2. Storage & Config Layout

- **Config**: `~/.jtao-bridge/config.json` (overridable via `JTAO_BRIDGE_CONFIG`)
  - `ownerOpenId` (`string`)
  - `allowedChatIds` (`string[]`)
  - `channelMode` (`"lark_cli" | "sdk_ws"`)
  - `botEnabled` (`boolean`)
  - The bridge queues personal reports for thread triage without launching Solo.
  - `projects` (`BugProjectConfig[]`)
- **SDK credentials** (`0600`) are stored in `~/.jtao-bridge/credentials.json` (overridable via `JTAO_BRIDGE_CREDENTIALS`). A complete `LARK_APP_ID` and `LARK_APP_SECRET` environment pair takes precedence for the SDK adapter and health reporting.
- **Database**: `~/.jtao-bridge/bridge.db` (overridable via `JTAO_BRIDGE_DB`)
  - Pure-Go `modernc.org/sqlite` in WAL mode (`SetMaxOpenConns(1)`).
  - The database contains `bot_events`, `bug_projects`, `bug_cards`, `bug_workitem_links`, `bug_thread_links`, `meegle_resolve_field_cache`, and `audit_logs`.

## 3. HTTP + SSE API Contract

All endpoints live under `/api/...` on `jtao-bridge` (proxied by T3 Code under `/api/jtao-bridge/...`).

### `GET /api/health`

```json
{
  "ok": true,
  "version": "0.1.0",
  "lark": {
    "mode": "lark_cli",
    "connected": true,
    "ready": true,
    "error": "",
    "appId": "",
    "hasCredentials": false
  },
  "meegle": {
    "authenticated": true,
    "lastSyncAt": "2026-12-10T14:00:00Z",
    "pollIntervalMinutes": 20,
    "nextPollAt": "2026-12-10T14:20:00Z",
    "error": ""
  },
  "jtao": {
    "available": true,
    "binaryPath": "/Users/jacobzha/.local/bin/jtao"
  }
}
```

`lark.appId` identifies the resolved SDK credentials when `lark.hasCredentials` is `true`. Use `lark.ready` to check whether the listener is ready.

`meegle.nextPollAt` is an RFC 3339 timestamp. It is omitted when polling is disabled. A manual sync refreshes the deadline immediately and the full interval starts again when a sync finishes. Changing the interval resets the deadline and publishes a new SSE snapshot.

### `GET /api/bugs/overview` and `GET /api/bugs/snapshot`

Both routes return the same snapshot. The t3code `JtaoBugTriageReactor` processes queued personal cards.

The `BugOverviewSnapshot` includes an optional `resolveFieldsByProject` map. Each key is a `meegleProjectKey` and each value is the cached pair of required root cause and solution fields for `RESOLVED`. Fetch issue-specific requirements before submitting. A missing key means there is no usable cache entry.

Overview and SSE snapshots read SQLite without running Meegle. They reuse the last authentication result from `GET /api/health`. Before the first health check, `health.meegle.authenticated` defaults to `false`.

Each card exposes `meegleStoryId`, `meegleStoryName` and the local mapping's `projectId`. Meegle's linked story takes precedence. The bridge matches its ID and space key together and keeps the story details even if no local mapping exists. Without a link, a unique active story bound to the source chat supplies the mapping. Ambiguous and unbound reports keep empty attribution fields. A later sync can fill them in once the report has a Meegle work item and linked story.

```json
{
  "generatedAt": "2026-12-10T14:00:00Z",
  "health": { "...": "..." },
  "counts": {
    "total": 0,
    "assistOnly": 0,
    "triaging": 0,
    "fixing": 0,
    "needsHuman": 0,
    "outOfScope": 0,
    "pendingVerify": 0,
    "resolved": 0
  },
  "projects": [
    {
      "id": "proj-1",
      "name": "Example Frontend",
      "meegleProjectKey": "example_key",
      "meegleStoryId": "42",
      "meegleStoryName": "Checkout",
      "feishuChatIds": ["oc_xxx"],
      "workspaceRoot": "/abs/path/to/repo",
      "repoRole": "frontend",
      "ownedPaths": ["src/", "apps/web/"],
      "apiClientPaths": ["src/api/", "src/services/"],
      "deliveryMode": "merge_and_push",
      "meegleBugType": "issue",
      "enabled": true
    }
  ],
  "cards": [
    {
      "id": "bug_xxx",
      "sourceType": "lark_im",
      "sourceChatId": "oc_xxx",
      "sourceMessageId": "om_xxx",
      "meegleProjectKey": "example_key",
      "meegleStoryId": "42",
      "meegleStoryName": "Checkout",
      "projectId": "proj-1",
      "meegleWorkItemId": "123456",
      "meegleUrl": "https://project.feishu.cn/...",
      "title": "Button alignment broken",
      "description": "...",
      "reporter": "ou_xxx",
      "assistOnly": false,
      "currentOperatorNames": [],
      "columnStatus": "triaging",
      "boundaryVerdict": "frontend_local",
      "boundaryReason": "...",
      "triageSummary": "...",
      "evidenceRefs": ["file:src/App.tsx:42"],
      "handoffDraft": "",
      "decisionQuestions": [],
      "verifyGuide": "",
      "rootCauseDraft": "",
      "solutionDraft": "",
      "rootCauseFinal": "",
      "solutionFinal": "",
      "externalSyncStatus": "not_synced",
      "externalSyncError": "",
      "workspaceRoot": "/abs/path/to/repo",
      "linkedThreads": [
        {
          "bugId": "bug_xxx",
          "environmentId": "local",
          "threadId": "thread-1",
          "projectId": "proj-1",
          "title": "Investigate button alignment",
          "createdAt": "2026-12-10T14:00:00Z",
          "updatedAt": "2026-12-10T14:00:00Z"
        }
      ],
      "linkedWorkItems": [
        {
          "workspacePath": "/abs/path/to/repo",
          "workItemId": "fix-bug-123",
          "title": "...",
          "state": "running",
          "branch": "",
          "commitHash": ""
        }
      ],
      "createdAt": "2026-12-10T14:00:00Z",
      "updatedAt": "2026-12-10T14:00:00Z"
    }
  ]
}
```

Valid enums:
- `sourceType`: `"lark_im" | "meegle" | "manual"`
- `repoRole`: `"frontend" | "backend" | "fullstack"`
- `deliveryMode`: `"merge_and_push" | "local_only"`
- `columnStatus`: `"triaging" | "fixing" | "needs_human" | "out_of_scope" | "pending_verify" | "resolved"`
- `boundaryVerdict`: `"frontend_local" | "out_of_scope_backend" | "needs_human" | "unknown"`
- `externalSyncStatus`: `"not_synced" | "syncing" | "synced" | "sync_failed"`

### Assistance cards (可协助)

The overview, sync snapshot, SSE snapshot and detail card share these fields.

- `assistOnly: boolean` defaults to false for existing databases. Render true cards in a separate 可协助 section **before** grouping the remaining cards by `columnStatus`. Ignore the stored workflow column for these cards. `counts.assistOnly` counts this section, `counts.total` includes it, and all six personal counts exclude it.
- `currentOperatorNames: string[]` contains available display names from `current_status_operator` in upstream order. Render an empty array as unknown. Never infer ownership from names, reporter or role members.
- Keep the detail view, `refresh=1`, cached images and upstream link available. Users can link and unlink T3 threads. The server rejects moves, re-triage, dispatch, resolution and work-item link changes with HTTP 400. Recording findings preserves the assistance card’s column.
- Replace the board on each snapshot and key cards by `id`. If any current operator matches the signed-in Meegle user by key or email, the same card enters personal triage once. A terminal assistance card disappears from the board and stays read-only in storage. A reopened issue reuses its ID.

### `GET /api/bugs/events`

Server-Sent Events (`text/event-stream`) emitting:
- `event: snapshot` with JSON-encoded `BugOverviewSnapshot` whenever state changes (and initial snapshot on connect)
- `: keepalive` comment every 20 seconds

### `POST /api/bugs/sync`
Request: `{ "projectId"?: string }`
Syncs one specified enabled project or all active projects and returns the summary and snapshot. Polling and full sync skip archived mappings, including follow-up status checks. An explicit `projectId` retains the personal-only archived sync. Assistance uses enabled, unarchived mappings only. Story bindings query the exact story name and check its ID when configured. Only explicit space mappings without a story cover a whole project. Empty or disabled configurations trigger no discovery.

Only `serve` starts a poller. The HTTP bridge, CLI, MCP and owner commands serialize imports for the same board using an empty SQLite lock file adjacent to the database (`<database>.sync.lock`). While polling is enabled, the service checks the lock file's modification time every 100 ms for resets from other processes. It also checks the shared sync audit when refreshing snapshots and before running a scheduled import.

When Meegle marks an issue as resolved, closed or terminated, sync moves its existing local card to `resolved` and preserves both confirmed values. Historical resolved cards may expose `resolutionReasonFinal` for display only. Migration leaves all four new values empty on those cards. Sync skips terminal issues without a local card and leaves ongoing resolutions alone. When the query omits an open card, for example after reassignment to QA, the bridge checks its status by work item ID. A non-retryable `WorkItemNotFound` from that lookup automatically resolves the local card. A missing row alone, a retryable error, an authentication failure or a timeout cannot establish resolution. A failed query or incomplete page suppresses omission checks in that space until the next successful sync. The bridge skips spaces outside the current mappings.

For personal cards, when the query returns a previously resolved bug in an open state, sync clears both final values and triages it again. A failed sync retains the values while the issue is still open, unless the upstream state explicitly indicates a reopen. For open issues without a workspace, the bridge can resolve a linked story with `repoResolverCommand` and match repositories under `workspaceRoots` or the local jtao registry. It saves the workspace and target branch without authorizing any Feishu chats. New and reopened personal cards enter `triaging` with an `unknown` verdict. Refreshes preserve completed thread findings.

### `POST /api/bugs/triage`
Send `{"bugId":"..."}` to reset a mutable personal card to `triaging` and `unknown`. The CLI equivalent is `jtao-bridge bug triage BUG_ID`.

### `POST /api/bugs/triage-result`

The T3 thread records findings through `bug_record_triage` or this endpoint. Supply `bugId` and `boundaryVerdict`, with optional `triageSummary`, `boundaryReason`, `evidenceRefs`, `matchedRepos`, `handoffDraft`, `rootCauseDraft`, `solutionDraft`, `decisionQuestions` and `columnStatus`. The bridge stores `in_scope_frontend` as `frontend_local`. By default, `out_of_scope_backend` moves an open personal card to `out_of_scope` and other verdicts move it to `needs_human`. Explicit `columnStatus: "resolved"` is rejected. Resolved cards keep their column unless explicitly reopened. The CLI accepts `--root-cause-draft` and `--solution-draft` on `bug record-triage`. Recording results starts no fix and writes nothing to Meegle.

### `POST /api/bugs/dispatch-fix`
Request: `{ "bugId": string, "workspaceRoot"?: string, "objectiveOverride"?: string, "deliveryMode"?: string }`
Creates and launches a `jtao` Solo WorkItem via `jtao` CLI (`jtao work create` + `jtao solo run`), links it to the bug card, and transitions `columnStatus` to `"fixing"`.

Manual binding and automatic discovery default an empty project `deliveryMode` to `merge_and_push`. Rebinding preserves explicit settings, including `local_only`. A dispatch request can override the project mode for that fix.

By default, bug fix work items follow the normal `merge_and_push` delivery workflow. Once all linked work items pass their completion checks, the bug board moves the card to `pending_verify` for human review. Completed handoff summaries supply `solutionDraft`, while retest steps populate `verifyGuide` and the existing `rootCauseDraft` is preserved. The bridge resolves the issue in Meegle only after a human confirms the resolution.

### Link existing T3 threads and jtao work items

Each card can reference multiple threads and work items. A thread or work item can belong to multiple cards. The overview, detail, SSE snapshots and `bug show` always include `linkedThreads` and `linkedWorkItems` on each card, using `[]` for an empty collection.

| POST route | Required JSON fields | Optional JSON fields |
| --- | --- | --- |
| `/api/bugs/threads/link` | `bugId`, `environmentId`, `threadId` | `projectId`, `title` |
| `/api/bugs/threads/unlink` | `bugId`, `environmentId`, `threadId` | None |
| `/api/bugs/workitems/link` | `bugId`, `workspacePath`, `workItemId` | `title`, `state`, `branch`, `commitHash` |
| `/api/bugs/workitems/unlink` | `bugId`, `workspacePath`, `workItemId` | None |

All fields are strings. Use the local card ID for `bugId`. The required fields identify a single association. Linking again updates only nonempty metadata and preserves the original creation time. Unlinking removes just that association. Each successful request returns the updated card and triggers an SSE refresh. Missing or blank required fields return HTTP 400. A missing card or an unlink request for a missing association returns HTTP 404.

Linking an active Solo item moves an eligible personal card from `triaging` or `needs_human` to `fixing`. If `state` is omitted, the bridge attempts a status lookup. During reconciliation, `merge_pending` moves a fixing card to `needs_human` for integration review. The link retains the pending state.

After creating a jtao work item, an agent can call the MCP tool `bug_link_workitem` with the same fields as the work item link route, or run the CLI once per work item.

```sh
jtao-bridge bug link-workitem --bug-id bug_xxx --workspace /abs/path/to/repo --work-item-id fix-bug-123 --title "Fix button alignment"
```

### `POST /api/bugs/move`
Request: `{ "bugId": string, "targetColumn": string, "note"?: string }`
Moves a card manually between non-terminal columns (`"triaging" | "fixing" | "needs_human" | "out_of_scope" | "pending_verify"`).
Direct move to `"resolved"` MUST be rejected with HTTP 400; callers MUST use `POST /api/bugs/resolve`.

Entering `fixing` through a move or dispatch attempts the linked Meegle item's `IN PROGRESS` transition and then posts `已接手处理中`. An item already in progress receives no duplicate comment. The bridge audits the result as `transition_meegle_in_progress`. Failures appear in `externalSyncError` and leave local fixing in place.

### `GET /api/bugs/detail?bugId=<id>`

Returns `{ "ok": true, "card": BugCardRecord, "detail"?: BugMeegleDetail, "detailError"?: string }` for a local card ID. The card includes its linked threads and work items. For a linked Meegle issue, `detail` includes the current status, people, story, description, images, display fields and comments. If the upstream read fails, the bridge still returns HTTP 200 with the local card and `detailError`. An unlinked card needs no upstream read.

### `GET /api/bugs/image?bugId=<id>&index=<n>`

Streams a screenshot for a local card linked to Meegle. The zero-based index follows the first occurrence of each HTTP(S) image URL in the stored description. If the index is missing there, the bridge checks the live detail at the same index. A caller-supplied `url` or an invalid index returns HTTP 400. A missing card or screenshot returns HTTP 404.

The bridge caches images up to 10 MiB each under `bug-images/<sanitizedBugID>/img-<index>` beside the database. It checks the bytes for PNG, JPEG, GIF, WebP, AVIF or BMP and sends `X-Content-Type-Options: nosniff` and `Cache-Control: private, max-age=300`. Unsupported formats return HTTP 415. Failed, empty or oversized downloads return HTTP 502.

### `GET /api/bugs/resolve-fields?bugId=<id>`

Returns `{ "ok": true, "bugId": string, "targetStateKey": "RESOLVED", "targetStateName": "已解决", "fields": BugResolveFieldSpec[], "cached"?: true }`. Each unfinished field includes `fieldKey`, `fieldName`, `fieldType`, `required`, `currentValue` and `options`. Each option has an `id`, a `label` and nested `children`. Cards without a linked issue return `fields: []`.

The versioned SQLite cache stores only the two project-wide multi-text fields identified by name or semantic key. Older entries are ignored. A hit returns `"cached": true`. The bridge always checks the linked issue for unfinished requirements, including category options. Current values and issue-specific requirements stay out of the shared cache. Append `&refresh=1` or `&refresh=true` to force a fresh lookup. An upstream failure returns HTTP 502 and preserves the previous cache entry. A state transition that reports `ErrFieldRequired` invalidates that entry so the next lookup fetches fresh fields.

### `POST /api/bugs/resolve`

Send `{ "bugId": string, "rootCause": string, "solution": string, "transitionId"?: string, "fields"?: { "fieldKey": string, "fieldValue": string }[], "replyInChat": boolean }`.
Both texts must be nonblank after trimming. The equivalent CLI command is `jtao-bridge bug resolve BUG_ID --root-cause "Cause" --solution "Fix" --field field_e11588=OPTION_ID --yes`. Repeat `--field KEY=VALUE` for other required fields. MCP can record drafts only.

The board uses this human-confirmed action from any open column. A resolved card accepts a new attempt only when `externalSyncStatus` is `sync_failed`. Each retry requires fresh confirmation and runs the resolution steps again. Resolving a card leaves any running Solo job active.

1. Mints a single-use `HumanApprovalToken` inside the request handler.
2. When `transitionId` is omitted, looks up the unique `RESOLVED` or `已解决` transition. If no match is available the local card stays unchanged. For an already resolved item the state transition is skipped. Explicit state IDs and `node:<ID>` confirmations are supported.
3. Validates the additional unfinished fields and rejects duplicates or overrides of the semantic pair. One update supplies 缺陷产生原因 (for example `field_3329ac`), 解决方案 (`field_9d1ca1`) and any additional requirements such as 问题归类 (`field_e11588`). Only a successful update permits transition. The subsequent comment and optional reply label the two values separately. A comment failure is recorded on the card and in the audit log without preventing resolution or a requested reply.
4. Sends a Feishu chat reply ONLY if `replyInChat === true`.
5. Updates the card to `columnStatus = "resolved"`, records `rootCauseFinal`, `solutionFinal` and `externalSyncStatus` (`"synced"` or `"sync_failed"` with `externalSyncError`).

### `GET /api/bugs/config` & `POST /api/bugs/config`
Reads or updates `~/.jtao-bridge/config.json`, including `ownerOpenId`, `allowedChatIds`, `channelMode`, `projects`, `botEnabled`, `repoResolverCommand` and `workspaceRoots`. Omitted fields in a POST keep their existing values. Older config files use the following defaults.

| Optional field | Default | Behavior |
| --- | --- | --- |
| `meeglePollIntervalMinutes` | `20` | `serve` waits this many minutes before the first sync and after each manual or scheduled sync. Accepts 0–1440. Set to 0 to disable automatic polling while keeping manual sync available. |
| `groupChatMuted` | `true` | Ignores group reports and records the results of owner commands locally without replying in the group. |

### `POST /api/bugs/projects/archive`

Send `{"projectId":"proj-1","archived":true}` to archive a mapping or use `false` to restore it. The response is the updated project config. The same optional `archived` flag is accepted on each project in `POST /api/bugs/config`. It defaults to false and is omitted when false.

The CLI equivalent is `jtao-bridge project archive --project-id <id>` with `--restore` to restore. MCP exposes `bug_project_archive` with the same `projectId` and `archived` fields as HTTP. Restoring re-enables disabled Meegle projects. Repeating an unchanged archive or restore skips the write and notification.

Manual `/bind` and HTTP binding enable and unarchive the story. Automatic discovery skips disabled or archived stories. Only enabled, unarchived mappings contribute chats to the group report allowlist. `/unbind` archives stories losing their last chat and reports their IDs in `archivedProjectIds`. Stories with other chats stay active. Unbinding by project ID removes all chats, disables the project and archives it.

Project writes record `updatedAt` in UTC RFC3339Nano format. Config submissions preserve timestamps for unchanged projects, ignoring the derived `storyWorkspaceRoot`. The overview stream checks config file modification time and size every second to pick up CLI and MCP writes.

Changes refresh the overview stream. The mapping, chat bindings and historical cards remain available. Missing or invalid fields return HTTP 400 and an unknown project ID returns HTTP 404.

### `POST /api/bot/toggle`
Request: `{ "enabled": boolean }`
Starts or stops the live event listener and persists `botEnabled`.

### `POST /api/bot/register/start`

Accepts optional `name`, `desc`, `brand` (`"feishu"` or `"lark"`, default `"feishu"`), and `timeout` (a positive Go duration string, default `"10m"`). An empty request uses all defaults. Returns HTTP 202 with the current registration status. If the QR URL is ready, the response includes it. HTTP 409 indicates a registration is already in progress.

### `GET /api/bot/register/status`

Returns HTTP 200 with the latest registration status for this bridge process. Poll until `status` is `"completed"` or `"failed"`.

| `status` | Additional fields |
| --- | --- |
| `idle` | |
| `starting` | |
| `pending` | `qrUrl`, `expiresIn` in seconds from QR issuance |
| `completed` | `appId`, `ownerOpenId`, `tenantBrand` |
| `failed` | `error` |

The poll continues after the start request ends. On confirmation, the bridge saves the credentials, sets `channelMode` to `sdk_ws`, sets `ownerOpenId` to the authorizing user's Open ID, and enables the bot. The server then starts or restarts the SDK listener. The app secret is stored in the credentials file.

## 4. Thread triage and dispatch verification

The bridge queues inbound bug reports and Meegle imports in SQLite. The t3code reactor uses snapshots to find eligible cards and runs the investigation in a T3 thread. The bridge stores the returned findings and thread links.

Explicit fix dispatch requires a mapped frontend workspace, a `frontend_local` verdict and evidence. When the request switches workspaces, the bridge uses `internal/boundary` to verify the new target independently. This dispatch safeguard can run read-only Codex verification scoped to the selected repository. Evidence from another checkout cannot authorize the switch.

## 5. Four Hard Security Gates (`internal/gateway`)

1. **Allowlist + `@me` Gate** accepts direct messages only from `ownerOpenId`. The owner can use `/bind`, `/unbind`, `/sync` and `/status` in groups even when muted. With mute disabled, group reports require an allowlisted chat and a mention of the owner or a mention by the owner. Rejected events never enter the triage queue.
2. **Idempotent Deduplication Gate**: Unique index on `(channel, idempotency_key)` in `bot_events` prevents duplicate cards on reconnect.
3. **Single-Purpose `bug_specialist` Lock**: No general chat fallback; non-bug chatter is silently recorded as `ignored` with zero reply.
4. **Physical Outbound Write Guard** requires a `HumanApprovalToken` from `POST /api/bugs/resolve` or `jtao-bridge bug resolve --yes` for resolution writes and optional Feishu replies. Entering `fixing` grants a separate system token for one discovered `IN PROGRESS` transition and one fixed start comment on the exact linked item. Owner commands separately authorize one reply to the command message. Background imports make no external writes.

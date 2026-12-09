# Myriagent Go port: Wave 2 plan

Planner run on 2026-12-10, read-only. Every line count below comes from `wc -l` on the repo at HEAD `04583a5`.
Go size estimates are judgment calls. The basis for them is explained in section 0.3.

---

## 0. Facts that shape the whole plan (read this first)

### 0.1 The Go sync protocol is not the C# protocol

The Go agent and the Go hub talk over their **own simplified device protocol**. The C# wire is a SignalR outbox/PublishBatch with durable events.
The Go wire is a JSON call/msg channel defined in `internal/syncproto/messages.go`:
- device to hub calls: `Hello`, `Prove`, `Manifest`, `Conversations`, `ConvSync`, `State`, `CommandResult`, `CommandOutput`
- hub to device messages: `Command`, `Notice`

`internal/agent/sync_publish.go` says so directly: "Go 版自己的對帳，取代 C# 的 outbox／PublishBatch".
So the C# files are the **behavior spec**: rules, limits, wording, edge cases. They are **not** a wire spec.
Each wave 2 package adds new methods to the Go channel, such as `StatsPublish`/`StatsUpdate`, `TokensPublish`/`TokensUpdate`, `CollabCmd`/`CollabUpdate`, `PeerCmd`/`PeerReply`, `MediaRequest`.
Where it can, it keeps the C# names and payload shapes from `docs/sync-protocol.md` section 14.
It does not port the C# event-log/outbox machinery. Workers must be told this explicitly, or they will try to port `SyncEngine.*` wholesale.

### 0.2 There are no extension seams yet on the sync side

The agent hub already has good seams: `registerCommand`, `registerInitField`, `registerStartHook`, `registerFlushHook`, `registerTurnEndHook`, `registerConvEvent`, `registerShutdownHook`, `registerSettingHook`, `registerLocalOp`, `registerAfterInit`.
The sync and hub code has none:

| Hard-coded spot | File:line | Effect on wave 2 |
|---|---|---|
| Device-to-hub method switch | `internal/hubserver/devicehub.go:130-181` | every new hub method edits this switch |
| Browser command switch | `internal/hubserver/commands.go:32-104` | every hub-handled command (`collab*`, `deviceLayout` routing, ...) edits it |
| HTTP routes | `internal/hubserver/server.go:79-104` | media, uploads and device endpoints all edit it |
| Schema | `internal/hubserver/store.go:24-48` (`schemaVersion = 1`, one `schema` slice) | new tables from collab, LA, tokens, schedules and media all edit it |
| Catalog | `internal/syncproto/catalog.go:58-84`: one map literal, field kinds `fString…fAccount` only | new kinds are needed: bool, deviceId, requestId, uploads, logicalAccountId, sized text, nullable enum |
| Output whitelist | `internal/syncproto/messages.go:165-174` `OutputAllowed` is a switch | every Device/Owner command with outputs edits it |
| Hub-to-device message switch | `internal/agent/sync_conn.go:38-47` | every hub-to-device message edits it |
| Remote executor | `internal/agent/sync_remote.go:117-289`. RouteDevice commands **must carry an `accountId` or they are rejected** (`:204-207`), and execution is `h.handle(view,msg)` with a conversation id forced in | `deviceBrowse`, `deviceLayout`, `scheduleAction`, `accountLoginDevice` and the rest cannot pass |
| Item serialization to hub | `internal/agent/sync_publish.go:125-156` `syncWireItem` | media URL rewrite and policy filtering need a hook |
| Conversation delete | `internal/agent/commands.go:342-355` `deleteConversation` does `os.RemoveAll` | trash needs a hook or a one-line change |

**So wave 2 must start with a small "seams" package (W2-0)**, done by one engineer, before the parallel batch begins.

### 0.3 How big is a Go port compared with its C#?

Stage A comparison:
- C#: `src/Myriagent/Sync` 31,706, `src/MyriagentHub/Realtime` 11,823, `src/MyriagentHub/Sync` 11,207 lines.
- Go: agent `sync_*.go` about 1,700 non-test lines, `internal/hubserver` about 5,000, `internal/syncproto` about 1,800.

So sync and hub plumbing has landed at roughly **15–30 %** of the C# volume, because the Go protocol is simpler and there is no SignalR, EF or outbox.
Local, behavior-heavy logic, such as the hot-update policy table, account switching and the trash, ports at about **40–60 %**.
The estimates below use those ratios.
Sizes: **S** is under 500 Go lines including tests. **M** is 500–1,500. **L** is over 1,500.

### 0.4 Other facts checked in code

- `accountQuotaExhausted` (`internal/agent/accountmgr.go:493`) is **defined but never called**. No provider emits "quota exhausted" yet. `quotawait.go:13` says the trigger belongs to the account-switch work.
- `clihotupdate.go` (31 lines) makes `cliApplyNow`, `cliContinue` and `cliCancelUpdate` no-ops. `climgr.go:460-463` **refuses** to update a CLI while any of its conversations is running, for automatic updates or the npm route.
- Logical accounts today are synthetic: `syncproto.LogicalAccountID(deviceID, localID)` (`ids.go:139`) makes one `la_` per (device, local account). There is no `identityKey`, no claim and no merging. `Account` (`accounts.go:29-47`) has no logical-id field.
- The desktop gets no device roster from the hub: `sync_state.go:93` and `schedules.go:925` both send `"devices": []`. `sysstatus.go:136` sends only this machine's `deviceStats`.
- The Go agent's web bridge (`internal/agent/bridge.js`, 72 lines) has **no `postMessageWithAdditionalObjects`**, so `postWithFiles` returns false (`web/transport.js:40-50`).
  As a result, desktop `peerUpload` fails with "這個檔案不在磁碟上" (`web/devicefiles.js:745-749`), and drag-and-drop `addFiles` hits its fallback too (`web/composer.js:1911`).
- There are no desktop replicas in Go (the desktop showing other machines' conversations). `peerUpload {conversationId}` and `peerFileSave` exist **only for replicas** (`AgentHub.PeerUploads.cs:43-45`, `AgentHub.PeerFiles.cs` header).
  `peerUpload {deviceId}` with no conversation is the xfer upload path, and that one is in scope.
- Folder and file pickers already use `osascript`/`zenity` (`commands.go:437-445`, `attachcmds.go:390-454`), so `xferPickFolder` does **not** need the Swift shell.
- The hub uses SQLite through `modernc.org/sqlite` and makes schema changes with `CREATE TABLE IF NOT EXISTS`. `migrate()` refuses a DB whose schema number is newer than the program's.
- Test harness: `internal/agent/sync_e2e_test.go` runs a real in-process hub (`hubserver.Local`, 127.0.0.1, self-signed) with a fake Claude CLI. Every wave 2 package should add an e2e case there or in its own `*_e2e_test.go`.

---

## 1. Work packages

The package ids are used in the graph in section 2.
"Touches" means existing shared files the package must edit. "Creates" means new files it owns.
All agent files are in `internal/agent/`, all hub files in `internal/hubserver/`, all protocol files in `internal/syncproto/`.

### W2-0 Seams (prerequisite; one engineer; S, about 450 lines including tests)

**Goal:** add registration functions so that every later package only creates new files. Behavior must not change; the existing tests must stay green.

| Layer | Add | Edits |
|---|---|---|
| syncproto | new field kinds: `fBool`, `fDeviceID`, `fRequestID`, `fUploads` (`[{uploadId,name,size,sha256}]` per `UploadIdRules`), `fLogicalAccount`, `fTextN(max)`, nullable enum. Also `RegisterCommand(name, CommandSpec)` (or let package-internal `init()` write `catalog[...]`), `RegisterOutputs(cmd, types...)` to replace the `OutputAllowed` switch, and a feature registry `RegisterFeature("xfer1")` used by both Hello sides | `catalog.go`, `messages.go` |
| agent / sync | `registerSyncMsg(method, func(s *syncer, conn *syncConn, data json.RawMessage))`, called from `HandleMsg`. `registerSyncOnline(func(ctx, s, conn) error)` runs in the connection goroutine after handshake and after the first `sendList`/`sendState`, for initial publishes. `registerRemoteExec(name, facts func(h, cmd) TierFacts, run func(r *syncRemote, cid string, cmd map[string]any, view *View) (code, msg string))`: RouteDevice commands with a registered executor skip the "must have accountId" rule. `registerWireItemHook(func(s, c, m map[string]any))`, applied inside `syncWireItem`. `registerPublishFilter(func(h, c) (send, metaOnly bool))` for conversation sync policy. `syncLogicalIDOf(s, localAccountID) string`: an indirection that returns today's derived id, which W2-LA replaces internally | `sync_conn.go`, `sync_remote.go`, `sync_publish.go`, `sync_state.go` |
| agent / hub | `registerDeleteHook(func(h, c) (handled bool))`, used by `deleteConversation` before `RemoveAll`. `registerCommandInterceptor(func(h, v, msg) bool)` runs before dispatch, so that commands with a foreign `deviceId` can go to `PeerCmd` | `commands.go` |
| hubserver | `registerBrowserCmd(name, func(g, bc, cid, cmd) cmdResult)`, consulted before the catalog fallback. `registerDeviceCall(method, func(g, c *deviceConn, data) (any, error))`. `registerRoute(pattern, func(s *Server) http.HandlerFunc)`. `registerSchema(stmts ...string)`. `registerBrowserInit(key, func(g, bc) any)`. `registerProvenHook` / `registerGoneHook(func(g, c))`. `registerGatewayTick(func(g, now))`. `registerOutputRewriter(cmd, func(g, deviceID, msg) (msg, ok))`, used in `commandOutput` | `devicehub.go`, `commands.go`, `server.go`, `store.go`, `gateway.go`, `browser.go` |

Schema policy, decided in W2-0 and written in PLAN.md:
- packages only add `CREATE TABLE/INDEX IF NOT EXISTS`;
- W2-0 bumps `schemaVersion` to 2 once;
- nobody else touches it in wave 2.
This avoids every package fighting over the number. One cost: a rolled-back old binary refuses the DB ("比這一版的程式新"). That is already the current behavior.

C# spec: none (refactor). Depends on: nothing. **Everything else depends on W2-0** except W2-HOT and W2-SWITCH.

---

### W2-TRASH Sync trash, restore, conversation policy, remote audit (M, about 700)

- **Web commands:** `syncListTrash`, `syncRestoreTrash`, `syncSetConversationPolicy`, `syncLoadRemoteAudit`, `syncExportRemoteAudit`
- **Host to web:** `trash`, `remoteAudit`, `remoteAuditExport`, `toast`. Also `Header`/summary policy fields if web-protocol lists them (check `syncSetConversationPolicy` in web-protocol section 2).
- **Device to hub:** none new. Policy is applied locally through `registerPublishFilter`: `metadata` sends title and status only, `localOnly` sends nothing.
- **C# spec (1,108 lines):** `Sync/SyncCoordinator.LocalView.cs` 227, `Hub/AgentHub.LocalSyncView.cs` 81, `Sync/LocalSyncViewRules.cs` 228, `Hub/ConversationTrash.cs` 451, `Hub/ConversationTrashRules.cs` 14, `Sync/ConversationDeletionRules.cs` 19, `Sync/ConversationPolicyCommandRules.cs` 49, `Hub/ReplicaCommandRules.cs` 39 (only the policy part).
- **Creates:** `trash.go`, `trash_test.go`, `syncpolicy.go`, `syncaudit.go` (audit pagination and export over the existing `sync/remote-audit.log` written by `sync_remote.go:82`), with tests.
- **Touches:** nothing beyond the W2-0 hooks (`registerDeleteHook`, `registerPublishFilter`). The policy is stored in conversation meta. **It needs one field in `Meta` in `types.go` or `conv.go`**, or a side file `sync/policies.json`. Prefer the side file: no shared edit.
- **Depends on:** W2-0.
- **Note:** the trash must work while unpaired (web-protocol: "配對與否都可以"). It must also keep the Go delete semantics that `stopPrograms` relies on (`commands.go:113-118`).

### W2-STATS Device status (stat1) and device roster to the desktop (M, about 650)

- **Web commands:** `monitor` (exists locally; on the hub it now subscribes the browser)
- **Host to web:** `deviceStats` (all online devices plus `hub`), `devices` (desktop roster; today it is always `[]`)
- **Device to hub:** `StatsPublish {stats, watch}` returning `{watched}`
- **Hub to device:** `StatsUpdate {devices:[{deviceId,seq,ageMs,stats}], hub?}`, plus a new roster message `DevicesUpdate` (Go-specific; C# gets it from the catalog/trust roster in sync-protocol section 7.1)
- **C# spec (1,514 lines):**
  - device side: `Sync/SyncCoordinator.Stats.cs` 57, `Sync/SyncEngine.Stats.cs` 200
  - hub side: `MyriagentHub/Realtime/DeviceHub.Stats.cs` 28, `BrowserGateway.Stats.cs` 65, `BrowserConnection.Stats.cs` 55, `DeviceStatsBoard.cs` 181, `DeviceStatsFanout.cs` 165, `HubStatsSampler.cs` 80, `StatsRegistration.cs` 24
  - protocol: `Myriagent.Protocol/Sync/DeviceStatsMessages.cs` 70, `DeviceStatsRules.cs` 291, `DeviceStatsSampler.cs` 233 (Windows sampler, which Go replaces with `internal/sysstat`), `DeviceStatsSampleRules.cs` 65
- **Creates:** `syncproto/stats.go` (shapes and `DeviceStatsRules` limits, with an `xfers` field reserved for W2-XFER), `agent/sync_stats.go`, `agent/sync_roster.go`, `hubserver/stats.go` (board, fanout and host sampler using `internal/sysstat`), with tests.
- **Touches:** `agent/sysstatus.go`, where `deviceStatsView` must merge remote devices (line 136). Nothing else.
- **Depends on:** W2-0.

### W2-TOKSCHED Tokens (tok1/tok2) and schedules (sched1, timed1, remote schedule actions) (M, about 1,100)

- **Web commands, remote with `deviceId`:** `scheduleAction` (run/stop/enable/disable only), `scheduleAgent`, `timedSave`, `timedAction`. The local versions already exist (`schedules.go`, `timed.go`).
- **Host to web:** `tokens` (with `here`, plus `scope:"all"` on the hub), `schedules` (with `devices[]`)
- **Device to hub:** `TokensPublish {full, rows}`, `SchedulesPublish {snapshot}`
- **Hub to device:** `TokensUpdate {rows}`, `SchedulesUpdate {devices}`
- **C# spec, tokens (708):** `Sync/SyncCoordinator.Tokens.cs` 46, `Sync/SyncEngine.Tokens.cs` 206, `Sync/TokenViewRules.cs` 62, `MyriagentHub/Realtime/DeviceHub.Tokens.cs` 27, `MyriagentHub/Sync/TokenRegistration.cs` 22, `TokenTallies.cs` 65, `TokenTallyFanout.cs` 166, `Hub/AgentHub.Tokens.cs` 114; plus `Myriagent.Protocol/Sync/TokenTallyMessages.cs` 26, `TokenTallySyncRules.cs` 210.
- **C# spec, schedules:** `Sync/SyncCoordinator.Schedules.cs` 28, `Sync/SyncEngine.Schedules.cs` 177, `MyriagentHub/Realtime/DeviceHub.Schedules.cs` 25, `MyriagentHub/Sync/DeviceScheduleStore.cs` 53, `ScheduleFanout.cs` 145, `ScheduleRegistration.cs` 22, `Hub/AgentHub.ScheduleRemote.cs` 206, `Myriagent.Protocol/Sync/ScheduleSyncMessages.cs` 184, `Myriagent.Protocol/Schedules/ScheduleRedactRules.cs` 41. Most of `Myriagent.Protocol/Schedules/*` (2,145 lines) is already ported in `internal/schedules`.
- **Creates:** `syncproto/tokens.go`, `syncproto/schedsync.go`, `syncproto/catalog_sched.go` (four Device commands: tier 2 for `scheduleAction`, `timedSave` and `timedAction`; tier 1 for `scheduleAgent`), `agent/sync_tokens.go`, `agent/sync_schedules.go`, `agent/schedremote.go`, `hubserver/tokens.go`, `hubserver/schedules.go`, with tests.
- **Touches:** `agent/tokens.go` (a decorate hook for `here` and other machines), `agent/schedules.go:925` (`devices` from the hub snapshot), `hubserver/gateway.go` `accountViews` (token totals). Coordinate that last one with W2-LA: TOKSCHED adds a call only, LA owns the function.
- **Depends on:** W2-0. Soft dependency on W2-LA: rows are keyed by `logicalAccountId`; use `syncLogicalIDOf`, so LA can change the mapping without touching this package.

### W2-LA Logical accounts and catalog (L, about 1,600)

- **Web commands:** `accountAdd {logicalAccountId}` (claim), `accountRemove` on a linked account (removes the local account and link only; it later returns as `remoteOnly`), `accountReorder` in browser mode (directory order). Hub "從目錄刪除" if present in web-protocol.
- **Host to web:** `accounts` (AccountView `logicalId`, `remoteOnly`, `devices[]` matrix, status `identity mismatch` from `identityOk:false`, `otherSessions`, shared `usage`), `devices`.
- **Device to hub:** extend `State` (or add a `Links` call) with per-account `identityKey` (`claude:{org}:{email}`, `codex:…`; sync-protocol 13.2 covers the unknown-org rules), the claimed `logicalAccountId`, `loginExpiresAt` (Claude `.credentials.json` `claudeAiOauth.refreshTokenExpiresAt`, read without reading tokens), `sessions`, and usage snapshot plus poll result.
- **Hub to device:** `Catalog {accounts:[{logicalId, provider, label, color, order, identityKey, links:[{deviceId, localAccountId, identityOk, loginExpiresAt, sessions}], usage}]}`, whole-replace. **Usage poll gate:** the hub elects one poller per logical account (C# `UsageCoordinator`, `UsagePollRateRules`) and tells the others to reuse.
- **C# spec (3,803 lines plus account parts):**
  - device side: `Sync/CatalogSync.cs` 438, `Sync/CatalogSyncRules.cs` 566, `Sync/UsagePollGate.cs` 22, `Sync/UsageSyncRules.cs` 257, `Hub/AgentHub.AccountDirectory.cs` 106
  - protocol: `Myriagent.Protocol/Sync/CatalogPayloads.cs` 237, `UsageWindowKeyRules.cs` 110
  - hub side: `MyriagentHub/Sync/Catalog.cs` 445, `CatalogRules.cs` 229, `AccountViewBuilder.cs` 267, `AccountViewRules.cs` 457, `AccountOrderRules.cs` 52, `AccountReorder.cs` 47, `UsageCoordinator.cs` 262, `UsageHistoryCache.cs` 97, `UsagePollRateRules.cs` 62, `UsagePollStats.cs` 35, `UsageRules.cs` 114
  - accounts: `Accounts/AccountIdentityRules.cs` 181, `Accounts/AccountDirectoryTypes.cs` 94, the `LogicalAccountId` parts of `Accounts/AccountManager.cs` (3,174 total; read only the claim/link/identity sections)
  - prose: sync-protocol sections 6.1–6.4, 12.5, 12.6 and 13
- **Creates:** `syncproto/catalog_accounts.go` (identity key rules, payload checks), `agent/sync_catalog.go`, `agent/accountlinks.go` (claims and links in **`sync/account-links.json`**, so `Account` in `accounts.go` is not edited), `agent/usagegate.go`, `hubserver/accounts_catalog.go` (tables `logical_accounts`, `account_links`, and the 6.1 matching order: existing link, then claim, then identityKey), with tests.
- **Touches (owner in wave 2):**
  - `hubserver/gateway.go`: `accountViews`, `localAccount` (lines 270-332)
  - `hubserver/drafts.go:62`
  - `hubserver/commands.go:244-245`, the account mapping in `forward`
  - `agent/accountmgr.go`: a usage-poll gate hook only
  - `agent/accountcmds.go`: `accountAdd` claim and `accountRemove` link semantics
  - `syncproto/ids.go`: keep `LogicalAccountID` for migration of existing ids
- **Depends on:** W2-0.
- **Migration risk:** existing derived `la_` ids must map onto the new catalog, so old conversations keep their `accountId` on the hub. Needs a decision; see section 4.

### W2-MEDIA Media core: uploads, relay, refs, thumbnails (L, about 1,800; can split as MEDIA-A and MEDIA-B)

- **Web commands handled by the hub:** HTTP `PUT /api/v1/uploads/{uploadId}` (E4). Remote Owner commands that consume uploads: `addUploaded`, `voiceMessage` (remote), `removeAttachment`; also `conversationCreate.uploads`.
- **Hub HTTP:** `GET /m/{key}`, `GET /t/{key}?s=`, `GET /f/{key}` (E1–E3). Device endpoints E5–E11 as needed.
- **Hub to device:** `MediaRequest {relayId, ref, purpose, range}`
- **Device to hub:** the relay body. The C# path is `PUT /api/v1/device/relay/{relayId}` (E7). Thumbnails go through `PUT /api/v1/device/thumbs/{ref}` (E8) and the missing list through E10. Uploaded files are fetched with `GET /api/v1/device/uploads/{id}`.
- **Agent:** issues refs (`{deviceId}-{ref}` keys) for item attachments and agent media. The local URLs `/media?path=…` (`files.go:39`) are rewritten to `/m/`/`/t/` in `syncWireItem` through `registerWireItemHook`. The local media server answers relays using the existing remote file guard, scope and policy rules (Off/paused: no media/file, thumbnails allowed).
- **C# spec (12,186 lines; the biggest area, and most of it is SignalR/EF/blob-store machinery the Go design can skip):**
  - read first: sync-protocol section 14.3 "媒體與檔案" (lines 778-820) and `Myriagent.Protocol/Media/*` 545 lines (`HttpRangeRules` 144, `MediaHeaderRules` 199, `MediaKeyRules` 43, `MediaRelayHeaders` 56, `MediaRelayRules` 67, `UploadIdRules` 16, `BlobIdRules` 20)
  - hub: `MyriagentHub/Media/` 5,579 (`MediaEndpoints` 528, `MediaRelay` 539, `MediaRefIndexer` 753, `BlobStore` 507, `UploadEndpoints` 121, `UploadRegistry` 139, `UploadRules` 104, `ThumbCache` 197, `ThumbEndpoints` 164, `MediaServeRules` 170, `MediaLookupRules` 151, `CommandOutputFileRules` 333, `CommandOutputRewriteRules` 200, ...)
  - device: `Sync/MediaServer.cs` 485, `Sync/MediaServerRules.cs` 285, `Sync/MediaRefIssuer.cs` 106, `Sync/MediaRefIssueRules.cs` 131, `Sync/LocalMediaResolver.cs` 264, `Sync/ThumbnailPublisher.cs` 294, `Sync/ThumbnailPublishRules.cs` 124, `Sync/GeneratedMediaCopier.cs` 122, `Sync/SyncEngine.Media*.cs` 963
  - **skip:** blob store and DLP item blobs (`ItemBlobRules`, `BlobUploader`, `ReplicaBlob*`, `ReplicaMedia*`, `MediaKeep*`: replica-only or outbox-only)
- **Recommended split:**
  - **MEDIA-A (M, about 700):** uploads E4, upload registry with 24 h expiry and the 1 GB cap, device fetch of an upload, catalog `addUploaded`, `removeAttachment` and `voiceMessage` (Owner, tier 1, `fUploads`), and the hub `TryVerify` before signing.
  - **MEDIA-B (L, about 1,100):** relay `MediaRequest` plus the E7 PUT stream (8 MB segments, Range handling, 20 per device and 64 total, 15 s first-byte timeout), `/m/`, `/t/`, `/f/`, refs table, URL rewrite, thumbnail push (E8) and pull (E10), headers and CSP, image fallback.
- **Creates:** `syncproto/media.go`, `hubserver/media_upload.go`, `hubserver/media_relay.go`, `hubserver/media_refs.go`, `hubserver/media_serve.go`, `agent/sync_media.go`, `agent/mediaref.go`, `agent/mediaserve.go`, with tests.
- **Touches:** none beyond W2-0 hooks (`registerRoute`, `registerSchema`, `registerSyncMsg`, `registerWireItemHook`, `registerOutputRewriter`, `registerRemoteExec`).
- **Depends on:** W2-0. **Decision needed on device HTTP auth** (section 4, Q3).

### W2-PEER Desktop-initiated remote commands (peer1) (M, about 700)

- **Purpose:** lets the desktop act like a browser through its device connection. Without it, nothing the desktop does against another machine works: `deviceLayout`, `deviceBrowse`/`deviceFetch`/`devicePut`/`deviceTree`/`deviceFetchMany`, remote `scheduleAction`, `deviceControl` on another machine, `timedSave` and so on.
- **Web commands:** any catalog command whose `deviceId` (or owner) is another machine. These are intercepted with `registerCommandInterceptor` and sent as `PeerCmd`.
- **Device to hub:** `PeerCmd {commandId, cmd}` returning `PeerCmdResult {accepted, commandId?, error?}`
- **Hub to device:** `PeerReply {commandId, message}`
- **Hub:** rate bucket (20/s, burst 50), self-target rejected as `invalid`, issuer `{kind:"device", label}`, replies to the originating device's newest proven connection.
- **Agent:** the remote gate must accept the `device` issuer kind. That is a change in `syncproto/envelope.go` issuer validation and in `sync_remote.go`. **PEER owns both.**
- **C# spec (about 900):** sync-protocol section 14.7; `MyriagentHub/Realtime/PeerCommandHandler.cs` 124, `DeviceHub.Peer.cs` 18, `MyriagentHub/Sync/PeerRules.cs` 107, `MyriagentHub/Sync/CommandRouter.PeerCreate.cs` 71 (only if peer create is in scope), `Sync/SyncCoordinator.Peer.cs` 65, `Sync/SyncEngine.Peer.cs` 139, `Hub/AgentHub.Peer.cs` 262, `Hub/PeerHubRules.cs` 91.
- **Creates:** `agent/sync_peer.go`, `hubserver/peer.go`, with tests.
- **Touches (owner):** `hubserver/commands.go` `issue`, `resultTo`, `commandResult`, `commandOutput` (origin abstraction: browser connection or device), `syncproto/envelope.go` (issuer kinds), `agent/sync_remote.go` (issuer acceptance). Coordinate with COLLAB, which adds the `collaborator` issuer kind in batch 2 on the same lines.
- **Depends on:** W2-0.

### W2-HOT Hot update coordinator, cut down (M, about 600; agent-only)

- **Web commands:** `cliApplyNow`, `cliContinue`, `cliCancelUpdate`
- **Host to web:** `Header.restart` (`state`, `from`, `to`, `detail`, `canApplyNow`, `canContinue`), notices with `noticeKind:"cliUpdate"`, `CliView.update` (phase).
- **C# spec:** `Hub/AgentHub.Restart.cs` **2,457**, `Hub/CliRestartRules.cs` 732, `Hub/ContinuationRules.cs` 164; for context `Hub/AgentHub.InterruptedTurns.cs` 592, `InterruptedTurnRules.cs` 102, `AgentHub.ContinueOffers.cs` 74, `ContinueOfferStore.cs` 144, `Cli/ICliUpdateParticipant.cs`. Plus the design contract named in the C# header: `docs/plans/2026-10-10-hot-restart-contract.md`, if present.
- **How big is a real Go port? Roughly 4,265 C# lines in total. A faithful port would be about 2,000 Go lines. A cut-down port is about 500–700, and I recommend the cut-down.**
  - **Why the C# is so big.** Most of `AgentHub.Restart.cs` is the update **barrier** (`BeginUpdateBarrier`, `CheckBarrier`, `StopDraining`, `FinishUpdateBarrier`, `CancelUpdateBarriers`; lines about 1,953–2,200), deferred sends during the barrier (`QueueSendDuringCliUpdate`, `DeferSend*`, `ResumeDeferredSends`; about 1,559–1,770), waves and outcome stats (`StartWave`, `RecordOutcome`, `CheckWave`), and mid-turn `RestartAsync` per provider, which leans on each session's `*.Detach.cs` (400–700 lines each).
  - **Why most of it can go.** The barrier exists because npm cannot replace files of a running `.exe` on **Windows** (`CliUpdateRules.cs:326`: "npm 換檔時檔案被占用（Windows 上執行中的 exe：EBUSY…）"). On macOS and Linux a running process keeps its unlinked inode, so the update can run while conversations run.
  - **Keep:**
    - (1) remove the "running conversations block the update" refusal in `climgr.go:460-463`;
    - (2) after a version change, mark conversations whose live process is on the old version;
    - (3) the policy table from `CliRestartRules.Decide`, reduced: no process means nothing; idle means close the process now (the next send uses the new version); running or waiting means close at the next turn end through `registerTurnEndHook`;
    - (4) `Header.restart` text and `canApplyNow`; `cliApplyNow` stops the turn, closes and auto-continues with a hidden turn (`startHiddenTurn` exists in `quotawait.go:152`) using the `ContinuationRules` text;
    - (5) `cliContinue` for conversations left with `canContinue`;
    - (6) `cliCancelUpdate` stays a documented no-op, because there is never a `draining` phase on Unix.
  - **Drop:** barrier and draining, waves, deferred sends, mid-turn restart at tool safe points, `continue.json` across app restarts (that belongs with wave 3 app self-update), and background-task risk matching. Simplification: treat "has live background task" as "not at a safe point".
  - **Not verified:** whether an npm-installed Claude CLI (node) can safely lazy-load replaced files mid-run. The native installer swaps a symlink and Codex is a native binary, so both should be safe. The worker should test this on a real Mac **only with the user's consent** (section 4, Q6).
- **Creates:** `clirestart.go`, `clirestartrules.go`, `clirestart_test.go`; replaces the body of `clihotupdate.go`.
- **Touches:** `climgr.go` (refusal and version-change notification), `types.go` (`Header.restart` and `CliView.update` shapes if missing; check first).
- **Depends on:** nothing. It can start before W2-0.

### W2-SWITCH Account auto-switch with quota failover and the quotaWait trigger (M, about 900; agent-only)

- **Web commands:** none new. Settings `autoSwitchAccount` and `autoSwitchCrossProvider` already exist (`settings.go:44-45`). `quotaWaitCancel` exists.
- **Host to web:** notices with `noticeKind:"accountSwitch"`, `Header.quotaWait` (exists).
- **C# spec (1,268):** `Hub/AgentHub.AccountSwitch.cs` 551, `Hub/AccountSwitchRules.cs` 538, `Hub/AgentHub.QuotaWait.cs` 118, `Hub/QuotaWaitRules.cs` 61. Also the `AgentQuotaExhaustedEvent` and `AgentLoginLostEvent` emitters in `Agents/ClaudeAgentSession.cs`, `CodexAgentSession.cs` and `GrokAgentSession.cs` (grep `QuotaExhausted` and `LoginLost`).
- **Work:**
  - (1) per-provider detection of "this turn failed because the subscription quota ran out", with resetsAt, and "login lost"; wire it to the existing unused `accountQuotaExhausted`;
  - (2) at turn end, pick a same-provider, same-model account with quota and the earliest reset, then send a hidden continuation with the excerpt rules;
  - (3) remember exhausted accounts in memory until reset (30 min if unknown);
  - (4) if no candidate, call `planQuotaWait`/`scheduleQuotaWait` (already in `quotawait.go`);
  - (5) switch back when the original account recovers (login-lost case).
- **Creates:** `accountswitch.go`, `accountswitchrules.go`, tests (fake-CLI cases for a quota error line per provider).
- **Touches:** `claudeconv.go`, `codexconv.go`, `acpconv.go` (detection only: small hunks in error and result parsing), `quotawait.go` (call sites).
- **Depends on:** nothing. It can start before W2-0. It reads account usage through existing accessors and does not edit `accountmgr.go` (owned by LA).

### W2-XFER Device-to-device file transfer (L, about 1,600) (batch 2)

- **Web commands:** `deviceBrowse`, `deviceFetch`, `deviceFetchMany`, `devicePut`, `deviceTree` (Device, tier 2, `xfer1`/`xfer2`); `fileFetch`, `listFiles`, `fileSearch` (Owner, browser); `peerUpload {deviceId}`, `peerUploadCancel`; `peerXferSave`, `peerXferCancel`, `peerXferPause`, `peerXferResume`, `peerXferReveal`; `xferPickFolder` (osascript/zenity).
- **Host to web:** `files`, `fileRef`, `fileRefs`, `fileTree`, `peerUpload`, `peerUploadProgress`, `xferProgress`, `xferFolder`, `deviceStats.xfers` (receiving side).
- **C# spec (6,437):**
  - device side: `Sync/RemoteFileTransfer.cs` 150, `Sync/RemoteFileGuard.cs` 578, `Sync/RemoteFileGuardRules.cs` 431, `Sync/FileTransferActivity.cs` 44, `Sync/DeviceFile.cs` 350, `Sync/DeviceHttpClient.cs` 107, `Sync/PeerDownloadRetryRules.cs` 40, `Sync/SyncEngine.RemoteFiles.cs` 135
  - agent hub: `Hub/AgentHub.PeerXfer.cs` 343, `Hub/AgentHub.PeerUploads.cs` 205 (only the `forDevice` path), `Hub/AgentHub.RemoteFiles.cs` 984, `Hub/AgentHub.DeviceFiles.cs` 828, `Hub/DeviceTransferRules.cs` 324, `Hub/DeviceFolderRules.cs` 85, `Hub/RemoteFolderFinalPathRules.cs` 221, `Hub/RemoteFolderProbe.cs` 459, `Hub/RemoteNotifyRules.cs` 208
  - protocol: `Myriagent.Protocol/Remote/RemoteFolderRules.cs` 246
  - prose: sync-protocol section 14.15
  - **drop:** network neighborhood (`NetworkPathRules`, `NetworkPathGuard`, `NetworkShares`, `NetworkDiscovery`, `NetBiosRules`; see section 3)
- **Creates:** `syncproto/catalog_xfer.go`, `agent/devicefiles.go`, `agent/remotefileguard.go` (port of the guard and its rules: deny list, credential-like names, symlink and reparse rules, adapted to Unix), `agent/peerxfer.go`, `agent/peerupload.go`, `agent/xferprogress.go`, `hubserver/xfer.go` (`xfer` ref purpose, 2 h expiry), with tests.
- **Touches:** `agent/bridge.js` and `agent/server.go`, to add a local upload endpoint so that `postMessageWithAdditionalObjects` exists; see section 4, Q4. This could be its own S package (W2-BRIDGE) because wave 1 drag-and-drop benefits too. Also `agent/sysstatus.go` / `sync_stats.go` (`xfers` field, owned by STATS; XFER adds through a hook STATS exposes).
- **Depends on:** W2-MEDIA (A and B), W2-PEER, W2-STATS (for `xfers`). Also W2-BRIDGE, or that piece is folded in.

### W2-LAYOUT Device layout sync (S, about 350) (batch 2)

- **Web commands:** `deviceLayout` (Device, tier 1, `lay1`); `layoutApply`, `layoutRestore` (desktop-local)
- **Host to web:** `deviceLayoutState`, `draftSnapshotRequest`, `init.layoutBackup`, `toast`
- **C# spec (557):** `Hub/AgentHub.LayoutSync.cs` 325, `Hub/LayoutSyncRules.cs` 24, `Myriagent.Protocol/Remote/DeviceLayoutRules.cs` 208, sync-protocol section 14.22
- **Go reduction:** the Go agent has **one** layout (`h.settings.Layout`); multi-window `Windows[]` is wave 3. Apply and restore cover the main window only: back up to `settings.LayoutBackup`, replace panes, `focusedPane`, `sidebarCollapsed`, `view` and `monitor`, then ask views to reload. Answering `deviceLayout` returns `windows:[main]`.
- **Creates:** `agent/layoutsync.go`, `syncproto/catalog_layout.go`, `syncproto/layout.go` (Clean and Project), with tests.
- **Touches:** `agent/settings.go` (a `LayoutBackup` field; tiny).
- **Depends on:** W2-PEER, for the desktop to ask another machine.

### W2-RACCT Remote account and CLI commands, remote login (M, about 900) (batch 2)

- **Web commands:**
  - device-route catalog: `accountAdd` (with `logicalAccountId`), `accountLogin` (with `method`), `accountLoginCancel`, `accountLogout` (durable fan-out is optional for Go; decide), `accountRemove` (`deleteData` forced false), `accountRefresh`, `cliCheck`, `cliInstall`, `cliUpdate`
  - browser only: `accountLoginDevice`, `accountLoginCode`
- **Host to web:** `accountLogin` (`deviceCode`, `loginUrl`; only to the originating connection through CommandOutput; never stored).
- **C# spec (878 plus):** `Hub/AgentHub.RemoteAccounts.cs` 381, `Sync/SyncCoordinator.RemoteAccounts.cs` 83, `Accounts/RemoteAccountRules.cs` 390, `Myriagent.Protocol/Remote/RemoteLoginUrlRules.cs` 24. Claude in-app login: `Accounts/ClaudeControlClient.cs` 161 (`claude_authenticate`, `claude_oauth_wait_for_completion`, `claude_oauth_callback`), `Accounts/ClaudeLoginRules.cs` 87, `AccountManager.cs` around lines 2450-2520. Prose: sync-protocol section 13.4.
- **Note:** Go Claude login today opens a terminal running `claude auth login` (`login.go` header). Remote Claude login **needs the in-app control-protocol login** (paste the code back), which is new for Go. Codex device code already exists (`codexdevicecode.go`).
- **Creates:** `syncproto/catalog_accounts_remote.go`, `agent/remoteaccounts.go`, `agent/claudeinapplogin.go`, `hubserver/remoteaccounts.go` (the `accountLoginDevice` mapping from logical to device/local, through W2-LA's catalog), with tests.
- **Touches:** `agent/login.go` (an in-app path for Claude before the terminal fallback).
- **Depends on:** W2-LA (logical-to-local mapping, claims), W2-0.

### W2-COLLAB Collaborators (L, about 1,300) (batch 2)

- **Web commands:** `collabCreate`, `collabUpdate`, `collabDelete`, `collabShare` (owner; desktop through `CollabCmd`, browser handled by the hub)
- **Host to web:** `collaborators`, `collabResult`, `conversationClosed` (unshare). Item `author` and `resolvedBy`.
- **Device to hub:** `CollabCmd` returning `CollabCmdResult`
- **Hub to device:** `CollabUpdate {list, shares}`
- **C# spec (1,328):** `MyriagentHub/Auth/CollaboratorDirectory.cs` 487, `MyriagentHub/Realtime/CollaboratorCommandService.cs` 109, `CollaboratorFanout.cs` 152, `BrowserGateway.Collaborators.cs` 187, `DeviceHub.Collaborators.cs` 22, `Myriagent.Protocol/Sync/CollaboratorRules.cs` 177, `Sync/SyncEngine.Collaborators.cs` 74, `Hub/AgentHub.Collaborators.cs` 120. Prose: sync-protocol section 14.14 and `docs/plans/2026-10-30-collaborators.md` if present.
- **Hub work:**
  - collaborator accounts and passwords in `hub.db` (reuse `hashPassword`/`checkPassword` in `auth.go`)
  - login for collaborators (sessions get `user_id`)
  - the browser gateway filters list, open and commands to shared conversations
  - collaborators may send only `send`, `voiceMessage`, `cancelQueued`, `stop`, `answer`, `skipQuestion`, `approve`, `approvePlan`, `addUploaded`, `removeAttachment`, `listFiles`, `fileSearch`, `fileFetch`
  - issuer `{kind:"collaborator", label}`; a target without `collab1` is rejected as unsupported
- **Agent work:** the remote gate accepts the collaborator issuer, but only for that list; `Author` on user items and `ResolvedBy` on cards (fields in `types.go`).
- **Touches:** `hubserver/auth.go` (login), `hubserver/browser.go` (session user), `hubserver/gateway.go` `conversationList`/`initMsg` (filter), `hubserver/commands.go` (permission check before forward), `syncproto/envelope.go` and `agent/sync_remote.go` (issuer kind; after PEER lands), `agent/types.go` (`Author`, `ResolvedBy`).
- **Depends on:** W2-0, W2-PEER (same issuer-kind code), W2-LA (owner of `gateway.go` in batch 1). It does **not** need MEDIA, apart from catalog entries for `addUploaded`/`fileFetch` already added by MEDIA-A and XFER.

### W2-REL Publishing (app release ingest and downloads): recommend moving to wave 3

- **C# spec (3,457):** `MyriagentHub/Releases/*` 1,451, `MyriagentHub/Downloads/*` 213, `Sync/SyncCoordinator.Releases.cs` 38, `Sync/SyncEngine.Releases.cs` 141, `Sync/HubReleaseSource.cs` 254, `Myriagent.Protocol/Update/*` 871.
- **Note:** `Hub/AgentHub.Publish.cs` (313) is **conversation** publishing (Ord allocation for the C# outbox). It is already replaced by Go's own reconcile, so it is not part of this item.
- **Why defer:** releases exist only to feed app self-update (`appUpdate*`, wave 3). The C# release format (signed zip manifest for a Windows app, `ReleaseZipRules`, `ReleasePackageRules`) does not fit a notarized macOS `.app` or a Linux binary. The release format must be designed together with self-update, so porting it now would mean doing it twice. If the user insists, it is a hub-only M package (about 800) that conflicts with nothing.

---

## 2. Dependency graph and order

```
                 ┌──────────── W2-HOT (agent-only) ───────────────┐
                 ├──────────── W2-SWITCH (agent-only) ────────────┤  can start now
                 │                                                │
W2-0 seams ──┬── W2-TRASH                                         │
             ├── W2-STATS ─────────────┐                          │
             ├── W2-TOKSCHED (soft→LA) │                          │
             ├── W2-LA ────────────┬───┼──────────┐               │
             ├── W2-MEDIA (A→B) ───┼───┼────┐     │               │
             └── W2-PEER ──────────┼───┼──┬─┼─────┼────┐          │
                                   │   │  │ │     │    │          │
                 batch 2:          │   │  │ │     │    │          │
                 W2-RACCT  ◄───────┘   │  │ │     │    │
                 W2-XFER   ◄───────────┴──┘─┘ (+W2-BRIDGE)
                 W2-LAYOUT ◄──────────────┘
                 W2-COLLAB ◄──────────────────────────┴─(LA: gateway.go owner)─┘(PEER: issuer code)
                 W2-REL → wave 3
```

### Proposed order

| Step | Packages, run in parallel | Gate to the next step |
|---|---|---|
| **Batch 0** (start at once) | **W2-0** (one engineer), **W2-HOT**, **W2-SWITCH** | W2-0 merged on `go` with tests green |
| **Batch 1** | W2-TRASH, W2-STATS, W2-TOKSCHED, W2-LA, W2-MEDIA (A then B, same engineer), W2-PEER (HOT and SWITCH keep going) | each one merged |
| **Batch 2** | W2-XFER (+W2-BRIDGE), W2-LAYOUT, W2-RACCT, W2-COLLAB | — |

If there are fewer engineers, the priority inside batch 1 is: LA (scope b, others depend on it), PEER and MEDIA (scope c depends on them), STATS, TOKSCHED, TRASH.

### Shared-file ownership (who may edit what, by batch)

| Shared file | Batch 0 | Batch 1 owner | Batch 2 owner | Others |
|---|---|---|---|---|
| `syncproto/catalog.go`, `messages.go` | W2-0 (field kinds, registries) | **nobody**; packages add `catalog_<pkg>.go` files with `init()` | nobody | — |
| `syncproto/envelope.go` (issuer kinds) | — | W2-PEER | W2-COLLAB | — |
| `syncproto/ids.go` | — | W2-LA | — | — |
| `agent/sync_conn.go`, `sync_publish.go`, `sync_state.go` | W2-0 | nobody (hooks only) | nobody | — |
| `agent/sync_remote.go` | W2-0 | W2-PEER (issuer) | W2-COLLAB (issuer) | — |
| `agent/commands.go` | W2-0 (delete hook, interceptor) | nobody | nobody | — |
| `agent/types.go` | — | W2-HOT (`Header.restart`, `CliView.update`, only if missing) | W2-COLLAB (`Author`, `ResolvedBy`) | others: ask the owner |
| `agent/conv.go`, `hub.go` | W2-0 if needed | nobody | nobody | — |
| `agent/accountmgr.go`, `accountcmds.go` | — | W2-LA | W2-RACCT (`accountcmds.go`) | — |
| `agent/climgr.go`, `clihotupdate.go` | W2-HOT | W2-HOT | — | — |
| `agent/claudeconv.go`, `codexconv.go`, `acpconv.go` | W2-SWITCH (detection hunks) | W2-SWITCH | — | — |
| `agent/quotawait.go` | W2-SWITCH | W2-SWITCH | — | — |
| `agent/sysstatus.go` | — | W2-STATS | W2-XFER through a STATS hook | — |
| `agent/tokens.go`, `schedules.go` | — | W2-TOKSCHED | — | — |
| `agent/login.go` | — | — | W2-RACCT | — |
| `agent/settings.go` | — | — | W2-LAYOUT (`LayoutBackup`) | — |
| `agent/bridge.js`, `server.go` | — | — | W2-XFER / W2-BRIDGE | — |
| `hubserver/devicehub.go`, `server.go`, `store.go` | W2-0 | nobody (hooks only) | nobody | — |
| `hubserver/commands.go` | W2-0 | W2-PEER (`issue`/`resultTo`/`commandResult`/`commandOutput`); W2-LA (only the account mapping in `forward`, lines 240-250) | W2-COLLAB (permission check) | — |
| `hubserver/gateway.go` | W2-0 | W2-LA (`accountViews`, `localAccount`); W2-TOKSCHED adds one call in `accountViews` after LA, or LA calls a TOKSCHED-provided func | W2-COLLAB (`conversationList`, `initMsg`) | — |
| `hubserver/drafts.go` | — | W2-LA | — | — |
| `hubserver/auth.go`, `browser.go` | W2-0 (`browser.go` init hook) | nobody | W2-COLLAB | — |
| `docs/go/PLAN.md` (stage table) | W2-0 updates the conventions | each package appends **one line** to a wave 2 section (trivial conflicts) | same | — |

### How to avoid conflicts

1. **Registration, not edits.** After W2-0, every package adds behavior through `register*` from its own `init()`. This applies to agent commands, sync messages, remote executors, hub device calls, browser commands, routes, schema, init fields and gateway ticks.
2. **One file per catalog contribution.** `syncproto/catalog_<pkg>.go` writes into the map from `init()`. Only W2-0 changes `catalog.go`, adding the field kinds every package needs, decided up front. If a package discovers a missing field kind, it adds it in its own file as a new `fieldKind` constant **at the end of the iota list**. Better: W2-0 reserves a generic `fCustom` with a validator func.
3. **Side stores instead of struct fields.**
   - account links: `sync/account-links.json`, not `Account`
   - conversation policy: `sync/policies.json`, not `Meta`
   - trash: a `trash/` folder plus its own index
   - layout backup: one settings field (LAYOUT is alone on `settings.go`)
4. **Hub schema:** W2-0 bumps `schemaVersion` once; packages only append `CREATE … IF NOT EXISTS` through `registerSchema`.
5. **Merge order inside batch 1:** W2-LA merges first if it is ready, because it owns `gateway.go`. TOKSCHED rebases on it. PEER merges before COLLAB starts.
6. **Integration test file:** each package adds its own `*_e2e_test.go`, reusing the helpers in `sync_e2e_test.go` (`newOwner`, `pairAgent`, `browser.cmd/wait`). It should not append to `TestSyncEndToEnd`. If the helpers need to be shared, W2-0 moves them into `sync_e2e_helpers_test.go`.

---

## 3. Windows-only or Swift-shell items to drop or defer

| Item (spec location) | Decision | Reason |
|---|---|---|
| CLI update **barrier/draining** (`AgentHub.Restart.cs` about 1,953–2,200, `ICliUpdateParticipant`, `CliView.update.phase = draining`, the meaningful part of `cliCancelUpdate`) | **Drop** | It exists for Windows EBUSY/EPERM on running executables (`CliUpdateRules.cs:144, 326`). Unix replaces files while they run. |
| Mid-turn restart at tool safe points (`RestartAsync`, `*AgentSession.Detach.cs`) | **Drop** (restart at turn end only) | Large per-provider work for a small gain. Turn-end restart covers it. |
| `continue.json` continue offers across app restart | **Defer to wave 3** (self-update) | Only matters with app restart and update. |
| Network neighborhood in `deviceBrowse` (`NetworkPathRules`, `NetworkPathGuard`, `NetworkShares`, `NetworkDiscovery`, `NetBiosRules`; NetBIOS, WS-Discovery, WNet) | **Drop** | Windows SMB/UNC concepts. On macOS mounted shares appear under `/Volumes`, and a plain directory listing covers that. |
| Drive letters and the `C:` disk list in the device-browse root and `DeviceStats.disks` | **Adapt** | Use mount points (`/`, `/Volumes/*`; Linux fixed mounts). `name` must pass `LabelRules.IsClean` with at most 16 characters, so the mount path needs shortening rules. |
| "App runs as administrator → policy" check (`AgentHub.DeviceFiles.cs`) | **Adapt** | On Unix it becomes "running as root (uid 0) → refuse". |
| Mark-of-the-Web on received files (`devicePut`: "標成從網際網路下載") | **Adapt** | macOS has `com.apple.quarantine` through `xattr` (pure Go with `x/sys/unix.Setxattr`). Linux: skip. |
| Reparse points / UNC in `RemoteFileGuard` | **Adapt** | Becomes symlink and mount-boundary rules with `O_NOFOLLOW` and `EvalSymlinks`. |
| `peerUpload {conversationId}` and `peerFileSave` | **Defer to wave 3** | Replica-only (the desktop operating another machine's conversation). Replicas are not ported and not in wave 2 scope. |
| `postMessageWithAdditionalObjects` (WebView2 File, with path, to the host) | **Replace** with a bridge upload endpoint (W2-BRIDGE), or have the Swift shell provide it | A browser and a WKWebView cannot hand out a local path. See section 4, Q4. |
| Multi-window layouts in `layoutApply` (`Windows[]`, open and close windows, positions) | **Defer** the multi-window part to wave 3 | The Go agent has one layout; window management lives in the Swift shell. |
| Tray sync status (`TraySyncRules`) | **Defer** (Swift shell) | No tray in the Go agent. |
| `reveal in Explorer` for `peerXferReveal` | **Adapt** | `open -R` on macOS, `xdg-open` of the folder on Linux. The `openInFileManager` helper exists. |
| GPU utilization in `DeviceStats` (Windows perf counters) | **Optional**; omit if unavailable | The spec allows leaving it out. macOS needs IOKit (cgo or Swift) to get it. |
| CPU temperature | **Omit** on macOS | Needs SMC/IOKit; no cgo is allowed. |
| Durable `accountLogout` fan-out to offline devices for 7 days | **Simplify** (decide) | Needs a durable command store on the hub; the Go hub keeps commands in memory. |

---

## 4. Risks and open questions for a human

**Q1 — Logical-account migration (W2-LA).** Today's `la_` ids are derived from (deviceId, localAccountId). With a real catalog, two machines logged into the same Claude org and email merge into one logical account.
- Should existing derived ids be kept as the logical id of the first link (keeps hub conversation `accountId` stable), or re-minted (simpler, but breaks references in hub conversation summaries until the next publish)?
- Also, what is the identity-key policy for Antigravity and Grok? The C# syncs only some provider kinds ("不進同步的種類").

**Q2 — Shared usage (one device polls, others reuse).** This changes how often each machine calls the Claude and Codex usage endpoints, and what happens when the elected poller goes offline. The C# rules are in `UsageCoordinator`/`UsagePollRateRules`. The risk: a bug either hammers the provider's usage API from every device or leaves stale usage that drives SWITCH decisions. A human should confirm that this is wanted in Go now, not after LA settles.

**Q3 — Device HTTP auth for media and transfer (W2-MEDIA, W2-XFER).** The C# uses a 15-minute access token `cha_`, obtained at Prove and refreshed through `RefreshAccessToken`, for every `/api/v1/device/*` request.
- The Go hub has only the long-lived device token `chd_`, used on the WebSocket.
- Options: (a) port `cha_` (more code, matches the spec, limits blast radius if a token leaks in an HTTP log); (b) reuse `chd_` as the bearer on HTTP device endpoints (simpler).
- **Recommendation: (a).** This is a security decision.

**Q4 — The file handoff from the web page to the agent (W2-BRIDGE).** Implementing `postMessageWithAdditionalObjects` in `bridge.js` would mean a local `POST /upload` on the agent's 127.0.0.1 server. That opens a new write endpoint on the local server.
- It is protected by the existing cookie token (`server.go:66`) and must check `Origin`, enforce a size cap and write only under the agent's temp folder.
- Alternative: the Swift shell provides a native handler. Linux browser users would still need the endpoint.
- Needs a security sign-off. It also fixes wave 1 drag-and-drop.

**Q5 — Collaborators and peer control widen the attack surface.**
- peer1 lets **any paired machine** control every machine set to "Control". The C# owner accepted this on 2026-10-22 (sync-protocol 14.7), but the Go hub should reconfirm it.
- Collaborators add password logins to the hub. Rate limits and backoff exist (`auth.go` `backoff`), but collaborator login is a new public credential surface.
- Both need explicit owner approval before being enabled on the **real hub** (`hub.starlink.com.tw`, per memory). Workers must not deploy or point tests at it.

**Q6 — Hot update on a real machine.** Verifying that npm-installed Claude survives an in-place update mid-turn means running `npm i -g` or `claude update` on the real Mac. That changes the user's installed CLI. Workers must use fake CLIs in tests and **must not update real CLIs** without the user's explicit consent.

**Q7 — Remote Claude login (W2-RACCT).** The in-app login path (`claude_authenticate`, `claude_oauth_callback`) talks to real Anthropic OAuth. Tests must use a fake CLI that emulates the control protocol, and never real credentials or the real `~/.claude`. Whether the current Claude CLI version still exposes these control requests was **not verified**.

**Q8 — Releases (W2-REL).** Should it be deferred to wave 3 with self-update? Recommended: yes.

**Q9 — Hub schema bump.** Bumping to 2 makes a downgraded hub refuse the DB. This is the existing behavior, but it affects the real hub's rollback plan. Confirm before the first wave 2 hub deploy.

**Q10 — Durable fan-out** (`accountLogout` to all devices, retried for 7 days). Port it, or accept "online devices only"?

### What I could not verify

- Whether `docs/plans/2026-10-10-hot-restart-contract.md`, `2026-10-30-collaborators.md` and `2026-10-22-desktop-peer-control.md` exist in this repo. They are cited by the C# but were not opened.
- Exact web-protocol section 3 shapes for `Header.restart`, `CliView.update`, AccountView `devices[]` and `otherSessions`. I only skimmed. Workers must read `docs/web-protocol.md` section 3 for their fields.
- Whether `types.go` already has `Header.restart` or `quotaWait`. Grep `restart` before adding.
- The real line split inside `AccountManager.cs` (3,174) for LA versus RACCT. Grep `LogicalAccountId`, `Claim` and `oauth_callback`.
- How much of `MyriagentHub/Media` the Go design actually needs. The 1,800 estimate assumes no blob store and no DLP item blobs.
- The npm in-place update safety (Q6), and whether the Claude CLI control protocol still supports in-app OAuth (Q7).

---

## 5. Worker prompt skeletons (batch 0 and batch 1)

Common block. Paste it at the top of every prompt and fill in `<…>`:

```
You are porting one work package of Myriagent wave 2 from C# to Go.
Repo: /Users/kevin/myriagent. Work ONLY in your own git worktree on a new local branch `w2-<pkg>` created from `go`.
Commit there when done. NEVER push. NEVER deploy. Do not touch the real hub, real CLIs, real credentials or the real home directory.

Read first:
  docs/go/PLAN.md (conventions — follow exactly)
  docs/web-protocol.md (sections named below), docs/sync-protocol.md (sections named below)
  The C# files listed below are the READ-ONLY SPEC: port behavior, limits, wording, edge cases and the facts recorded in their comments.
  IMPORTANT: the Go sync wire is NOT the C# SignalR/outbox protocol. Go uses its own call/msg channel (internal/syncproto/messages.go,
  agent/sync_*.go, hubserver/devicehub.go). Add new methods to that channel, reusing C# method names and payload shapes from
  sync-protocol §14 where sensible. Do NOT port SyncEngine/outbox/event-log machinery.

Rules:
  - New functionality goes in NEW files. Hook in with registerCommand / registerInitField / registerStartHook
    (and the wave-2 seams from W2-0: registerSyncMsg, registerSyncOnline, registerRemoteExec, registerWireItemHook,
    registerPublishFilter, registerDeleteHook, registerCommandInterceptor; hubserver registerBrowserCmd, registerDeviceCall,
    registerRoute, registerSchema, registerBrowserInit, registerProvenHook/registerGoneHook, registerGatewayTick,
    registerOutputRewriter; syncproto catalog_<pkg>.go with init()).
  - Shared files you MAY edit: <list from §2 ownership table>. Any other shared file: do not edit; if unavoidable, keep the hunk
    minimal and say so in your final report.
  - Comments and user-visible text in Traditional Chinese, same style as existing Go/C# files.
  - Standard library + existing deps only; no cgo (CGO_ENABLED=0 must build).
  - Tests for every feature: CLI behavior via the fake CLI (MYRIAGENT_FAKE_CLI, internal/agent/fakecli_test.go);
    sync/hub behavior via an in-process hub (hubserver.Local, see internal/agent/sync_e2e_test.go helpers) in your own *_e2e_test.go.
    Use t.TempDir() for every data/config/home dir; never read ~/.claude, ~/.codex or real keychains; no network beyond 127.0.0.1.
  - Mutation testing: for each key rule (limits, policy gates, security checks), break it on purpose, confirm a test fails, restore it.
    Commit BEFORE mutation testing, and restore with `git checkout -- <file>` per file.
    List the mutations and their results in your report.
  - Must pass: gofmt -l (empty), go vet ./..., go test -race ./... (macOS; note anything Linux-specific).
  - Final report (English): files created and changed, commands and messages covered, what you dropped or adapted and why,
    open questions, test and mutation results, commit hash.
```

### W2-0 Seams

```
<common block>
Package: W2-0 seams. Goal: add registration seams so later packages only create new files. NO behavior change.
Spec: none (refactor). Read §0.2 and the W2-0 table of /private/tmp/claude-501/-Users-kevin-stranity/76e9c514-357e-43da-8b59-ffada1b94936/scratchpad/wave2-plan.md.
Add exactly:
  syncproto: field kinds fBool, fDeviceID, fRequestID, fUploads, fLogicalAccount, sized text, nullable enum, fCustom(validator);
             RegisterOutputs(cmd, types...) replacing the OutputAllowed switch (keep current entries);
             feature registry used by agent Hello and hub HelloResponse.
  agent: registerSyncMsg, registerSyncOnline, registerRemoteExec (RouteDevice commands with a registered executor skip the
         accountId requirement in sync_remote.go and run the registered func instead of h.handle), registerWireItemHook (inside
         syncWireItem), registerPublishFilter (syncSummaries/fullConv/publishLoop honor it), syncLogicalIDOf, registerDeleteHook
         (deleteConversation), registerCommandInterceptor (before dispatch).
  hubserver: registerBrowserCmd, registerDeviceCall, registerRoute, registerSchema (+ bump schemaVersion to 2 once),
             registerBrowserInit, registerProvenHook, registerGoneHook, registerGatewayTick, registerOutputRewriter.
  Move the reusable e2e helpers from sync_e2e_test.go to sync_e2e_helpers_test.go.
  Document the seams in docs/go/PLAN.md conventions (Traditional Chinese).
Shared files you MAY edit: syncproto/catalog.go, messages.go; agent/sync_conn.go, sync_remote.go, sync_publish.go, sync_state.go,
  commands.go, hub.go; hubserver/devicehub.go, commands.go, server.go, store.go, gateway.go, browser.go; docs/go/PLAN.md.
Tests: a unit test per seam showing a registered handler is called, plus all existing tests unchanged and green.
Mutation: skip a registered device call or browser command in the dispatcher → a test fails.
Keep it small (about 450 lines). Finish fast: the other batch 1 packages are waiting on you.
```

### W2-HOT Hot update coordinator, cut down

```
<common block>
Package: W2-HOT. Commands: cliApplyNow, cliContinue, cliCancelUpdate. Host→web: Header.restart, cliUpdate notices.
Spec (C#): src/Myriagent/Hub/AgentHub.Restart.cs (2457), CliRestartRules.cs (732), ContinuationRules.cs (164);
  context only: AgentHub.InterruptedTurns.cs, InterruptedTurnRules.cs, Cli/ICliUpdateParticipant.cs, Cli/CliUpdateRules.cs:144,326.
  web-protocol: cliApplyNow/cliContinue/cliCancelUpdate rows, Header.restart and CliView in §3.
Scope (cut down, see plan §1 W2-HOT): remove the "running conversations block update" refusal in climgr.go:460-463; on a version
  change mark conversations whose live process predates it; reduced CliRestartRules policy (no process → nothing; idle → close
  now; running/waiting → close at turn end via registerTurnEndHook); Header.restart text + canApplyNow; cliApplyNow = stop + close +
  hidden continuation (startHiddenTurn in quotawait.go) with ContinuationRules text; cliContinue; cliCancelUpdate stays a no-op
  with a comment (no draining phase on Unix).
DROP: the update barrier/draining (Windows EBUSY), waves, deferred sends, mid-turn safe-point restart, continue.json across app restart.
Shared files you MAY edit: agent/climgr.go, agent/clihotupdate.go, agent/types.go (only Header.restart / CliView.update, if missing).
Tests: fake CLI whose --version changes between runs; idle conversation closed; running conversation closed at turn end, then the next
  send spawns the new version; cliApplyNow interrupts and continues; cliContinue; cliCancelUpdate ignored.
Mutation: restart while a card is waiting (must wait); skip the turn-end close; drop the continuation text.
Do NOT run npm or claude update on the real machine.
```

### W2-SWITCH Account auto-switch and the quotaWait trigger

```
<common block>
Package: W2-SWITCH. No new commands; settings autoSwitchAccount/autoSwitchCrossProvider (settings.go:44-45). Notices noticeKind accountSwitch.
Spec (C#): src/Myriagent/Hub/AgentHub.AccountSwitch.cs (551), AccountSwitchRules.cs (538), AgentHub.QuotaWait.cs (118),
  QuotaWaitRules.cs (61); the emitters of AgentQuotaExhaustedEvent/AgentLoginLostEvent in src/Myriagent/Agents/*AgentSession.cs
  (grep QuotaExhausted, LoginLost) for the exact CLI error shapes per provider.
Scope: detect "turn failed: subscription quota exhausted" (+resetsAt) and "login lost" per provider and call the existing, never-called
  accountQuotaExhausted (accountmgr.go:493); at turn end pick a candidate (same provider and model, has quota, earliest reset; cross-provider
  only if that setting is on), send a hidden continuation with the excerpt rules, add the notice; remember exhausted accounts in memory
  until reset (30 min if unknown); no candidate → planQuotaWait/scheduleQuotaWait (quotawait.go); login-lost: switch back after the
  original account is re-logged-in and usage is readable.
Shared files you MAY edit: agent/claudeconv.go, codexconv.go, acpconv.go (detection hunks only), agent/quotawait.go.
  Do NOT edit accountmgr.go except to call accountQuotaExhausted if that is unavoidable (W2-LA owns it); read usage through existing accessors.
Tests: fake CLIs that print each provider's quota error; switch happens; no ping-pong between two exhausted accounts; quotaWait scheduled
  when nothing is available; setting off → no switch.
Mutation: candidate filter ignores the model; the exhausted memory never expires; a switch fires with the setting off.
```

### W2-TRASH

```
<common block>
Package: W2-TRASH (after W2-0). Commands: syncListTrash, syncRestoreTrash, syncSetConversationPolicy, syncLoadRemoteAudit,
  syncExportRemoteAudit. Host→web: trash, remoteAudit, remoteAuditExport, toast.
Spec (C#): src/Myriagent/Sync/SyncCoordinator.LocalView.cs, Hub/AgentHub.LocalSyncView.cs, Sync/LocalSyncViewRules.cs,
  Hub/ConversationTrash.cs, ConversationTrashRules.cs, Sync/ConversationDeletionRules.cs, Sync/ConversationPolicyCommandRules.cs,
  Hub/ReplicaCommandRules.cs (policy part). web-protocol §1 trash/remoteAudit/remoteAuditExport, §2 rows for these commands.
Scope: delete moves to the trash through registerDeleteHook (works unpaired); list and restore (only here, never republished; failure cases
  per web-protocol); retention purge; the policy full/metadata/localOnly stored in sync/policies.json and enforced through
  registerPublishFilter; audit pagination (before/beforeSeq/limit) and export over sync/remote-audit.log.
Shared files you MAY edit: none (hooks only).
Tests: delete then list then restore round trip; restore conflicts; a localOnly conversation never reaches the hub and a metadata one sends
  no items (e2e with hubserver.Local); audit paging boundaries; invalid parameters ignored silently.
Mutation: the restore conflict check, the localOnly filter, the audit page limit.
```

### W2-STATS

```
<common block>
Package: W2-STATS (after W2-0). Messages StatsPublish/StatsUpdate (sync-protocol §14.8) + a Go-specific DevicesUpdate roster for the desktop.
Spec (C#): Sync/SyncCoordinator.Stats.cs, Sync/SyncEngine.Stats.cs; MyriagentHub/Realtime/DeviceHub.Stats.cs, BrowserGateway.Stats.cs,
  BrowserConnection.Stats.cs, DeviceStatsBoard.cs, DeviceStatsFanout.cs, HubStatsSampler.cs; Myriagent.Protocol/Sync/DeviceStatsMessages.cs,
  DeviceStatsRules.cs, DeviceStatsSampleRules.cs. web-protocol deviceStats, devices, monitor; §3 DeviceStatsView.
Scope: the device publishes stats every 2–10 s while it or someone else is watching; the hub keeps them in memory, samples its own host
  (internal/sysstat) and fans out to watching devices and browsers; the desktop deviceStats merges remote devices (sysstatus.go:136); the
  desktop gets the roster (init remote.devices and devices messages; today they are []). Disks are mount points, not drive letters.
  GPU and temperature are omitted when unavailable. Reserve the xfers field and expose a hook for W2-XFER.
Shared files you MAY edit: agent/sysstatus.go.
Tests: e2e with two agents and one hub: each sees the other's stats only while watching; rule limits (256 devices, label cleanliness,
  value ranges); a stale device ages out.
Mutation: the watch gating, the limit checks.
```

### W2-TOKSCHED

```
<common block>
Package: W2-TOKSCHED (after W2-0). tok1/tok2 (sync-protocol §14.9–14.10), sched1 (§14.12), timed1 (§14.20); remote scheduleAction
  (run/stop/enable/disable), scheduleAgent, timedSave, timedAction as Device catalog commands.
Spec (C#): tokens: Sync/SyncCoordinator.Tokens.cs, SyncEngine.Tokens.cs, TokenViewRules.cs, Hub/AgentHub.Tokens.cs, MyriagentHub/Realtime/DeviceHub.Tokens.cs,
  MyriagentHub/Sync/TokenTallies.cs, TokenTallyFanout.cs, Myriagent.Protocol/Sync/TokenTallyMessages.cs, TokenTallySyncRules.cs.
  schedules: Sync/SyncEngine.Schedules.cs, MyriagentHub/Realtime/DeviceHub.Schedules.cs, MyriagentHub/Sync/DeviceScheduleStore.cs, ScheduleFanout.cs,
  Hub/AgentHub.ScheduleRemote.cs, Myriagent.Protocol/Sync/ScheduleSyncMessages.cs, Myriagent.Protocol/Schedules/ScheduleRedactRules.cs
  (internal/schedules already has most of the Schedules rules).
Scope: publish and update with the C# timing (first send 5 s after proven, minimum gaps, whole-replace, limits); tokens keyed through
  syncLogicalIDOf (W2-LA changes the mapping later); desktop `here` and other-machine totals; the hub browser `tokens` scope all;
  ScheduleView.devices; redaction before upload; the four remote commands through registerRemoteExec with catalog tiers 2/1.
Shared files you MAY edit: agent/tokens.go, agent/schedules.go; hubserver/gateway.go only as one added call in accountViews (coordinate with W2-LA).
Tests: e2e with two agents: totals exclude self on tok2; a schedule snapshot shows up on the other desktop and the browser; redaction of
  tokens, passwords and URLs with credentials; scheduleAction refused unless the target policy is Control.
Mutation: the self-exclusion, redaction, the policy gate, the 3000-row limit.
```

### W2-LA

```
<common block>
Package: W2-LA (after W2-0). Logical accounts: la_ ids, identityKey claude:{org}:{email}, link.upsert claims, identity mismatch,
  shared usage (one device polls, others reuse).
Spec (C#): Sync/CatalogSync.cs, CatalogSyncRules.cs, UsagePollGate.cs, UsageSyncRules.cs; Hub/AgentHub.AccountDirectory.cs;
  Myriagent.Protocol/Sync/CatalogPayloads.cs, UsageWindowKeyRules.cs; MyriagentHub/Sync/Catalog.cs, CatalogRules.cs, AccountViewBuilder.cs,
  AccountViewRules.cs, AccountOrderRules.cs, AccountReorder.cs, UsageCoordinator.cs, UsageHistoryCache.cs, UsagePollRateRules.cs, UsageRules.cs;
  Accounts/AccountIdentityRules.cs, AccountDirectoryTypes.cs, and the LogicalAccountId/claim parts of Accounts/AccountManager.cs.
  sync-protocol §6.1–6.4, §12.5–12.6, §13. web-protocol AccountView in §3, accountAdd/accountRemove/accountReorder rows.
Scope: device sends identityKey / claim / loginExpiresAt / sessions / usage; the hub catalog (logical_accounts, account_links) with the
  §6.1 matching order (existing link → claim → identityKey), identityOk false → status "identity mismatch" (no auto-logout); hub→device
  Catalog push; remoteOnly accounts on the desktop; usage poll election and reuse; claims stored in sync/account-links.json (do NOT add fields
  to Account); replace syncLogicalIDOf internals; migrate existing derived ids per the decision in the plan's Q1 (STOP and ask if undecided).
Shared files you MAY edit: hubserver/gateway.go (accountViews, localAccount), hubserver/drafts.go, hubserver/commands.go (account mapping in
  forward only), agent/accountmgr.go (usage-gate hook only), agent/accountcmds.go, syncproto/ids.go.
Tests: two agents with the same fake Claude identity merge into one logical account; a claim before login; a claim then login as a different
  email → identity mismatch; org-unknown email comparison (§13.2); only one device polls usage and the other reuses; nothing token-like in
  any payload (assert on the JSON).
Mutation: the matching order, the identityOk computation, the poll election, the claim duplicate guard.
```

### W2-MEDIA (A then B)

```
<common block>
Package: W2-MEDIA (after W2-0). Part A: uploads (E4) + addUploaded/removeAttachment/voiceMessage remote + conversationCreate.uploads
  + hub TryVerify before signing. Part B: relay (MediaRequest + device PUT relay, Range, 8 MB segments, concurrency 20/64, 15 s first byte),
  /m/ /t/ /f/, media refs and expiry, URL rewrite of /media?path= in syncWireItem via registerWireItemHook, thumbnail push/pull, headers/CSP,
  image fallback. Commit A before starting B.
Spec: sync-protocol §14.3 "媒體與檔案" (lines 778–820) FIRST; Myriagent.Protocol/Media/*.cs; MyriagentHub/Media/{UploadEndpoints,
  UploadRegistry,UploadRules,MediaEndpoints,MediaRelay,MediaServeRules,MediaLookupRules,ThumbCache,ThumbEndpoints,CommandOutputFileRules,
  CommandOutputRewriteRules}.cs; Sync/{MediaServer,MediaServerRules,MediaRefIssuer,MediaRefIssueRules,LocalMediaResolver,ThumbnailPublisher,
  ThumbnailPublishRules,GeneratedMediaCopier}.cs, Sync/SyncEngine.Media*.cs.
  SKIP: BlobStore/DLP item blobs, Replica*, MediaKeep*, the outbox.
Device HTTP auth: follow the decision in the plan's Q3 (cha_ access token vs device token). STOP and ask if undecided.
Shared files you MAY edit: none (hooks only).
Tests: e2e upload → addUploaded → the device downloads → an attachment appears; a browser GET /m/ relays bytes from the device, with Range and
  suffix range; policy Off → 403 for media and thumbnails allowed; expired ref → 404; concurrency queueing; a filename with CJK in X-File-Name.
Mutation: the Range clamp, the ref expiry check, the policy check, the upload size cap.
```

### W2-PEER

```
<common block>
Package: W2-PEER (after W2-0). peer1: PeerCmd/PeerReply (sync-protocol §14.7).
Spec (C#): MyriagentHub/Realtime/PeerCommandHandler.cs, DeviceHub.Peer.cs, MyriagentHub/Sync/PeerRules.cs, Sync/SyncCoordinator.Peer.cs,
  Sync/SyncEngine.Peer.cs, Hub/AgentHub.Peer.cs, Hub/PeerHubRules.cs.
Scope: the desktop intercepts commands aimed at another machine (registerCommandInterceptor) and sends PeerCmd; the hub parses like a browser
  Cmd, rate-limits 20/s burst 50, rejects self-targets and server drafts, issues envelopes with issuer {kind:"device", label}, and routes results,
  outputs and toasts back via PeerReply to the origin device's newest proven connection; the agent remote gate accepts the device issuer kind.
  Replica/peer-create parts are out of scope.
Shared files you MAY edit: hubserver/commands.go (issue/resultTo/commandResult/commandOutput origin abstraction), syncproto/envelope.go
  (issuer kinds), agent/sync_remote.go (issuer acceptance).
Tests: e2e with two agents: A runs a catalog command on B's conversation, B executes, A receives commandResult; a self-target is rejected;
  the rate limit trips; B's policy Off → policy.
Mutation: the self-target check, the issuer kind validation, the reply routing to the wrong connection.
```

---

## 6. Summary table

| Pkg | Scope | Size | Batch | Depends on |
|---|---|---|---|---|
| W2-0 seams | infrastructure | S (about 450) | 0 | — |
| W2-HOT | (c) hot update | M (about 600) | 0 | — |
| W2-SWITCH | (c) quota failover | M (about 900) | 0 | — |
| W2-TRASH | (a) trash/policy/audit | M (about 700) | 1 | W2-0 |
| W2-STATS | (a) device status + roster | M (about 650) | 1 | W2-0 |
| W2-TOKSCHED | (a) schedules + tokens | M (about 1,100) | 1 | W2-0 (soft LA) |
| W2-LA | (b) logical accounts | L (about 1,600) | 1 | W2-0 |
| W2-MEDIA A+B | (a) media | L (about 1,800) | 1 | W2-0 |
| W2-PEER | (c) enabler: peer1 | M (about 700) | 1 | W2-0 |
| W2-XFER (+BRIDGE) | (c) file transfer | L (about 1,600) | 2 | MEDIA, PEER, STATS |
| W2-LAYOUT | (a) deviceLayout/apply/restore | S (about 350) | 2 | PEER |
| W2-RACCT | (c) remote login + remote account/CLI commands | M (about 900) | 2 | LA |
| W2-COLLAB | (a) collaborators | L (about 1,300) | 2 | LA, PEER |
| W2-REL | (a) publishing/releases | M (about 800) | → wave 3 | self-update design |

Total for wave 2 without REL: about **12,500 Go lines** including tests.

### Wave 3 (listed only)

- multi-window and tabs: `newWindow`, `moveToNewWindow`, `tabDrag`, `tabDragEnd`, `tabMoveIn`, `closeWindow`; `Windows[]` layouts, including multi-window `layoutApply`
- remote desk: `desk`, `deskOpen`, `deskService`, desk1, MyriagentDeskService
- `myriagent remote` (exec1, `remoteExec`)
- self-update `appUpdate*` together with W2-REL releases and continue offers across restart
- agent host H0–H2
- importing Codex, Antigravity and Grok conversations
- desktop replicas: viewing and operating other machines' conversations, `peerUpload {conversationId}`, `peerFileSave`, `draftSetDevice`, peer drafts
- desktop-only items that need the Swift shell: tray status, native file handoff if Q4 picks the Swift route, GPU and temperature via IOKit

# API & consumers

The assistant's wire API (A2A v1.0 over JSON-RPC) and the consumers that speak it. New to the service? Start with [development.md](development.md) to run it, then this for the protocol details.

## Quickstart

```bash
go build ./cmd/assistant ./cmd/patch     # → ./assistant and ./patch
cp .env.example .env                      # the defaults run a mock-model dev server
env $(grep -v '^#' .env | xargs) ./assistant     # → http://localhost:7820
```

Probe it:

```bash
curl -s localhost:7820/healthz
curl -s localhost:7820/.well-known/agent-card.json | jq .

# SendMessage (dev token from .env.example, mock model). A2A v1.0 shape:
# PascalCase method, role enum ROLE_USER, content parts {text} (no kind).
curl -s localhost:7820/a2a \
  -H 'authorization: Bearer dev-token' \
  -H 'content-type: application/json' \
  -d '{
    "jsonrpc":"2.0","id":1,"method":"SendMessage",
    "params":{"message":{
      "role":"ROLE_USER","messageId":"m1",
      "parts":[{"text":"Diagnose pipeline p-1 for StreamCo"}],
      "metadata":{"projectName":"demo-project"}
    }}
  }' | jq '.result.task.status.state'   # → "TASK_STATE_COMPLETED"
```

## API surface

| Method | Path | Auth | Description |
| --- | --- | --- | --- |
| `GET` | `/healthz` | none | `{"status":"ok"}` |
| `GET` | `/.well-known/agent-card.json` | none | A2A v1.0 agent card — generic, no project detail (also at `/.well-known/agent.json`) |
| `POST` | `/a2a` | bearer | JSON-RPC 2.0 endpoint |
| `POST` | `/chat/conversations/{contextId}/sendmessage?projectId=` | bearer | One turn as a flat SSE stream; what the portal's assistant plugin uses |
| `GET` | `/chat/conversations/{contextId}/turns/{taskId}?projectId=&after=` | bearer | Reconnect to a turn's stream |
| `POST` | `/chat/conversations/{contextId}/turns/{taskId}/cancel?projectId=` | bearer | Stop a running turn |

### JSON-RPC methods (`POST /a2a`)

A2A v1.0 method names are **PascalCase** (a2a-go binding):

- **`SendMessage`** — create a task, run the agent loop to completion,
  return the final result (a `{task}` with `artifacts` and `history`).
- **`SendStreamingMessage`** — same, but stream the run as **Server-Sent
  Events**. Each SSE frame is a JSON-RPC response whose `result` is one
  `StreamResponse` (a oneOf: `task` / `statusUpdate` / `artifactUpdate` /
  `message`). The stream **closes on the terminal status** — there is no
  `final` flag. Sequence: the initial `task` → `statusUpdate`
  `TASK_STATE_WORKING` → `artifactUpdate`(s) carrying response text →
  `statusUpdate` `TASK_STATE_COMPLETED`.
- **`GetTask`** — `{ id, historyLength? }` → the stored task.
- **`CancelTask`** — `{ id }` → cancels a non-terminal task; a terminal
  task returns error `-32002` (TaskNotCancelable); an unknown id returns
  `-32001` (TaskNotFound). A portal turn has
  [its own cancel](#reconnecting-to-a-turn-and-canceling-it).
- **`GetExtendedAgentCard`** — `{ tenant }` → the authenticated card for
  one project: the public card plus one skill per provider service that
  project's capability documents entitle it to (service name, allow-listed
  tool names, MCP endpoints). `tenant` is A2A's own field, **overloaded
  here to carry the Milo project** — the request carries no other field,
  and it is the same field authorization checks. `params` must be
  present: send `{"tenant":"demo-project"}`, or `{}` for the generic
  public card; omitting `params` entirely fails with `-32602`. The card
  states what the project is entitled to, not whether those services are
  reachable.

### A2A v1.0 wire

Client-facing reference for the v1.0 wire shape (clients written against
pre-1.0 A2A drafts should note these — the older forms are rejected):

- **Method names are PascalCase**: `SendMessage` / `SendStreamingMessage`
  / `GetTask` / `CancelTask` (draft-style `message/send`, `message/stream`,
  `tasks/get`, `tasks/cancel` return `-32601` MethodNotFound).
- **Task states are `TASK_STATE_*` enums**: `TASK_STATE_SUBMITTED`,
  `TASK_STATE_WORKING`, `TASK_STATE_COMPLETED`, `TASK_STATE_FAILED`,
  `TASK_STATE_CANCELED`.
- **Stream events are a `StreamResponse` oneOf** keyed
  `task` / `statusUpdate` / `artifactUpdate` / `message`. There is **no
  `kind` discriminator and no `final` flag** — the stream closes on the
  terminal state.
- **Messages** use `role` as the enum `ROLE_USER` / `ROLE_AGENT`, and
  content parts are `{ "text": "…" }` (no `kind`). The message carries no
  top-level `kind`.
- **Agent card** uses `supportedInterfaces[]` — the transport, protocol
  version, and url live there (`{ url: <base>/a2a, protocolBinding:
  "JSONRPC", protocolVersion: "1.0" }`), not as top-level fields. The
  bearer scheme is nested under
  `securitySchemes.bearer.httpAuthSecurityScheme.scheme`.

Deviations (intentional, documented):

- **`message.metadata.projectName`** is an **extension field** — A2A has
  no notion of a Milo project. It is required; a request without it is
  rejected with `-32602` (Invalid params).
- **AuthN failures are HTTP `401`/`403`**, not JSON-RPC error objects
  (missing/unknown token → 401; a project the token doesn't grant →
  403). Protocol/validation errors use JSON-RPC error objects with HTTP
  200.
- **A caller over the chat rate limit gets HTTP `429`** on
  `SendMessage`/`SendStreamingMessage`, with a `Retry-After` header in
  seconds and a `{"error": ...}` body. The chat endpoint answers the same
  way, and the apiserver's `sendmessage` answers a `TooManyRequests`
  Status. See `CHAT_RATE_LIMIT` in [configuration.md](configuration.md).
  The chat endpoint also answers it to a user with `CHAT_MAX_RUNNING_TURNS`
  turns already running.
- **`SendStreamingMessage`** does not surface intermediate tool-call
  events as SSE frames — the metering pipeline and the provider MCP
  server log are the authoritative record of a tool invocation.
- The agent card is **unsigned** (no `signatures`). See Follow-ups.
- Push notifications and `SubscribeToTask` (resubscribe) are unimplemented
  and rejected cleanly.

### Scoping

- **`contextId`** = the conversation id, and also the name of the
  `Conversation` metering resource. Supply `message.contextId` to
  continue a conversation; omitted ⇒ the server mints one.
- **Project** comes from `message.metadata.projectName`. The task runs
  against that project and all usage is subject-scoped to
  `projects/<projectName>`.

### Chat stream (`POST /chat/conversations/{contextId}/sendmessage`)

The same runner as `/a2a`, for a client that wants flat events instead of
JSON-RPC framing. The project is the `projectId` query parameter, checked
against the caller's token.

Request body:

```jsonc
{
  "text": "deploy nginx",
  "mentions": [{ "kind": "Workload", "name": "api", "apiGroup": "compute.datumapis.com" }],
  // Where the conversation is happening. Only home-first-run is known.
  "surface": { "name": "home-first-run", "network": "default" },
  // Set only when the person clicks Approve on a plan card: the card's
  // token and manifests, unchanged. See "Approving a plan" below.
  "approvePlan": { "token": "...", "manifests": ["apiVersion: ..."] }
}
```

Each SSE frame is one JSON object on a `data:` line:

| `type` | Fields | When |
| --- | --- | --- |
| `turn` | `taskId`, `contextId` | Always first. `taskId` is what a client reconnects to or cancels |
| `text_delta` | `text` | A chunk of the answer |
| `tool_start` | `id`, `name`, `summary` | The model called a tool |
| `tool_finish` | `id`, `name`, `ok`, `elapsedMs` | That call finished |
| `options` | `id`, `question`, `options[]` (`id`, `label`, `icon`) | A pick-one question; the turn ends on it |
| `plan` | `id`, `token`, `expiresAt`, `resources[]` (`kind`, `name`, `namespace`, `action`, `summary`, `diff`, `manifest`) | A plan the person can approve; the turn ends on it |
| `plan_result` | `id`, `ok`, `applied[]`, `error` | How applying a plan went |
| `done` | `state` (`completed`, `failed` or `canceled`), `text`, `error`, `reason` | Always last. `text` is the whole text of the answer, on `completed` only; `error` and `reason` come on `failed` only. History stores a canceled turn as interrupted |

An option's `icon`, a resource's `namespace`, `summary` and `diff`, and a
`plan_result`'s `error` are left out when empty. So is `text` on `done`, as when
a turn ends on a question or a plan with nothing written around it.

`options` and `plan` are only sent on the `home-first-run` surface, whose
client draws buttons and cards. There, the chosen option's `label` is sent
back as the next message's `text`. Everywhere else the model asks questions
and shows plans in its answer, and the person approves a plan in words (see
[Approving a plan](#approving-a-plan)).

`reason` is one of `unauthenticated`, `not_entitled`, `wrong_project`,
`model_unavailable`, `limit_exceeded` or `internal`, so a client can phrase
the failure without parsing `error`. Today a turn fails with
`model_unavailable` (the model is down, overloaded or refused the request),
`limit_exceeded` (a rate limit, a conversation too long for the model, or the
step limit) or `internal`. Nothing emits the first three on a `done` frame
yet. A caller who is signed out, or asks for a project they cannot use, gets
a `401` or `403` before the stream starts.

A turn that can't be recorded in the task store doesn't run: it ends at once
with `internal`, and the message isn't saved to history. The person can send it
again.

A missing `text` or `projectId`, or a malformed `approvePlan` (no token, a
token over 4096 bytes, no manifests, or more than 20), is a `400`.

#### Reconnecting to a turn, and canceling it

A turn outlives its connection. Closing the stream, a reload or a proxy
timeout does not stop the turn: it runs to the end, is saved to history, and
is recorded in the task store. To pick it back up, `GET .../turns/{taskId}`.
That returns what was said, so it takes `get` on `conversations/messages` as
well as `create` on `conversations`: a caller who can only start turns can't
reconnect, and gets a `403` whether or not the turn exists. `GetTask` on a
portal turn's task needs the same two permissions. An A2A message can't
continue a portal turn, and `CancelTask` can't stop one: both are a `403`.

- On the replica that ran it, the reconnect replays the stream from the first
  frame, or from frame index `after` (the number of frames already received,
  the `turn` frame included), then follows the turn live. Frames are kept for
  five minutes after the turn ends, or less once the replica reaches
  `CHAT_MAX_BUFFERED_BYTES`: a finished turn it dropped is answered as below,
  and so is a reconnect that needs frames dropped from a running turn.
- Anywhere else, it sends the `turn` frame, waits for the turn to end, and
  sends the `done` frame. On a completed turn that frame carries the whole
  text of the answer, so it replaces whatever text the client has. It does not
  carry plan cards or choice buttons: `plan`, `plan_result` and `options`
  frames are not sent again. The conversation's messages hold plans and questions as text, and
  the partial answer of a failed or canceled turn.
- A turn whose replica stopped before recording its end is reported failed ten
  minutes after it started.

Only `POST .../turns/{taskId}/cancel` stops a turn. A `202` means the cancel
was requested, not that the turn has stopped: the `done` frame says how it
ended. That is normally `canceled`, but a turn that finishes first still ends
`completed`. On another replica the cancel lands within about two seconds. If
that replica has died, nothing acts on the cancel. A turn that already ended,
or is reported failed as above, is a `409` with its `state`. A task id from
another project or conversation is a `404`.

#### Approving a plan

`resources_apply` changes something only when the person's current message
approves that exact plan. A plan token shows which plan is meant, never that
anyone agreed to it. There are two ways to approve:

- **On a plan card.** The client sends the next message with `approvePlan` set
  to the `plan` frame's `token` and each resource's `manifest`, in order. It
  still needs a `text`. The server calls `resources_apply` with exactly those
  before the model runs, sends a `plan_result` frame, and the model then tells
  the person what happened.
- **In words, where no card is drawn.** The whole message must be exactly
  `Approve plan <approval code>`, such as `Approve plan plan-0123456789abcdef`.
  The model gets the code from `resources_plan` and tells the person what to
  reply. When that message arrives, the model plans the same change again and
  applies it. The plan token works in place of the code. Any other reply, a
  plain "yes" included, approves nothing. No `plan_result` frame is sent.

Nothing in `approvePlan` is trusted. `resources_apply` works out what the
token must cover from the manifests, their order, the project and the current
version of each resource the plan replaces. If anything differs, it changes
nothing. A token is good for 15 minutes.

Each approval works once. The server records it by project and approval code
and refuses that code for 30 days, however the plan was approved. Planning the
same manifests again gives the same code unless a resource they replace has
changed since. So creating a resource, deleting it and creating it again from
the same manifests is refused, and changing any field gives a new code. If the
change never left the assistant, the approval is given back and the person can
approve the same plan again.

Two settings in [configuration.md](configuration.md) carry this.
`CONVERSATION_STORE_URL` is the database that records approvals: without it the
assistant can plan but not apply. `PLAN_TOKEN_KEY` signs tokens and codes, and
every replica must share it. Without it each process makes its own key, so a
token or code from another replica, or from before a restart, is refused, and
the same plan can get a new code.

## Consumers — the `patch` CLI

The portal is just one client of this service; the `patch` CLI is a
second, minimal consumer that proves the boundary. It is built on the
official `a2a-go` client (`a2aclient`) — no duplicate protocol code.

```bash
go build ./cmd/patch          # → ./patch
export PATCH_URL=http://localhost:7820
export PATCH_TOKEN=dev-token

./patch card                                          # fetch + print the agent card
./patch chat "Diagnose pipeline p-1 for StreamCo" \
  --project demo-project                              # stream a reply
./patch chat -i --project demo-project                # interactive multi-turn session
./patch chat "and the second finding?" \
  --project demo-project --context-id <c>             # continue a conversation
./patch chat -c --project demo-project                # continue the most recent one
./patch conversations list --project demo-project     # browse past conversations
./patch conversations show <c> --project demo-project # preview one transcript
./patch conversations rename <c> "dfw quota escalation" \
  --project demo-project                              # name a conversation
./patch conversations archive <c> --project demo-project   # hide it from the list
./patch conversations list --archived --project demo-project
./patch conversations delete <c> --project demo-project    # permanent; asks first
./patch task get <taskId>
./patch task cancel <taskId>
```

Behaviour:

- **`patch card`** — fetches the agent card and pretty-prints it (`--json`
  for raw).
- **`patch chat "<msg>" --project <p>`** — opens `SendStreamingMessage`.
  The **answer streams to stdout**; **status transitions go to stderr**,
  so `patch chat … > answer.txt` captures just the reply. Exit code is
  **0** on completed, **1** on a failed/canceled task or transport error,
  **2** on a usage error. `--json` emits the raw A2A events (one JSON
  object per line) to stdout instead.
  A one-shot chat prints `context: <id>` to stderr — pass it back with
  `--context-id` to continue that conversation with memory.
- **`patch chat -i --project <p>`** — interactive session (REPL): each
  line is a turn, the conversation id is threaded automatically, so the
  whole session shares memory. `Ctrl-D` or `/quit` to leave. An optional
  positional message is sent as the first turn.
- **`patch chat -c --project <p>`** (also `patch resume --last`) — continues
  the project's most recently active conversation without needing its id,
  resolved from the same listing the picker shows. When the project has no
  conversations yet it says so and starts a fresh one.
- **`patch conversations list --project <p>`** — a table (context-id,
  created, last-active, message count, name-or-title) of the project's
  durable conversations, newest activity first. **`conversations show
  <context-id> --project <p>`** prints one full transcript. Unlike the other
  commands these read the **aggregated apiserver** (`assistant.miloapis.com`)
  via `kubectl` under your **k8s identity** — the read view of decision #7,
  where an apiserver is not a chat transport. They use `KUBECONFIG`
  (or `--kubeconfig`), **not** `PATCH_URL`/`PATCH_TOKEN`. Pick a
  context-id here, then resume it with `patch chat --context-id <id>`.
  `list` and the resume picker read every page of the listing, 500 rows a
  request, so a project with more than 100 conversations lists them all.
  `--json` emits the apiserver objects as one `ConversationList`.
- **`patch conversations rename <context-id> "<name>" --project <p>`** — gives
  a conversation a name of your own (at most 80 characters), shown in place of
  the derived title wherever conversations are listed. It is a write, so it
  goes to the **service** (`POST /v1alpha1/conversations/rename`, `PATCH_URL`/
  `PATCH_TOKEN`) rather than the read-only aggregated API; `/rename <name>`
  in the chat is the same thing.
- **`patch conversations archive|unarchive <context-id> --project <p>`** —
  archive hides a conversation from `conversations list`, the resume picker
  and `-c`/`--continue` without deleting it; `conversations list --archived`
  shows the archive, an archived conversation stays resumable by id, and
  `unarchive` — or sending it another message — brings it back. These write to
  the **aggregated apiserver**, through the same transport and identity as
  `list` (a `PATCH` of `{"spec":{"archived":true}}`, or a GET + `kubectl
  replace --raw` on the kubectl path). In the chat, `/archive` archives the
  current conversation; in the picker, `ctrl+a` archives the highlighted one
  and the Show option switches to the archive.
- **`patch conversations delete <context-id> --project <p>`** — permanently
  deletes a conversation and its whole transcript; there is no undo. It names
  the conversation and asks `[y/N]` first; `--yes` skips that, and is required
  when stdin is not a terminal. Same aggregated-API path as `archive`; the
  picker's `ctrl+d` is the same thing behind an inline y/n.
- **`patch task get|cancel <id>`** — the corresponding A2A methods.
- Auth/transport failures print a clear `patch: …` message to stderr and
  exit non-zero (401 → "unauthorized", 403 → "forbidden").

### A dropped connection does not lose the turn

Streaming is the default and the good case is untouched. Only a **terminal
task state** ends a turn: a stream that stops without one stopped because
the connection did, and the answer so far is a fragment. That distinction
matters because a graceful close looks identical to a finished stream —
a2a-go parses SSE with a `bufio.Scanner`, and a clean EOF yields no error.

The work continues server-side and lands in the durable task store either
way, so the recovery path is a poll rather than a re-attach:

- **The chat TUI** keeps the turn open, says *"reconnected · waiting for
  the turn to finish"*, and polls `GetTask` with backoff (first look after
  1s, capped at 8s, bounded at 5 minutes). Text deltas append into one
  `response` artifact, so the recovered answer **replaces** the fragment
  wholesale — there is no offset to resume from. `esc` gives up. Giving up
  names the task so the answer is still reachable.
- **The line-based modes** cannot un-print a fragment they already wrote to
  stdout, so they report the break on stderr, name the task, and exit 1.
  Recover the answer with `patch task get <id>`.

`SubscribeToTask` is *not* the recovery path even though A2A offers it:
a2a-go answers it from an in-memory execution registry, so a turn that has
already finished — the exact case here — gets "no active execution". It
also cannot survive a pod restart. Polling can do both.


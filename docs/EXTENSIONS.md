# Writing an extension

Choose the smallest interface in [SPEC §12.3](SPEC.md#123-extension-contracts).
Pin a teuet release. Check its markers before processing work and report mismatches.
Keep implementation, secrets and state in your own project. Use the host app's existing
channels, push service and scheduler. No installation in L0 is needed.

Unmarked contracts are tested against teuet `v0.20.0`.
This pin covers bare notifier replies, message verifiers, verifier scripts,
event payloads, MCP tools, action tokens, and CAS backend behavior.

The release archive holds only `teuet` and the runtime adapters for real CLIs. Test
files, the fakes and every path under `internal/` or `plugins/` named here are in the
[source repository](https://github.com/teuet/teuet). Use the tag of your release.

## Team pages in the portal

**Register only code you trust.** A team page runs in a same-origin iframe with
no sandbox. It can read and write as the viewing member, including approvals.
Make writes only after an explicit click. For example, a Create item button can
send `POST /api/v1/dossiers` from the page with the member's browser session.

From the repository root, start the [release checks example](../examples/extension/)
with its invented data.

~~~sh
python3 -m http.server 8000 --bind 127.0.0.1 --directory examples/extension
~~~

On the server, add the repeatable flag to your usual serve command.

~~~sh
teuet serve --listen 127.0.0.1:8080 --portal-extension checks=http://127.0.0.1:8000
~~~

Sign in as a member and open Extensions or visit `/#/ext/checks/`.
Each `--portal-extension NAME=URL` adds a tab in command order. Use a unique
name of up to 40 ASCII letters, digits, underscores or hyphens starting with a
letter or digit. The HTTP(S) base may include a path and must omit credentials,
query and fragment. The server keeps registrations in memory. Demo mode and
viewers have no access.

Serve pages and assets with their content types. Use relative paths within
the extension. A visit to `#/ext/checks/reports/today?state=open` loads
`/x/checks/reports/today?state=open` from the portal, which requests
`/reports/today?state=open` under the configured base. The same path also
forwards `POST`, `PUT`, `PATCH` and `DELETE` writes under the existing
same-origin session check, up to a 1 MiB request body (413 above). The back end
receives only `X-Teuet-Member` (with the member name), `Accept` and, on writes,
`Content-Type`. The proxy strips Cookie and Authorization, discards Set-Cookie,
follows no redirects and limits each call to eight seconds and 4 MiB per
response; writes return the upstream status and body (502 when unreachable,
with no retry). Keep the back end private to the server so callers cannot
impersonate a member by setting the header directly.

Writes reach a back end from teuet `v0.20.0`; `v0.19.0` forwards only `GET` and
`HEAD`. Any member can send any of the four write methods to any path under the
base, so check in the back end what `X-Teuet-Member` may change. A 502 does not
prove that nothing changed: the back end may have applied a write before its
answer timed out or exceeded the limit.

Link `/portal.css` and load scripts from same-origin files. The parent sets
`lang` (`en` or `zh`), `data-theme` (`light` or `dark`) and `data-portal-ready`
on the document root. Use the portal classes shown in the example.

- `page extension-page` on the body and `page-title` on the heading.
- `extension-numbers` around `kpi-block` elements with `kpi-label` and `kpi-value`.
  Phones show two numbers per row.
- `extension-filters` around `btn btn-sm` buttons with `aria-pressed` for selection.
- `table stacked-table extension-table` with normal column headings and a matching `data-label`
  on each cell for the phone cards. Use `pill pill-ok`, `pill pill-muted` or
  `pill pill-danger` for status and links for web addresses.
- `error-state` with `role="alert"`, `error-state-msg` and a `btn btn-sm` retry button.

## Give an extension its own account

**Run only extensions you trust.** An extension's L3 token can read other members'
items and leave remarks on them. It cannot change their priority or goal or cancel
them. Use `teuet ask request` to ask the owner for a change.

An extension that writes outside the portal gets its own member and an L3 token of that
member. The space owner makes both in person on the team server:

```sh
umask 077
teuet member set --member tracker --timezone UTC
teuet --text token mint --kind l3 --member tracker --label "tracker extension" > tracker.token
```

The token is printed once. Keep the file private and pass it with `--server`
and `--token-file`, or as a bearer token over HTTP. Use one member
for each extension.

**What it can do.** The token can create items under an existing key result,
write notes and steer its own items. It cannot create objectives or key results, mint or list
tokens, change members, grant authority or change the autonomy policy.
Repositories are registered only at the server itself.

**Approval.** Without an acceptance grant its approval never confirms an item. Do
not add one (`teuet grant add --scope acceptance`).

**Who does the work.** An item it creates belongs to the member `tracker`, whatever
owner the request names. A node takes work of other owners only when its person
turned it on with `teuet setup --serve-team yes`, or registered it with both options
`--accept-from team --quota-sharing team_pool`. One of them alone is not enough, and
without such a node the item waits.

**Who did what.** Every event of its writes names the actor `tracker` with the
kind `l3`, so `teuet events` and the item view tell them from those of others.

**Ending it.** `teuet token list` shows the token. `teuet token revoke <token id>`
ends it at once and touches no other token.

## Commands and data

- **Runtime adapter.** Follow the [stdio protocol](../plugins/runtime/README.md#wire-protocol-v1).
  Start stdout with `{"kind":"runtime","contract_version":"1.0","capabilities":[]}`.
  Pin teuet `v0.20.0` for this contract. The handshake keeps marker `1.0`,
  uses `default_models`, and may report optional `cache_write_read_ratio` and
  `cache_write_read_ratio_1h` values. The node can send an optional
  `probe.effort` string with the model it is qualifying.
  Correlate replies by request ID. Probe without a model turn. Stream events through
  `done`, handle cancellation during a run and require a session ID for resume.
  Advertise optional operations only if implemented. Qualify in a disposable checkout.
- A quota probe can return a `windows` list with `name`, `remaining_percent`,
  optional `resets_at`, and optional `informational` for windows that cannot
  limit the pool. The node supplies `probe.models` when the pool declares models
  and takes the lowest applicable percentage. See [SPEC §12.2](SPEC.md#122-process-model-and-contract-outline).
- **Notifier.** Read one JSON line on stdin.
  The tier is also in `TEUET_NOTIFY_TIER`. Deduplicate retries by optional `delivery_id`.
  Resolve an optional `link` against a trusted origin. Map the optional `recipient`
  member ID to an account in your integration. Each copy names its own recipient.
  For requests without a recipient, use your configured private destination.
  A node runs the same command as `deadman_notifier`, without arguments, to report
  that the server is gone (§8.2). It must then work without the server.
  Emit a notifier handshake like the runtime example with
  kind `notifier`, then `{"accepted":true}` or `{"accepted":false,"reason":"offline"}`.
  A bare result works too. A parsed result takes precedence over exit status.
  Unrecognized output with exit zero can count as success.
- **Message verifier.** The `--verify-message` command reads `on_behalf_of`,
  `source_msg_id`, optional `quote` and `before` as JSON. Verify the paired sender,
  time and any verbatim quote against the original. Only then exit zero with
  `{"verified":true}` within five seconds and 4096 bytes. Steers omit the quote.
  A negative reply may give `reason` as `mismatch` when the message exists but
  fails the check, or `unsupported` when the verifier cannot check that kind of
  message. The refusal shows that reason. Omit `reason` on success. A negative
  reply without a reason, an invalid reply or a failed command also refuses the write.
- **Verifier script.** Run trusted checks via `sh -c` in the worktree. Read
  `TEUET_CHECK_ID` and `TEUET_DELIVERY_SHA256` for context. Exit zero for success.
  For a single repository, `git diff "$TEUET_ITEM_BASE"` compares with the first delivery's recorded base across rebases, landings and reopening, while `fail_on_base` uses the current round's comparison base (§4.11), and the variable is absent if the first base is unknown.
  Missing commands and empty Go test selections can be inconclusive. Passing
  results may be reused by tree, command and item base, so avoid mutable external inputs.
- **Policy pack.** Start with an export. Preserve lineage and provenance. Hash the
  compact, HTML-escaped JSON of `content` as in `internal/genome/archive.go` of the
  source repository.
  Import computes a proposed delta. Evaluation, human approval, forbidden fields
  and dossier pins still apply (§6).

## Clients

- **HTTP.** Use a bearer token or session under `/api/v1`. For example,
  `GET /api/v1/views/attention` returns the caller's attention view. Require
  `contract_version: 9` on versioned views. Send only declared fields; a refused
  body is answered with the field and what was expected, never its value. Durations
  are whole nanoseconds. Check status and `error`/`code` on failure. Some node
  and deadman POSTs wrap success in `result`.
- **Events.** Page `GET /api/v1/events?after=0&limit=100` or subscribe to
  `GET /api/v1/events/stream`. SSE `id` is the decimal cursor, `event` the kind,
  and `data` the JSON row with `cursor` and `event`. Deduplicate by `event.event_id`.
  Save the cursor after processing, including skipped kinds. On reconnect,
  `Last-Event-ID` overrides `after`. Refresh projections because SQLite can resume
  silently at the oldest retained row (§11.2). Viewers get redacted SSE only.
  Concurrent SSE streams are capped per credential (default 4, returning HTTP 429
  with `Retry-After: 1`), and revoking a token closes its active streams.
- **Audit.** Read `items` from `GET /api/v1/audit?after=0&limit=100` (100 rows maximum) and repeat the same filters with `after` set to the decimal string `next_cursor` until it is absent.
- **MCP.** Initialize over stdio, then use `tools/list` and `tools/call`.
  L0 scopes the available tools per credential via `GET /api/v1/views/mcp-tools`,
  and calls to disallowed or unknown tools return JSON-RPC error `-32001`
  (`permission denied`). The joined node uses `next_item`, `heartbeat` and
  `submit`. Select an operator credential explicitly for `progress`, `attention`,
  `findings`, `node_health`, `dispatch`, `steer` or `answer`. Check each
  operation's authority: a listed tool never grants permission.
  To send a live message, call `steer` with arguments like
  `{"DossierID":"d1","Kind":"append_only","Scope":"info","Live":true,"Payload":{"note":"Check logs"}}`.
  Landing, checks and reviews continue after a live message on a delivered item.
  Include `"rework":true` in the payload to take the delivery back. The result's
  `DeliveryTakenBack` flag reports a withdrawal, and `Steer.target_run_id` names
  the running worker targeted by a live message when there is one.
- **Action tokens.** For work requests, steer, answer or finding decisions, use a fresh nonblank
  `action_token` of at most 128 bytes per confirmed intent. After a timeout,
  check `GET /api/v1/actions/{token}` as the same actor before an identical retry.
  Changed requests conflict; another `base_rev` alone is no change. Refresh and reconfirm stale revisions with new keys.
  Verdicts require their own `idempotency_key`. Never put keys or credentials in links.
- **CAS.** Frame bytes as type, NUL, decimal schema version, NUL, body. Compute
  SHA-256 over the frame. As a node or scoped run, POST the digest and size to
  `/api/v1/cas/presign`, then upload to the signed URL. Authorized readers use
  `GET /api/v1/artifacts/{sha256}`. Preserve scanning and digest verification.
  The type decides what the scan refuses ([SPEC §9.5](SPEC.md)).

### Answer an Ask over HTTP

With `teuet`, `curl` and `jq` on your PATH, start in an empty home directory
with a fresh teuet home. Keep this server running in the first terminal.

```sh
teuet init --owner alice
teuet serve --listen 127.0.0.1:8080
```

In a second terminal in the same directory, run the [tracker setup](#give-an-extension-its-own-account).
Tracker requests work from Alice. Her app uses her human token to refuse the
request at `POST /api/v1/asks/{id}/answer` and repeats the same request.

```sh
umask 077
teuet --text token mint --kind human --member alice > alice.token
api=http://127.0.0.1:8080/api/v1
ask=$(teuet --server http://127.0.0.1:8080 --token-file tracker.token --json \
  ask request --to alice --goal "Review the draft" | jq -er .id)
call() {
  printf 'Authorization: Bearer %s\n' "$(cat alice.token)" | curl -fsS -H @- "$@"
}
answer='{"option":"refuse","reason":"No time today","action_token":"draft-1"}'
for attempt in 1 2; do
  call -H 'Content-Type: application/json' -d "$answer" "$api/asks/$ask/answer"
done
call "$api/actions/draft-1"
```

Both replies show `state` as `answered` and `answer_option` as `refuse`.
The lookup returns `found: true`, `kind: ask.answered` and the Ask ID as
`entity_id`. Use a fresh action token for each new decision.

## Checked exchanges

Each JSON block groups wire payloads with the authority and failure for that
exchange. The wrapper keys label the individual payloads.

### Runtime adapter

The configured node agent launches the child under its local account. The
child uses its own vendor credential. This example shows a version check
failure for an unsupported contract version.

```json
{
  "authority": "configured node agent",
  "handshake": {"kind":"runtime","contract_version":"1.0","capabilities":[],"default_models":[{"model":"example-mid","effort":"medium","tier":"mid","cost":10}]},
  "invalid_handshake": {"kind":"runtime","contract_version":"99.0","capabilities":[]},
  "failure": "unsupported plugin contract version"
}
```

### Notifier

The configured service account invokes the notifier: that of the server, or for
`deadman_notifier` that of the node. The child owns its private
destination credential. Here the child declines delivery because its destination
is offline. The handshake is optional.

```json
{
  "authority": "configured service account",
  "handshake": {"kind":"notifier","contract_version":"1.0","capabilities":[]},
  "request": {"recipient":"alice","tier":"P0","text":"Review Ask"},
  "failure": {"accepted":false,"reason":"offline"}
}
```

### Publisher

Nobody on the project has run a publisher on a macOS node yet.

The node starts the publisher command once per call. The publisher prints and
flushes the handshake line before it reads stdin, then reads one JSON request
line and prints one reply line. The handshake is
`{"kind":"publisher","contract_version":"1.0","capabilities":[...],"deliveries":[...]}`.
`capabilities` lists the operations: `publish` and `query` are required,
`withdraw` is optional. `deliveries` lists what the publisher takes: `commit`,
`files` or both. The client refuses a request that is not listed before it sends
it; for a delivery form the error class is `invalid`. The publisher keeps no
state in memory, because every call is a new process. A breaking change of the
contract raises `contract_version`.

Add `comments` to the handshake capabilities to report unresolved comments in
query replies. Report only people the publisher trusts, and never report the
publisher's own replies. Give each comment a stable ID. For example:

```text
{"state":"submitted","external_ref":"change-1","comments":[{"id":"note-1","author":"alice","text":"Could this name be clearer?","version":"outdated","path":"docs/setup.md","line":12}]}
```

An optional `member` holds the author's teuet member ID. The reviewer cannot
decline a comment of the item's owner. An unknown ID counts as none. teuet
keeps whether it was the owner, not the ID.

Version is for display. Later requests for this change may include
`"answers":[{"id":"note-1","decision":"adopt","reason":"Clarify the name in the setup guide."}]`.
Answers repeat while the unresolved comment is reported. Deduplicate by ID if
you use them to reply externally. Opted-in queries allow replies up to 512 KiB.

Install the command as `teuet-publisher-<name>` on the `PATH` of every node
that serves the repository, and give a branch of the repository the target
`<name>=<target>` (see [Setup](SETUP.md)). A branch sends commits. A place
without a checkout, registered with `teuet repo add --external`, sends files.
`target` in a request is the external target of the item's branch or place. How
teuet uses the replies is in [SPEC §12.4](SPEC.md).

| Request | Fields |
|---|---|
| `publish` | `op, op_id, target, delivery`. Create or update the external change and return without waiting for people. `delivery` is `{sha256, commit: {repository, id, base}}` or `{sha256, files: {path}}`, exactly one of the two. `repository` is a local path the node owns, and `id` and `base` are commit IDs in it. `path` is a directory with the delivered files, read-only for the publisher. |
| `query` | `op, op_id, target, external_ref`, and `repository` for a commit or `observe_path` for files. Read the current state. `observe_path` is an empty directory the node owns. `external_ref` is optional: the publisher finds the change from `op_id` and `target` alone, so `publish` writes `op_id` into the external change. |
| `withdraw` | `op, op_id, target, external_ref`, and `repository` or `observe_path` as for `query`. Close the external change if it is still open. The reply `rejected`, or `committed` for a commit, is final; after any other a `query` follows. |

A reply is `{state, external_ref, observed_commit, result_ref, reason,
retry_after_seconds}`. `state` is `submitted`, `committed`, `rejected` or
`unknown`. `submitted` and `committed` carry `external_ref`. `committed` also
carries `result_ref`, the version at the target, and for a commit, never for
files, `observed_commit`. `submitted` may carry `observed_commit` for a commit:
the commit the open change holds now. A call that could not reach the system, was rate
limited or lacked credentials replies `{error: {class, message},
retry_after_seconds}` instead, with class `transient`, `auth` or `invalid`.
That means nothing was learned and the client never reads it as a state.

A `submitted` query for a commit may include
`failed_checks: [{name, commit, summary, url?}]`. The publisher reports all
failed checks of that commit at once, after all checks have finished, each
reported check has failed again on the same commit, and the check of the same
name is not red on the target branch. The publisher holds the credentials and
knows how to check and rerun its CI. Teuet retries nothing. A passing hiccup
causes no rework.

A CI job or publisher reports the checks of a branch that already carries the
landed commits with `teuet branch checks <repository> <commit> pass|fail`. On a
failure, `--failed` takes the failed checks as
`[{"name": "...", "summary": "...", "url": "..."}]`. Report passes too: they end
the failure and tell L0 which later landings can have caused the next one. See
[SPEC §12.4](SPEC.md).

Rules, checked by `teuet publisher check` as far as it can (see below):

- The same `op_id` with the same content takes effect once.
- The same `op_id` with other content updates the open change and returns the
  same `external_ref`, including when the item's goal revision changes or the
  publishing node changes. Find the open change from `op_id` and `target` even
  if its source branch was deleted. Restore the source branch for that change
  as needed. If the change has closed or landed, report its state.
- `unknown` is only for a change whose fate cannot be determined, including an
  `op_id` that was never published. It is not a rejection.
- The publisher has fetched `observed_commit` into `repository` before it
  reports it, because an external merge may rewrite the commit. The node
  compares content itself.
- While a change is open, report `observed_commit` with `submitted` when other
  people can add commits to it, and keep that commit in `repository`. Content
  that differs from the last published commit becomes the delivery of the item
  and is reviewed. Never report a commit from before the last `publish`. Without
  the field, such a commit is noticed only when the change lands.
- For `committed` files a query has written what the target holds now into
  `observe_path`, including changes other people made. The node hashes that
  directory itself; the publisher reports no hash. A publish that is committed
  at once is followed by a query, so only `query` fills `observe_path`.
- Write exactly the published files into `observe_path`: the same relative paths
  and bytes, regular files only, and nothing of your own. An item is confirmed
  only when the directory has the hash of the delivery. Other files become the
  delivery of the item and are reviewed, so a file of your own would be too. An
  empty directory, one over the limits of a bundle, or a file with a secret
  ([SPEC §9.5](SPEC.md)) sends the item back to a worker. Links, email addresses
  and paths are no secrets; the reviewer judges them. When you could not read the target, reply
  with an error instead of `committed`.
- The publisher holds its own credentials, gets none from teuet and never
  prints them.
- `reason` and error messages are untrusted text. The client redacts and bounds
  them.

The client (`NewCommandPublisher` in `internal/plugin`) runs each call under a
deadline, checks the handshake and version, limits the output to 64 KiB, and
rejects unknown states, missing fields and an `observed_commit` that is not a
commit ID. Exit status is not part of the contract; the reply is.

An item over several repositories publishes them one after another. Each is a
change of its own with its own `op_id` and `target`, and the publisher sees the
same requests as for an item with one repository. It is not told about the others.

```json
{
  "authority": "configured node agent",
  "handshake": {"kind":"publisher","contract_version":"1.0","capabilities":["publish","query","withdraw"],"deliveries":["commit","files"]},
  "request": {"op":"publish","op_id":"op-alice-1","target":"example.invalid/alice/project:main","delivery":{"sha256":"<sha256>","commit":{"repository":"/var/lib/teuet/alice-project","id":"<commit>","base":"<base>"}}},
  "reply": {"state":"submitted","external_ref":"change-1"},
  "failure": {"error":{"class":"transient","message":"rate limited"},"retry_after_seconds":30}
}
```

The same for files, with the query that follows:

```json
{"op":"publish","op_id":"op-bob-1","target":"example.invalid/bob/site","delivery":{"sha256":"<sha256>","files":{"path":"/var/lib/teuet/deliveries/bob-site"}}}
{"state":"committed","external_ref":"site-1","result_ref":"version-7"}
{"op":"query","op_id":"op-bob-1","target":"example.invalid/bob/site","external_ref":"site-1","observe_path":"/var/lib/teuet/observed/bob-site"}
{"state":"committed","external_ref":"site-1","result_ref":"version-7"}
```

#### When the target branch has moved on

`rejected` means the change is closed without having landed: a person or the
system at the target declined the delivered content, or the publisher closed it
for `withdraw`. A declined change sends the item back to a worker. A target
branch that advanced after the review says nothing about the content, so it is
no reason to answer `rejected`.

The publisher then replays the delivered commits, `base..id`, onto the new tip
itself and pushes them to the same change for the same `op_id`, as the built-in
publication to a shared Git branch does by itself. It fetches the resulting
commit into `repository` and reports it as `observed_commit`, with `submitted`
while the change is open and with `committed` once it has landed. The node
compares it with the reviewed delivery ([SPEC §12.4](SPEC.md)): the same content
replayed on what landed before is the reviewed delivery, and different content,
such as a conflict resolved by hand, is reviewed as a new delivery.

Only when the publisher cannot replay the delivery without a conflict does it
use the existing way back: it closes the change and answers `rejected` with a
`reason` that names the conflict, which sends the item back to its worker.

L0 takes `failed_checks` only for the delivered commit, `delivery.commit.id`.
Checks that fail on a replayed commit with the same content send nothing back.

#### Check a publisher

The check needs the `teuet` binary and your command, no ledger and no node:

```sh
teuet publisher check ./teuet-publisher-example --target example.invalid/alice/project:main
teuet publisher check ./teuet-publisher-example --target example.invalid/alice/project:main --repository . --publish
```

It prints one line per rule: `passed`, `failed` with what was expected and what
came, or `not checked` with the reason. It exits with 1 when a rule failed, and
`--json` prints the same as data. Your command runs with your environment and
its own credentials, as on a node.

Without `--publish` the check only reads the handshake and sends queries, so a
correct publisher writes nothing outside. The handshake has to arrive within 10
seconds. The target is refused when it is empty; test the malformed targets of
your own system yourself.

When commits and files need differently shaped targets, check one form per run with
`--form commit` or `--form files`; the rules of the other form are then `not checked`.

With `--publish` it creates a change at the target for each listed form, sends
the same content again, then other content, and checks that each publish returns
the original reference. It queries the change and withdraws it.
Use a target where that is welcome. Files are one small text file. Commits add
that file on top of `HEAD` in a temporary clone of `--repository`, so give a
checkout of the project the target belongs to, with `HEAD` at the tip of the
target branch. Otherwise a publisher has to replay the commit, and the query rule,
which expects the published commit itself, fails. The clone has no remote: a
publisher takes the destination from `target`. The check prints one operation
ID per run; the `op_id` of each form is that ID with `-commit` or `-files`
appended, because one operation has one form. What could not be withdrawn is
named at the end, for you to remove.

A check from outside cannot show these rules and lists them as not checked:

- A commit that was merged, unchanged or with changes, is in `repository`.
- A commit other people added to an open change is reported.
- Released files, and later edits to them, are written into `observe_path`.
- A change a person closed is `rejected`; one whose fate is lost is `unknown`.
- A change whose reply was lost is found again, and a rate limit is an error.
- Credentials are never printed.

Play them through once by hand at your target. `TestPublisherContract` in
`internal/plugin/publisher_test.go` of the source repository shows them for the fake.

### Message verifier and verifier scripts

Both commands run under the account that configured the local integration and
have no wire version. The message verifier uses its paired account to check
alice's original message against the chat host's own record of who composed it.
An agent's session transcript cannot tell a person's input from a message
another agent forwarded, so a verifier built on it lets an agent approve in the
owner's name. It exits zero with a negative reply when the message
cannot be verified. The separate acceptance probe runs in the assigned worktree
and records a failed check when the command exits 1.

```json
{
  "authority": "configured local account",
  "request": {"on_behalf_of":"alice","source_msg_id":"msg-1","before":"2026-01-01T00:00:00Z"},
  "failure": {"verified":false,"reason":"mismatch"},
  "probe": {"command":"exit 1","result":"fail"}
}
```

### Policy pack

A human or L3 credential can submit the import proposal. The archive below
uses empty content to illustrate the format and digest. Changing its digest
without changing the content fails local archive validation.

```json
{
  "authority": "human or L3 credential",
  "reply": {
    "format":"teuet.policy_pack/v1","track":"policy_pack","ver":1,
    "sha256":"44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
    "parent_ver":null,"content":{},"diff":{},
    "provenance":{"created_by":"alice","created_by_kind":"human","created_at":"2026-01-01T00:00:00Z"}
  },
  "failure": "policy pack archive sha256 mismatch"
}
```

### HTTP API

Alice uses a human bearer credential to read her attention view at
`https://example.invalid`. Omitting the credential on TCP returns an error.

```json
{
  "authority": "human bearer credential",
  "route": "GET /api/v1/views/attention",
  "reply": {"contract_version":9,"as_of":"2026-01-01T00:00:00Z","owner":[],"l3":[]},
  "failure": {"status":401,"code":"unauthorized"}
}
```

### Events watch

A human or L3 credential can page the event rows. The same row shape
appears in SSE data. The HTTP path carries the version marker. Paging without
credentials on TCP fails.

```json
{
  "authority": "human or L3 bearer credential",
  "route": "GET /api/v1/events?after=0",
  "reply": [{"cursor":1,"event":{"event_id":"ev-1","kind":"dossier.created","entity_kind":"dossier","entity_id":"d1","actor":{"id":"alice","kind":"human"},"at":"2026-01-01T00:00:00Z","detail":{}}}],
  "failure": {"status":401,"code":"unauthorized"}
}
```

### Operator and node MCP

A human or L3 credential selects operator tools. A joined node bearer
credential selects node tools. Both sessions get the same initialization reply.
An unknown method receives a JSON-RPC error.

```json
{
  "authority": "operator or joined node credential",
  "request": {"jsonrpc":"2.0","id":1,"method":"initialize"},
  "reply": {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"teuet","version":"1"}}},
  "invalid_request": {"jsonrpc":"2.0","id":2,"method":"unknown"},
  "failure": {"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"method not found: unknown"}}
}
```

### Action tokens

Alice looks up a token as the same human actor that sent the action. Here
there is no recorded action for that actor and token. The HTTP path carries
the version marker. A scoped run credential is forbidden.

```json
{
  "authority": "same human actor's bearer credential",
  "route": "GET /api/v1/actions/portal:example",
  "reply": {"found":false},
  "failure": {"status":403,"code":"forbidden"}
}
```

### Artifact CAS

A node or scoped run credential can request an upload URL. This request is for
a log with `schema_ver` 1 and body `hello`, framed as 11 bytes. The presign request
uses the HTTP path version and carries the digest of the framed content. A human
credential is forbidden from presigning an upload.

```json
{
  "authority": "node or scoped run bearer credential",
  "route": "POST /api/v1/cas/presign",
  "request": {"sha256":"240c7189763982085dcbeaf3a35e59f472726728beb52e470d730f19afc53e25","size":11},
  "artifact": {"type":"log","schema_ver":1},
  "failure": {"status":403,"code":"forbidden"}
}
```

## Conformance and recipes

Run `teuet extension check KIND COMMAND` with the release binary.
Choose `runtime`, `notifier` or `message-verifier` for KIND.
For example, `teuet extension check runtime ./teuet-runtime-codex --text` checks the adapter handshake.
The notifier and verifier receive the sample requests above. A decline or a valid refusal can pass the exchange.
The check runs the trusted program in a temporary directory with a fresh home and a five-second deadline.
It needs no server or account and opens no connection itself. The program can still access files and the network.
Use `--json` for a machine-readable report. A failed rule gives exit 1. The report lists what needs a live account, model or person as not checked.

Use the tests of the target tag in the source repository as examples. They are not in
the release archive. Under `internal/`, see
`plugin/plugin_test.go` (handshake and notifier), `plugin/verifier_test.go`,
`cli/team_test.go` (message verification), `evolution/pack_test.go`,
`api/api_test.go` (including SSE), `mcp/{server,operator_tools}_test.go`,
`kernel/action_token_test.go` and `cas/cas_test.go`.
Check a publisher with [`teuet publisher check`](#check-a-publisher). The checked transcripts are in `internal/plugin/testdata/transcripts`, and `plugins/publisher/fake` is the reference.
Portable vectors cover the [policy-pack archive](../internal/genome/testdata/policy-pack.json), [forbidden policy field](../internal/genome/testdata/policy-pack-forbidden.json), and [CAS artifact](../internal/cas/testdata/artifact.json).

See [SETUP](SETUP.md) for MCP and the [public extension index](https://github.com/teuet/extensions)
for recipes. All six entries are marked `tested` for the releases listed in
[index.json](https://github.com/teuet/extensions/blob/main/index.json), through
`v0.3.0`. The index marks pending verification `experimental` and failed
conformance on the current release `stale`.

---
name: teuet-setup
description: Join a team from a desktop MCP client, lease and submit work, and diagnose node health.
---

# teuet desktop setup

## 1. Prepare the team and join

Ask the team operator to [register a disposable repository and mint a
single-use invite](../../DEPLOY.md#2-team-single-host). Get the server URL,
your member ID, the registered repository ID, and access to a checkout.
The operator can [create an Objective and Key Result](../../DEPLOY.md#1-solo-local)
for the drill or use an active Key Result. Ask the operator to wait until
your first MCP heartbeat before dispatching the item.

Use a repository and member with no other eligible work during setup.
Arrange for the desktop to be the only worker eligible for the test item.
Joined nodes default to owner-only admission, so another node for the same
member can still compete. Pause any such poller during the drill. If the
machine normally runs a [background service](../../DEPLOY.md#4-onboard-a-node-you-or-a-teammate),
use a separate node registration and teuet home for the desktop profile.
Keep the service stopped during the drill if it can lease the same work.
The deployment guide lists the service install and status commands for
profiles that should keep pulling in the background.

Use the joined desktop node as the verifier for this drill. Keep its
repository checkout and local CAS available when restarting the node.
With remote clients, set the server's
`--cas-url` to a [base URL the desktop can reach](../../DEPLOY.md#31-the-l0-container).
If the server keeps its artifacts [in S3](../../DEPLOY.md#artifacts-in-s3)
(`--cas-url s3://…`, optionally with `--s3-bucket` and `--s3-prefix`), the
desktop must reach the S3 endpoint.

Install teuet and a runtime adapter using the [setup guide](../../SETUP.md).

```sh
teuet version
```

Set `TEUET_HOME` to a new private directory for this desktop, `TEUET_SERVER`
to the server URL, `TEUET_MEMBER` to your member ID, and `TEUET_INVITE_FILE`
to a private file containing the invite. Set `TEUET_REPO` to the mapping
in `repository_id=checkout_path` form. Set `TEUET_RUNTIME_SPEC` to one entry
from the [runtime configuration example](../../DEPLOY.md#node-configuration) with
the runtime's name, its adapter command, a unique pool ID, and models you can
run. Join saves the runtime and the checkout in the new profile's `node.json`.
Install protection for the mapped checkout so doctor can verify it.

```sh
teuet join "$TEUET_SERVER" --member "$TEUET_MEMBER" --token-file "$TEUET_INVITE_FILE" --runtime "$TEUET_RUNTIME_SPEC" --repo "$TEUET_REPO" --install-hooks --no-service --text
```

Read `node_id` from the profile’s `remote.json`. Check local qualification and
repository access.

```sh
teuet node doctor --text
```

## 2. Qualify the pool and lease work

Join and doctor check the local adapter. The node agent publishes the live
credential-pool probe L0 uses for routing. With eligible work still held
back, start the joined node in the foreground.

```sh
teuet node run
```

Set up the operator MCP connection from step 5 and call `progress` with `{}`.
Find your pool under `pools.value` and wait for a fresh successful
`last_probe_at`, `probe_ok: true`, a closed circuit, and an empty or absent
`unavailable` reason. Once the node is healthy, stop the foreground
process with Ctrl+C so it stops pulling. Proceed promptly while the pool
probe is fresh. Wait for the process to exit before starting the MCP client.

Configure your desktop MCP client to launch the following command over
stdio. Give it the same `TEUET_HOME` as the joined profile if you set one.

```sh
teuet mcp
```

1. Connect and list the tools. Call `heartbeat` with `{}` to report the
   desktop node online before pulling.
2. Ask the operator to use `dispatch` on their human MCP connection. Supply
   `kr_id` for the active Key Result, `owner` set to your member ID,
   and `repo_targets` with the registered `repo_id` and `paths_hint`.
   Set the goal and required probe checks in `intent.goal` and
   `intent.acceptance`.
   Each probe has an `id`, `kind: "probe"`, `required: true`, and a command
   in `spec`. For a small change, use `complexity_tier: "S"`. Ask for the
   returned dossier ID.
3. Call `next_item` with `{"OnlyRoles":["worker"]}`. If `Leased` is false,
   check the item's readiness, repository mapping, and pool routing with
   the operator. On success, use `Brief`, `RepoIDs`, and `BaseRefs` to
   prepare your checkout. Keep the run ID, lease epoch, and expiry.
4. Call `heartbeat` about every 30 seconds while working. Send
   `{"Leases":[{"run_id":"RUN_ID","lease_epoch":1}]}` with the leased ID
   and epoch. An `ok` response acknowledges the call. Check that
   `lease_expires_at` on the run actually moves forward before relying
   on a renewal.

To inspect the lease or the verification after submission, set `TEUET_DOSSIER`
to the dossier ID and `TEUET_HUMAN_TOKEN_FILE` to the joined human token
file described in step 5. Find the run by ID under `runs`.

```sh
teuet --server "$TEUET_SERVER" --token-file "$TEUET_HUMAN_TOKEN_FILE" dossier show "$TEUET_DOSSIER" --json
```

## 3. Upload, submit, and verify

1. Commit the change on a work branch under `fleet/` and make that commit
   reachable from the verifier's checkout. For a single repository, stage
   the commit artifact as `commit`, a NUL byte, `1`, another NUL byte, the
   Git commit ID, and a newline. With the commit ID in COMMIT_OID, write
   the frame using `printf 'commit\0001\000%s\n' "$COMMIT_OID"` redirected
   to a temporary file. Compute the SHA-256 digest and size in bytes over
   that entire file. Create the desktop's `$TEUET_HOME/cas` directory
   and move the file to `$TEUET_HOME/cas/<digest>`. Use the bare
   lowercase hexadecimal digest as the filename.
2. Follow the [artifact CAS contract](../../EXTENSIONS.md#artifact-cas).
   Send `POST /api/v1/cas/presign` with JSON fields `sha256` and `size`.
   Authenticate the request with the joined node's `node.token` as a bearer
   credential. It is in the same directory as `human.token`. Upload the
   exact bytes from the local digest file with the returned `method`
   and `url`. Keep the local file for verification.
   The signed URL authorizes this upload. Wait for a successful response
   before submitting.
3. Call `submit` with `RunID`, `LeaseEpoch`, `Outcome: "succeeded"`, and
   `ChangedPaths` for the change. Set `DeliverySHA256` to the frame's
   digest. Include one entry in `Artifacts` with that `sha256` and `size`,
   `type: "commit"`, `schema_ver: 1`, `cas_ref` set to
   `cas:sha256:<digest>`, `retention_class: "evidence"`, and
   `secret_scan: "clean"` for the clean commit envelope.
4. Confirm that the returned run has the expected `id` and `outcome`.
   Restart the foreground node runner with the same `TEUET_HOME` so it
   can lease verification and read the commit envelope from its local CAS.
   If you use a different verifier, place the same digest file in that
   node's local CAS and make the commit reachable from its checkout before
   it leases verification. In the dossier output, check that `artifacts`
   includes the uploaded commit and that each required check in
   `probe_results` passed for its `delivery_sha256`.

## 4. Recover a dropped lease

On a disposable item, terminate the MCP process after leasing and before
submitting. Wait past its last recorded expiry. The next server sweep marks
the run `lease_lost` and makes the item eligible again. A heartbeat for
the expired run can receive an acknowledgment; check the recorded deadline
to confirm it stayed expired. Submitting with the old epoch is rejected.

Before starting the node again to refresh its pool, ask the operator to hold
the item with a blocking Ask. With the same human credentials and dossier
ID set above, the operator can open one like this.

```sh
teuet --server "$TEUET_SERVER" --token-file "$TEUET_HUMAN_TOKEN_FILE" ask open --dossier "$TEUET_DOSSIER" --kind product_tradeoff --question "Resume?" --option resume --option wait --json
```

Keep the `id` from the JSON response. Repeat step 2's foreground pool
qualification and stop the node runner again. Reconnect the MCP client
and send an empty heartbeat. Confirm that `next_item` cannot lease the
held item. Have the operator answer the Ask with `resume` in the inbox
or call `answer` with `{"AskID":"ASK_ID","Option":"resume"}`.
Then call `next_item` again and use the fresh run ID and epoch for
renewal and submission.

## 5. Diagnose node health

Open a separate operator MCP connection. Replace `SERVER_URL` with the team
server URL and `HUMAN_TOKEN_FILE` with the absolute path to the joined
`human.token` file. Its directory is recorded as `token_dir` in
`remote.json` under the joined teuet home.

```json
{
  "mcpServers": {
    "teuet-operator": {
      "command": "teuet",
      "args": ["--server", "SERVER_URL", "--token-file", "HUMAN_TOKEN_FILE", "mcp"]
    }
  }
}
```

Call `node_health` with `{}` and find the joined node by ID. Check its
health and running version against the target version. Look at `strays`,
`bytes`, and `load_average` for a value or an `unavailable` reason.

Run the doctor command from step 1 on the affected machine. **Root process**
entries show PIDs and paths under the node's roots. Compare them with active
runs to identify strays. **Root bytes** entries show where workspaces or
artifact storage are growing. Check **root scan** for visibility limits.
On Unix, read live load on the same machine.

```sh
uptime
```

Compare sustained load with the node's CPU capacity and check which runs
are active.

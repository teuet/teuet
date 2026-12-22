# Design note: one configuration file per machine

Status: design. The implementing item moves the lasting rules into SPEC §8.3 and §9.3 and deletes this note.

A node reads its settings from flags, `node.json`, the joined profile, a JSON argument for the supervisor and the environment. Three of them can be set in two or three places. The target keeps `node.json` as the only place and applies it live.

How this was checked: the target was built in a scratch copy of `4134fb9` and compiles. Line counts are from `make size` on that copy. There, the node agent suite passed except for one assertion about an empty upgrade policy (see Behavior changes), and the join, desktop setup, self-upgrade and single-node delivery drills passed with adapted setup. Live reload of the supervisor passed under the race detector. The CLI unit tests were not converted, and the two-node drill needs a new setup (see Tests). The ledger was not read, so evidence of use is a caller, a test or a document.

## Today

`node_cmd.go`, `node_doctor.go`, `node_service.go`, `node_upgrade.go`, `join.go` and `remote.go` are in `internal/cli`. `config_reload.go`, `agent.go` and `host_l3.go` are in `internal/nodeagent`.

### Settings with more than one place

| Setting | Places, strongest first | Merged in | Proof of use |
|---|---|---|---|
| Runtimes, models, reserve | `--runtime` on run and doctor; `node.json`; `remote.json` | `resolveNodeRunTarget`, then `ResolveNodeConfig` again on reload | README quick start, SETUP example, `join` |
| Concurrency | `--concurrency` on run and doctor; `node.json`; default 1 | same | SETUP, L3 guide |
| Verifier concurrency | `--verifier-concurrency` on run and doctor; `node.json`; CPU default | same, then `effectiveVerifierLimit` | SPEC §4 |
| Repository checkouts | `--repo` on run and doctor; `remote.json` | `resolveNodeRunTarget` | README, `join` |
| Hosted supervisor | `--host-l3 JSON` on run, on doctor and on service, which copies it into the unit file | `parseHostL3Spec`, called from three commands | L3 guide |
| Personal config isolation | `--isolate-user-config` on run and on doctor | nowhere: doctor believes its own flag | SETUP step 4 |
| Server and token file | global flags; the same flags after `node run`, `doctor`, `upgrade`; `remote.json` | `withOverrides`, `resolveTarget` | DEPLOY |
| Node token | `--token-file`; joined token; `TEUET_NODE_TOKEN`; `nodes/<id>.token` | `resolveTarget`, `loadNodeToken` | the variable: only its two help texts; tests just clear it or check that it is stripped |

Three booleans (`RuntimesFixed`, `ConcurrencyFixed`, `VerifierConcurrencyFixed`) exist in the CLI and again in `nodeagent.Config`. They only record that a flag beat the file.

### Settings with one place

| Setting | Place | Read by | Proof of use |
|---|---|---|---|
| Upgrade policy, pinned version | `--upgrade-policy` | `ParseUpgradePolicy`, `checkUpgrade` | SETUP step 5, upgrade drill |
| Release address | `--release-url` | `nodeUpgrader` | drill only; already a hidden test hook on `node upgrade` |
| Dead-man check in the node | `--deadman-notifier` | `runNodeAgent` | SPEC §7.4, no test |
| Heartbeat, probe and poll interval | three flags | `Agent.Run` | integration tests; the heartbeat flag is in the SPEC parameter table |
| Drain timeout, worktree directory | `--drain-timeout`, `--worktree-dir` | `Agent.Run`, `runNodeAgent` | **none**: no document, test or script passes them |
| Node ID | `--node`; `remote.json` is the default | `resolveNodeRunTarget` | README; a ledger home can hold several nodes |
| One-shot run | `--once`, `--accept-only` | `runNodeAgent` | SPEC §9.3 |
| Home | `--home` or `TEUET_HOME` | `runCLI` | everywhere |
| Vendor CLI path | `TEUET_CLAUDE_BIN` and similar | the adapters | runtime README |
| Session of the supervisor | `TEUET_HOST_L3_MEMBER`, `TEUET_L3_SESSION` | `host_l3.go` sets them, the CLI reads them | hosted sessions |

### What is live today

`sendHeartbeat` calls `maybeReloadConfig`, which applies runtimes and both limits as a whole or not at all. Everything else needs a restart.

A machine with a hosted supervisor runs two processes on one home: workers and host. Both read `node.json`.

## Target

### The file

`<home>/node.json`, mode 0600. It holds no credential. All keys are existing settings.

```json
{
  "runtimes": [{"name": "claude", "command": "teuet-runtime-claude", "pool_id": "alice-claude",
    "reserve": 10, "models": [{"name": "claude-opus", "tier": "strong"}]}],
  "repo_roots": {"<repository id>": "/path/to/checkout"},
  "concurrency": 4,
  "verifier_concurrency": 1,
  "upgrade_policy": "pinned v0.9.0",
  "isolate_user_config": false,
  "deadman_notifier": "/path/to/notifier",
  "host_l3": {"member": "alice", "runtime": "claude", "resume_args": ["--continue"], "context_window": 200000}
}
```

```go
type NodeConfig struct {
	Runtimes            []RuntimeSpec
	RepoRoots           map[domain.ID]string
	Concurrency         int // omitted: 1
	VerifierConcurrency int // omitted: from the CPU count
	UpgradePolicy       UpgradePolicy // omitted: notify
	IsolateUserConfig   bool
	DeadmanNotifier     string
	HostL3              *HostL3Spec
}

func ParseNodeConfig(data []byte) (NodeConfig, error)              // strict decode, one validation
func (c NodeConfig) ForProcess(hosting bool) (NodeConfig, error)   // workers or supervisor
func (c NodeConfig) needsRestart(next NodeConfig) error            // names the changed setting
func (p *UpgradePolicy) UnmarshalText(raw []byte) error            // replaces ParseUpgradePolicy
func readNodeConfig(home string) (NodeConfig, error)               // a missing file is {}
```

The CLI embeds `NodeConfig` in `nodeRunConfig` instead of copying its fields. Start, reload and doctor use the same parser. No step merges two sources, so no precedence rule is left.

`join` writes `runtimes` and `repo_roots` here. If the file already declares runtimes it keeps them, because they carry models and costs that discovery cannot know. This is the result today's precedence gives. `remote.json` keeps the connection: server, member, node, token directory, credential binding and the notifier of the separate `teuet deadman` command.

### Flags that stay

| Flag | Reason |
|---|---|
| `--home`, or `TEUET_HOME` | finds the file |
| global `--server`, `--token-file` | find the ledger and the credential, which stays outside the file |
| `--node` | which node of a ledger home this process is |
| `--host-l3`, now without a value | which of the two processes this is |
| `--once`, `--accept-only` | one run of one process |

The three interval flags and `--release-url` stay as hidden test hooks through the existing `options.hide`. Without them the drills would wait for 30-second heartbeats.

`node run --host-l3` hosts the supervisor and takes no worker leases. `node run` runs workers and ignores `host_l3`. `node service install --host-l3` installs the first form.

### What applies live

| Setting | Applies |
|---|---|
| Runtimes, models, reserve, both limits | next heartbeat, as today |
| `upgrade_policy` | next upgrade check |
| `isolate_user_config` | next run |
| `host_l3`: `wake_command`, `context_policy`, `context_window` | next heartbeat |
| `host_l3`: `model`, `effort`, `extra_args`, `resume_args`, `dir` | next launch of the session; a live session is not killed for them |

| Setting | Why it still needs a restart |
|---|---|
| `host_l3` `member`, `runtime`, or removing the section | the lease, the registered instance, the session name and the launch record belong to them |
| `repo_roots` | registration is checked and Git protection installed before the first lease, and running work reads the map |
| `deadman_notifier` | the check is one background loop started with the process |
| `--node`, server, token | they are the identity of the process |

A change that needs a restart is refused like any invalid file: nothing is applied, the reason names the setting, and it is logged once. A worker also reports it on the heartbeat. A host process reports only in its log, as today, because L0 ignores config errors from a separate host. Each process checks only its own part, so a new `host_l3` member never blocks the workers.

`node upgrade` and the automatic upgrade replace the binary all processes share. Only the worker process does it. Two processes doing it would overwrite the saved previous binary and break `--rollback`.

## Removed

Lines are production lines in today's code.

| What | Where | Lines |
|---|---|---|
| Flag parsing, copies and checks: `parseNodeRunArgs` 75 to 33, `parseNodeDoctorArgs` 50 to 10 | `node_cmd.go`, `node_doctor.go` | 82 |
| `ResolveNodeConfig`, `ValidateConcurrency`, `rawNodeConfig` | `config_reload.go` | 53 |
| Three-way merge in `resolveNodeRunTarget`, 59 to 33 | `node_cmd.go` | 26 |
| `nodeRunConfig` fields that repeat the file, 33 to 12 | `node_cmd.go` | 21 |
| `parseHostL3Spec` | `node_cmd.go` | 16 |
| `nodeIdentityArgs` | `node_upgrade.go` | 13 |
| Branches for fixed settings and value copies in `maybeReloadConfig`, 161 to 146 | `config_reload.go` | 15 |
| Supervisor JSON in the service unit | `node_service.go` | 12 |
| Doctor warning about a mixed process | `node_doctor.go` | 7 |
| `loadNodeToken`, `TEUET_NODE_TOKEN`, its removal from child environments | `node_cmd.go`, `plugin/errors.go` | 7 |
| `runtimes` and `repo_roots` in `remote.json` | `remote.go` | 2 |

Flags removed from `node run`: `--runtime`, `--repo`, `--concurrency`, `--verifier-concurrency`, `--upgrade-policy`, `--isolate-user-config`, `--deadman-notifier`, `--drain-timeout`, `--worktree-dir`, and the second `--server` and `--token-file`. Doctor and upgrade lose their copies. The drain limit stays 20 minutes and worktrees stay in `<home>/worktrees`.

State removed: the three fixed booleans in both structs, `configuredVerifierConcurrency` and `initialRuntimes`. The parsed start file takes the place of `initialRuntimes`.

The prototype adds the validation, `ForProcess`, `needsRestart` and the write in `join`. The measured result, additions included:

| Group | Before | After |
|---|---|---|
| `internal/cli` | 10,595 | 10,402 |
| `internal/nodeagent` | 8,076 | 8,020 |
| `internal/kernel`, `internal/plugin` | 24,266 | 24,264 |
| All production code | 82,626 | 82,375 |

That is **251 lines less**.

Considered and kept: `remote.json`, because every CLI command of a person reads it and most never run a node. `ParseRuntimeSpec` with its short form, because `join --runtime` uses it.

## Behavior changes

### What an operator does once

Before 1.0 old flags are not accepted. An old flag ends the process with a usage error. An old `remote.json` is refused with the name of the unknown key.

1. With the old binary: `teuet node service uninstall --host-l3 '<old JSON>'`, then stop the worker. Nodes that upgrade automatically must be stopped too, because their process would restart with the old flags.
2. Move `runtimes` from `remote.json` to `node.json`, unless `node.json` already has them. Move `repo_roots` as well. Both keep their name and form.
3. Move each removed flag to the key of the same name. The JSON of `--host-l3` becomes the value of `host_l3`.
4. Install the new binary and run `teuet node doctor`. It validates the whole file.
5. `teuet node service install`, and `teuet node service install --host-l3` for the supervisor.

If step 2 is forgotten, `node upgrade` runs the new doctor, which fails, and the old binary stays.

### Cases where two paths disagree today

| Case | Today | Stays |
|---|---|---|
| Host installed as a service | passes no `--concurrency 0`, so it also takes worker leases, against the L3 guide | the host takes none |
| Workers and supervisor in one process | allowed; doctor warns that it drains workers | gone: use two processes |
| `teuet --server … node doctor` | the global flags are ignored | they are used, as in `node run` |
| Doctor without the flags of `node run` | checks other settings than the node uses | both read the file |
| Host process with declared runtimes | qualifies all of them and never leases a run | it qualifies none |
| Host process with policy `auto` | upgrades the shared binary beside the worker | the worker does it; a machine that only hosts is upgraded by hand |
| Service name of the host | `teuet-node-l3-<member>` | `teuet-node-l3`: a machine hosts one, and uninstall works after the member changed |
| Empty text as upgrade policy | means `notify` | refused; leave the key out |
| Several nodes in one ledger home | each had its own flags | they share the file; a node with other settings joins from its own home |

### Goals from the command line while a supervisor is hosted

**Cause.** `plannerLease` in `kernel/host_l3.go` asks for the session proof on every planner write. It exempts a person only when the request came from a browser session. `kr add` with alice's own token carries no proof and gets `stale_epoch`.

**The check protects nothing there.** `CreateObjective`, `CreateKeyResult`, `SetObjectivePriority`, `SetObjectiveEmergency` and `RenumberObjectives` already refuse every actor that is not a person. An L3 credential cannot call them, with or without a proof. For the other goal edits only the L3 credential needs the fence.

**Change.** The two create functions use `write` instead of `plannerWrite`. The other goal edits go through the existing helper `restructure`, which asks for a proof only from an L3 credential:

```go
_, err := mutate(ctx, s, actor, actor.Kind == domain.PrincipalL3, …)
```

Alice then types these in her own terminal, with her joined profile and without `TEUET_L3_SESSION`: `objective add|edit|close|reopen|priority|emergency|renumber`, `kr add|edit|close|reopen|move`, `alias set` and `okr prune --apply`. She reads no session file, and the lease of the supervisor is untouched.

**One active dispatcher stays.** Creating, steering, moving and claiming items, verdicts and the journal still need the proof with every bearer token, including alice's. The portal exemption stays as it is. A supplied proof is always checked, so a replaced supervisor that still sends its old session is refused for goals too. Measured: with only the assertions changed that a person without a proof cannot change goals, the kernel and API suites pass.

**Rejected:** dropping the proof for all writes of a person. It would delete the browser marker, about 10 lines. But a supervisor started by hand with a person's token would no longer be fenced from dispatch, which `TestBearerWritesStillNeedL3Session` protects on purpose.

**Accepted risk:** a process that holds alice's token and no session can now change goals. SPEC §8.3 already says L0 cannot tell such a process from alice, and it could already select a new writer.

## Tests

Merge or delete:

- `TestNodeRunConfigPrecedence` (108 lines) goes: there is no precedence.
- `TestNodeRunVerifierConcurrency`, `TestParseHostL3SpecContextPolicy` and the four parser tests in `cli/host_l3_test.go` become one table for `ParseNodeConfig`.
- `TestNodeServiceRendersSystemdUnitHostL3` and the launchd twin become one case each in the tests without a supervisor.
- `TestMixedHostAndWorkersWarns` and `TestMergeEnvKeepsNodeTokenOutOfChildren` go with their subject.

Write before the change, green on today's code:

- A second `join` on a home whose `node.json` declares models leaves the node running with those models.
- An L3 credential without a proof is refused for objective edit, close, KR move and alias. Only KR edit is covered today.

Write with the change:

- A host process applies a new model and window, and refuses a new member, a new runtime and a removed section. Its worker limit stays 0.
- A worker refuses changed `repo_roots`, and ignores a changed `host_l3`.
- `upgrade_policy` and `isolate_user_config` change without a restart.
- Global `--server` and `--token-file` reach `node doctor`, and the doctor that an upgrade starts.
- A person without a proof can run each goal command in hosted, manual and paused mode, and still cannot create an item with a bearer token. This reverses assertions in `TestStalePlannerCannotWrite`, `TestL3SessionHTTP`, `TestL3HostPullHTTP` and `TestLocalPlannerSession`.

Harness: `startNode` writes `node.json` instead of passing flags. `TestM2WatchAndNodeProcesses` runs two nodes with different runtimes in one ledger home, so its second node must join from its own home.

The setup skill overwrites `node.json` with a file that holds only `runtimes`. That would now drop `repo_roots`. It passes the same declaration to `join --runtime` instead, which already accepts JSON, and the extra step goes.

## Steps

| Commit | Content | Production lines |
|---|---|---|
| 1. `kernel: let a person change goals beside a hosted supervisor` | the two create functions, `restructure`, L3 guide, SPEC §8.3 | -1 |
| 2. `node: read worker settings only from node.json` | the file, `join`, doctor, upgrade, flags, live policy and isolation, harness, README, SETUP, DEPLOY, the skill. `--host-l3 JSON` still works and already implies no worker leases | about -200 |
| 3. `node: declare the hosted supervisor in node.json` | `host_l3`, `--host-l3` without a value, service, live supervisor settings, L3 guide, SPEC §8.3 and §9.3, delete this note | about -50 |

The total of -251 is measured. The split between commits 2 and 3 is an estimate. Commit 1 does not depend on the others and can ship first.

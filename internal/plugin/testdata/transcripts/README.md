# Plugin transcripts

Run the local adapter replay and notifier fixtures from the repository root.

```sh
go test ./internal/plugin -run '^(TestAdapterTranscriptsSessionResumeCancelTerminal|TestNotifierReplyFormsAndExitFallback)$' -v
```

Each adapter file is a separate stdio session. The adapter writes the opening
handshake. The host sends lines with an `op`, and the adapter sends lines with a
`type`. The runner supplies a fresh temporary `cwd` for each file.

In the session transcript, the host cancels after receiving the recorded progress
event. The next resume uses the session ID from the first start and must succeed
on the same adapter process. An `exit` or `error` event is delivered to the
caller, and the separate `done` frame completes the operation. The EOF
transcript intentionally ends before `done`.

Extension authors can run the same cases with a standalone adapter in a
deterministic fixture mode. The binary is invoked without arguments. It should
report a session ID and exit code 0 for start and resume, emit a progress event
and stay active until cancellation for the cancellation request, and report a
failure-class error event for the error request. The runner supplies the
adapter's session ID on resume and allows additional events such as usage. In the
EOF case the runner relays the adapter's output and closes the host's stream
before forwarding `done`. The host validates the handshake and accepts
adapter-specific capabilities.

The request environment selects deterministic modes in the repository's fake
runtime. Other adapters can use the recorded prompts to select their own
fixture behavior.

```sh
TEUET_TEST_ADAPTER=/absolute/path/to/adapter go test ./internal/plugin -run '^TestAdapterTranscriptsAgainstExternalOptIn$' -v
```

The notifier files record stdout for the two JSON reply forms. The same test
runs a silent command with exit codes 0 and 7 to check the fallback.

The `publisher-*.jsonl` files are checked publisher exchanges. A line is either
`{"control":[...]}`, which plays the external side through the fake's control
arguments, or `{"in":request,"out":reply}`. `$REPO`, `$COMMIT` and `$BASE` stand for
a repository the test creates, and `$OBSERVED` for any commit ID.

```sh
go test ./internal/plugin -run '^TestPublisherContract$' -v
TEUET_TEST_PUBLISHER=/absolute/path/to/publisher go test ./internal/plugin -run '^TestPublisherContract$' -v
```

Another publisher is held to the replies' `state` only, and transcripts with controls are skipped.

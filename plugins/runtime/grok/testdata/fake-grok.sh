#!/bin/sh
# Fake grok CLI for adapter tests. It never contacts a network. It replays
# streaming-json lines shaped like the documented headless output and records
# what the adapter passed in. Behavior is selected with FAKE_GROK_SCENARIO.

if [ "$1" = "--help" ]; then
  help='Usage: grok [OPTIONS] [PROMPT]... [COMMAND]
      --add-dir <DIR>
      --always-approve
      --cwd <CWD>
  -m, --model <MODEL>
      --output-format <OUTPUT_FORMAT>  [possible values: plain, json, streaming-json]
      --prompt-file <PATH>
  -r, --resume [<SESSION_ID_OR_TITLE>]
      --reasoning-effort <EFFORT>  [aliases: --effort]
  -s, --session-id <SESSION_ID>'
  if [ -n "$FAKE_GROK_HELP_DROP" ]; then
    printf '%s\n' "$help" | grep -v -- "$FAKE_GROK_HELP_DROP"
  else
    printf '%s\n' "$help"
  fi
  exit 0
fi

if [ -n "$FAKE_GROK_ARGV" ]; then
  printf '%s\n' "$@" > "$FAKE_GROK_ARGV"
fi

prompt_file=
cwd=
session=
while [ $# -gt 0 ]; do
  case "$1" in
    --prompt-file) prompt_file=$2; shift 2 ;;
    --cwd) cwd=$2; shift 2 ;;
    --session-id|-r) session=$2; shift 2 ;;
    *) shift ;;
  esac
done

if [ -n "$FAKE_GROK_PROMPT_PATH" ]; then
  printf '%s' "$prompt_file" > "$FAKE_GROK_PROMPT_PATH"
fi
if [ -n "$FAKE_GROK_PROMPT_COPY" ]; then
  cp "$prompt_file" "$FAKE_GROK_PROMPT_COPY"
fi
if [ -n "$FAKE_GROK_ENV" ]; then
  {
    printf 'GIT_TERMINAL_PROMPT=%s\n' "$GIT_TERMINAL_PROMPT"
    printf 'PWD=%s\n' "$(pwd -W 2>/dev/null || pwd -P)"
  } > "$FAKE_GROK_ENV"
fi

if [ "$TEUET_QUALIFY_PROBE" = "1" ]; then
  cd "$cwd" || exit 1
  printf 'teuet-probe-workspace-ok\n' > probe_workspace.txt
  sh -c "printf 'part1' > probe_compound.txt && printf '%s\n' '-part2' >> probe_compound.txt"
  git add probe_workspace.txt probe_compound.txt
  git -c user.name=teuet-probe -c user.email=probe@example.invalid commit -m "teuet qualification probe" >/dev/null || exit 1
fi

if [ -n "$FAKE_RUNTIME_STDERR" ]; then
  printf '%s\n' "$FAKE_RUNTIME_STDERR" >&2
fi

case "$FAKE_GROK_SCENARIO" in
  no_cost)
    printf '%s\n' '{"type":"text","data":"Done."}'
    echo '{"type":"usage","messageId":"resp_1","stopReason":"end_turn","usage":{"input_tokens":100,"output_tokens":25,"cache_read_input_tokens":50,"cache_creation_input_tokens":0,"reasoning_tokens":0}}'
    printf '{"type":"end","stopReason":"end_turn","sessionId":"%s","requestId":"req-2","usage":{"input_tokens":100,"cache_read_input_tokens":50,"cache_creation_input_tokens":0,"output_tokens":25},"num_turns":1}\n' "$session"
    ;;
  incomplete)
    echo '{"type":"text","data":"Partial."}'
    printf '{"type":"end","stopReason":"end_turn","sessionId":"%s","requestId":"req-3","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12},"usage_is_incomplete":true}\n' "$session"
    ;;
  result_shape)
    printf '{"type":"result","subtype":"success","is_error":false,"result":"Done.","session_id":"%s","usage":{"input_tokens":7,"output_tokens":3,"total_tokens":10},"total_cost_usd":0.5}\n' "$session"
    ;;
  bare_result)
    echo '{"result":"Done.","usage":{"inputTokens":0,"outputTokens":0},"total_cost_usd":0}'
    ;;
  quota_event)
    echo '{"type":"thought","data":"Starting."}'
    echo '{"type":"error","message":"Request failed: usage limit reached, try again at 2026-12-10T14:30:00Z"}'
    exit 1
    ;;
  quota_plain)
    echo "Error: You've reached your free Grok Build usage limit for now. Get a subscription for much higher limits, or try again later." >&2
    exit 1
    ;;
  rate_429)
    echo '{"type":"error","message":"upstream returned 429"}'
    exit 1
    ;;
  auth)
    echo '{"type":"error","message":"Couldn'"'"'t start session: Unauthorized (401)"}'
    exit 1
    ;;
  auth_exit0)
    echo 'You are not signed in. Run grok login.'
    exit 0
    ;;
  refusal)
    echo '{"type":"text","data":"I cannot help with that."}'
    printf '{"type":"end","stopReason":"refusal","sessionId":"%s","requestId":"req-4"}\n' "$session"
    ;;
  no_end)
    echo '{"type":"text","data":"alice wrote unauthorized"}'
    ;;
  crash)
    echo '{"type":"text","data":"Working..."}'
    echo 'panic: something broke at main.go:429' >&2
    exit 2
    ;;
  hang)
    # Start slowly enough to catch a timeout that fires before the child exists.
    sleep 1
    sleep 30 &
    if [ -n "$FAKE_GROK_CHILD_PID" ]; then
      tmp="${FAKE_GROK_CHILD_PID}.tmp"
      if [ -r "/proc/$!/winpid" ]; then
        cat "/proc/$!/winpid" > "$tmp"
      else
        printf '%s' "$!" > "$tmp"
      fi
      mv "$tmp" "$FAKE_GROK_CHILD_PID"
    fi
    wait
    ;;
  *)
    echo '{"type":"thought","data":"Analyzing the directory structure..."}'
    echo '{"type":"tool_call","toolCallId":"call_1","title":"Read","kind":"read","status":"in_progress","toolName":"read_file","rawInput":{"path":"README.md"},"content":[],"locations":[]}'
    echo '{"type":"tool_call_update","toolCallId":"call_1","status":"completed","content":[],"rawOutput":{"lines":1},"locations":[]}'
    printf '%s\n' '{"type":"text","data":"Done."}'
    echo '{"type":"usage","messageId":"resp_1","stopReason":"end_turn","usage":{"input_tokens":812,"output_tokens":45,"cache_read_input_tokens":4000,"cache_creation_input_tokens":0,"reasoning_tokens":0}}'
    printf '{"type":"end","stopReason":"end_turn","sessionId":"%s","requestId":"req-1","usage":{"input_tokens":812,"cache_read_input_tokens":4000,"cache_creation_input_tokens":0,"output_tokens":45,"reasoning_tokens":0,"total_tokens":4857},"num_turns":3,"total_cost_usd":0.0127}\n' "$session"
    ;;
esac
exit 0

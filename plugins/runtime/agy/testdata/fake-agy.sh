#!/bin/sh

if [ "$1" = "usage" ]; then
  case "$FAKE_AGY_USAGE_SCENARIO" in
    missing)
      exit 1
      ;;
    bad_shape)
      printf 'not\tthe\texpected\tshape\n'
      exit 0
      ;;
    *)
      # Verbatim real agy-cli "usage" output (dossier id-23EOEEXZ43R4372C6G3IG6HVAZ,
      # captured 2026-12-18): tab-separated, one row per model family and window.
      printf 'Gemini Models\tWeekly Limit Remaining\t0%%\t2026-12-20T00:30:20Z\n'
      printf 'Gemini Models\tFive Hour Limit Remaining\tdisabled\t\n'
      printf 'Claude and GPT models\tWeekly Limit Remaining\t92%%\t2026-12-25T06:43:24Z\n'
      printf 'Claude and GPT models\tFive Hour Limit Remaining\t84%%\t2026-12-18T11:43:24Z\n'
      exit 0
      ;;
  esac
fi

if [ "$1" = "--help" ]; then
  help='Usage: agy [OPTIONS]
  --output-format <FORMAT>
  --input-format <FORMAT>
  --model <MODEL>
  --mode <MODE>
  --dangerously-skip-permissions
  --add-dir <DIR>
  -p, --prompt <PROMPT>
  --conversation <ID>'
  if [ -n "$FAKE_AGY_HELP_DROP" ]; then
    printf '%s\n' "$help" | grep -v -- "$FAKE_AGY_HELP_DROP"
  else
    printf '%s\n' "$help"
  fi
  exit 0
fi

if [ -n "$FAKE_AGY_ARGV" ]; then
  printf '%s\000' "$@" > "$FAKE_AGY_ARGV"
fi
if [ -n "$FAKE_AGY_ENV" ]; then
  printf '%s\n%s\n' "$(pwd -W 2>/dev/null || pwd -P)" "$GIT_TERMINAL_PROMPT" > "$FAKE_AGY_ENV"
fi

conversation=2ea6424d-1dcc-4c03-b4cf-65de909869c0
while [ $# -gt 0 ]; do
  case "$1" in
    --conversation) conversation=$2; shift 2 ;;
    -p) shift 2 ;;
    *) shift ;;
  esac
done

if [ "$TEUET_QUALIFY_PROBE" = "1" ]; then
  printf 'teuet-probe-workspace-ok\n' > probe_workspace.txt
  sh -c "printf 'part1' > probe_compound.txt && printf '%s\n' '-part2' >> probe_compound.txt"
  git add probe_workspace.txt probe_compound.txt || exit 1
  git -c user.name=teuet-probe -c user.email=probe@example.invalid commit -m 'teuet qualification probe' >/dev/null || exit 1
fi

if [ -n "$FAKE_RUNTIME_STDERR" ]; then
  printf '%s\n' "$FAKE_RUNTIME_STDERR" >&2
fi

case "$FAKE_AGY_SCENARIO" in
  auth)
    echo '{"event":"result","status":"error","error":{"message":"Please sign in to continue.","code":401}}'
    exit 0
    ;;
  quota_stderr)
    echo 'Request failed: upstream returned 429' >&2
    exit 1
    ;;
  hang)
    sleep 30 &
    printf '{"event":"init","conversation_id" : "%s"}\n' "$conversation"
    wait
    exit 0
    ;;
esac

printf '{"event":"init","conversation_id" : "%s"}\n' "$conversation"
case "$FAKE_AGY_SCENARIO" in
  quota)
    echo '{"event":"result","status":"error","message":"Usage limit reached. Try again at 2026-12-10T14:30:00Z."}'
    ;;
  failure)
    echo '{"event":"result","status":"failed","message":"Could not finish the turn."}'
    ;;
  no_result)
    echo '{"event":"message","role":"assistant","text":"alice wrote unauthorized"}'
    ;;
  no_usage)
    echo '{"event":"result","status":"success"}'
    ;;
  *)
    echo '{"event":"message","role":"assistant","text":"The rate limit docs are updated."}'
    printf '{"event":"result","status":"success","conversation_id":"%s","usage":{"input_tokens":12,"output_tokens":8},"total_cost_usd":0.002}\n' "$conversation"
    ;;
esac

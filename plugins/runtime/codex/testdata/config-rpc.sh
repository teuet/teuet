if [ "$1 $2 $3" = "app-server --listen stdio://" ]; then
  IFS= read -r init
  printf '%s\n' '{"id":1,"result":{}}'
  IFS= read -r ready
  IFS= read -r request
  case "$request" in *'"method":"config/read"'*) ;; *) exit 1 ;; esac
  empty='{"id":2,"result":{"config":{}}}'
  printf '%s\n' "${MOCK_CODEX_CONFIG:-$empty}"
  exit 0
fi

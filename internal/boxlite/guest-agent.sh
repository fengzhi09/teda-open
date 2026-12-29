#!/bin/sh
set -eu
umask 077
export HOME=/teda/home
export CODEX_HOME=/teda/home/.codex
export XDG_CONFIG_HOME=/teda/home/.config
export XDG_DATA_HOME=/teda/home/.local/share
export NO_BROWSER=1
export PATH=/opt/bin:/usr/local/bin:/usr/bin:/bin
cd /teda/work
if [ "${2:-}" = mcp ]; then
    printf '%s\n' '{"mcpServers":[{"name":"teda","type":"http","url":"http://127.0.0.1:9187/mcp","headers":[]}]}' >"$HOME/mcp.json"
else
    printf '%s\n' '{"mcpServers":[]}' >"$HOME/mcp.json"
fi
case "$1" in
    codex)
        agent=codex-acp
        export CODEX_PATH
        CODEX_PATH=$(command -v codex)
        mkdir "$CODEX_HOME"
        # Supply local metadata so Codex does not emit a fallback warning as ACP assistant text.
        cat > "$CODEX_HOME/teda-models.json" <<'MODELS'
{
  "models": [{
    "slug": "teda",
    "display_name": "TEDA",
    "base_instructions": "Work on the delegated coding task within the supplied scope and tool permissions.",
    "supported_reasoning_levels": [],
    "shell_type": "unified_exec",
    "visibility": "list",
    "supported_in_api": true,
    "priority": 99,
    "default_reasoning_summary": "auto",
    "support_verbosity": false,
    "include_apps_usage_instructions": false,
    "web_search_tool_type": "text",
    "truncation_policy": {"mode": "bytes", "limit": 10000},
    "context_window": 272000,
    "max_context_window": 272000,
    "experimental_supported_tools": []
  }]
}
MODELS
        cat > "$CODEX_HOME/config.toml" <<'CONFIG'
model = "teda"
web_search = "disabled"
model_provider = "teda"
model_catalog_json = "/teda/home/.codex/teda-models.json"
[model_providers.teda]
name = "TEDA"
base_url = "http://127.0.0.1:9187/v1"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
CONFIG
        ;;
    mcode)
        agent='mcode acp'
        MCODE_PROVIDER_API_KEY=guest-placeholder mcode provider add --name TEDA \
            --api-format openai-completions --base-url http://127.0.0.1:9187/v1 \
            --model teda --context-limit 128000 --output-limit 8192 --use >&2
        ;;
    *) exit 64 ;;
esac
prompt=$(cat)
acpx --format json --agent "$agent" --mcp-config "$HOME/mcp.json" --deny-all sessions new --name teda
exec acpx --format json --agent "$agent" --mcp-config "$HOME/mcp.json" --deny-all prompt -s teda -- "$prompt"

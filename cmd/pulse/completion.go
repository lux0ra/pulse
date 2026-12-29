package main

import (
	"fmt"
	"strings"
)

func completionScript(shell string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash":
		return bashCompletionScript, nil
	case "zsh":
		return zshCompletionScript, nil
	case "fish":
		return fishCompletionScript, nil
	default:
		return "", fmt.Errorf("unsupported shell %q (use: zsh, bash, or fish)", shell)
	}
}

const bashCompletionScript = `# bash completion for pulse
# Add to ~/.bashrc: eval "$(pulse completion bash)"
_pulse_completions() {
  local cur prev cmds
  COMPREPLY=()
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"
  cmds="get post put patch delete head options inspect diff run spec gql ws load watch dns batch from-curl import-postman import-har mcp hook history cache stats update completion tui help version"

  if [[ ${COMP_CWORD} -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "${cmds} --help --help-agent --version" -- "${cur}") )
    return 0
  fi

  case "${COMP_WORDS[1]}" in
    mcp)
      if [[ ${COMP_CWORD} -eq 2 ]]; then
        COMPREPLY=( $(compgen -W "status install uninstall config" -- "${cur}") )
      elif [[ ${COMP_CWORD} -eq 3 && ( "${prev}" == "install" || "${prev}" == "uninstall" ) ]]; then
        COMPREPLY=( $(compgen -W "antigravity codex claude cursor vscode windsurf opencode all" -- "${cur}") )
      fi
      ;;
    hook)
      if [[ ${COMP_CWORD} -eq 2 ]]; then
        COMPREPLY=( $(compgen -W "status install uninstall check" -- "${cur}") )
      elif [[ ${COMP_CWORD} -eq 3 && ( "${prev}" == "install" || "${prev}" == "uninstall" ) ]]; then
        COMPREPLY=( $(compgen -W "claude cursor all" -- "${cur}") )
      fi
      ;;
    spec)
      COMPREPLY=( $(compgen -W "gen --grep --endpoint --init-yaml --max-tokens --json -o" -- "${cur}") )
      ;;
    run)
      COMPREPLY=( $(compgen -W "--env --step --junit --json --verbose -v --fail-fast" -- "${cur}") )
      ;;
    import-har)
      COMPREPLY=( $(compgen -W "-o --output --all --host --name" -- "${cur}") )
      ;;
    completion)
      COMPREPLY=( $(compgen -W "zsh bash fish" -- "${cur}") )
      ;;
    inspect)
      COMPREPLY=( $(compgen -W "@last @prev --pick --grep --schema --dom --raw --pretty -o --output --headers --as-curl --max-tokens --json" -- "${cur}") )
      ;;
    get|post|put|patch|delete|head|options)
      COMPREPLY=( $(compgen -W "-H -q -d -j -F -u -o -b -c -f -k -v -I -4 -6 --header --query --data --json-body --form --pick --schema --dom --diff --headers --max-tokens --paginate --retry --snapshot --update-snapshot --resolve --dns-server --http1.1 --max-redirs --raw-body --status-only --trace --no-cache --json" -- "${cur}") )
      ;;
  esac
}
complete -F _pulse_completions pulse
`

const zshCompletionScript = `#compdef pulse
# Add to ~/.zshrc: eval "$(pulse completion zsh)"
_pulse() {
  local -a commands
  commands=(
    'get:Send HTTP GET request'
    'post:Send HTTP POST request'
    'put:Send HTTP PUT request'
    'patch:Send HTTP PATCH request'
    'delete:Send HTTP DELETE request'
    'head:Send HTTP HEAD request'
    'options:Send HTTP OPTIONS request'
    'inspect:Inspect cached response offline'
    'diff:Semantic diff between two cached responses'
    'run:Run YAML API test collection'
    'spec:Inspect OpenAPI spec or generate pulse.yaml'
    'gql:Send GraphQL query or introspect schema'
    'ws:Send/receive WebSocket frames'
    'load:Concurrent latency and RPS load check'
    'watch:Live uncached API polling with per-tick diffs'
    'dns:Compact DNS lookup (A/AAAA/CNAME/MX/NS/TXT)'
    'batch:Run multiple requests in parallel'
    'from-curl:Convert or execute curl command'
    'import-postman:Convert Postman v2.x collection to YAML'
    'import-har:Convert browser HAR archive to clean YAML'
    'mcp:Start stdio MCP server or manage agent configs'
    'hook:Manage curl-to-pulse agent hooks'
    'history:Show recent cached requests'
    'cache:Manage local response cache'
    'stats:Show cumulative token savings'
    'update:Self-update pulse from GitHub releases'
    'completion:Generate shell completion script'
    'tui:Open interactive terminal UI'
  )

  if (( CURRENT == 2 )); then
    _describe 'command' commands
    return
  fi

  case "$words[2]" in
    mcp)
      if (( CURRENT == 3 )); then
        compadd status install uninstall config
      elif (( CURRENT == 4 )); then
        compadd antigravity codex claude cursor vscode windsurf opencode all
      fi
      ;;
    hook)
      if (( CURRENT == 3 )); then
        compadd status install uninstall check
      elif (( CURRENT == 4 )); then
        compadd claude cursor all
      fi
      ;;
    spec)
      compadd gen --grep --endpoint --init-yaml --max-tokens --json -o
      ;;
    run)
      compadd --env --step --junit --json --verbose --fail-fast
      _files -g '*.yaml *.yml'
      ;;
    import-har)
      compadd -o --output --all --host --name
      _files -g '*.har'
      ;;
    completion)
      compadd zsh bash fish
      ;;
    inspect)
      compadd @last @prev --pick --grep --schema --dom --raw --pretty -o --output --headers --as-curl --max-tokens --json
      ;;
    *)
      compadd -H -q -d -j -F -u -o -b -c -f -k -v --pick --schema --dom --diff --headers --max-tokens --paginate --retry --snapshot --trace --no-cache --json
      ;;
  esac
}
compdef _pulse pulse
`

const fishCompletionScript = `# fish completion for pulse
# Save to ~/.config/fish/completions/pulse.fish: pulse completion fish > ~/.config/fish/completions/pulse.fish
set -l pulse_cmds get post put patch delete head options inspect diff run spec gql ws load watch dns batch from-curl import-postman import-har mcp hook history cache stats update completion tui

complete -c pulse -f
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "get" -d "Send HTTP GET request"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "post" -d "Send HTTP POST request"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "put" -d "Send HTTP PUT request"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "patch" -d "Send HTTP PATCH request"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "delete" -d "Send HTTP DELETE request"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "inspect" -d "Inspect cached response offline"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "diff" -d "Semantic diff between cached responses"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "run" -d "Run YAML API test collection"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "spec" -d "OpenAPI map or generate pulse.yaml"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "gql" -d "GraphQL query or --introspect"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "ws" -d "WebSocket client"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "load" -d "Load / RPS benchmark"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "watch" -d "Live uncached API polling with diffs"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "dns" -d "Compact DNS lookup"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "batch" -d "Parallel requests"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "from-curl" -d "Convert/run curl command"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "import-postman" -d "Convert Postman JSON to YAML"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "import-har" -d "Convert browser HAR to clean YAML"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "mcp" -d "MCP server & client setup"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "hook" -d "curl-to-pulse agent hooks"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "history" -d "Show cached requests"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "cache" -d "Manage local cache"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "stats" -d "Token savings stats"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "update" -d "Self-update pulse"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "completion" -d "Shell completions"
complete -c pulse -n "not __fish_seen_subcommand_from $pulse_cmds" -a "tui" -d "Interactive terminal UI"

complete -c pulse -n "__fish_seen_subcommand_from mcp" -a "status install uninstall config"
complete -c pulse -n "__fish_seen_subcommand_from mcp; and __fish_seen_subcommand_from install uninstall" -a "antigravity codex claude cursor vscode windsurf opencode all"
complete -c pulse -n "__fish_seen_subcommand_from hook" -a "status install uninstall check"
complete -c pulse -n "__fish_seen_subcommand_from hook; and __fish_seen_subcommand_from install uninstall" -a "claude cursor all"
complete -c pulse -n "__fish_seen_subcommand_from spec" -a "gen" -d "Generate pulse.yaml from OpenAPI"
complete -c pulse -n "__fish_seen_subcommand_from run" -l junit -d "Write JUnit XML report"
complete -c pulse -n "__fish_seen_subcommand_from completion" -a "zsh bash fish"
`

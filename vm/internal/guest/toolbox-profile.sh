# Managed by devvm-guest tools — re-running it overwrites this file.
export NPM_CONFIG_PREFIX="$HOME/.npm-global"
export FNM_DIR="$HOME/.local/share/fnm"
for _d in "$HOME/.local/bin" "$NPM_CONFIG_PREFIX/bin" "$FNM_DIR" \
          "$FNM_DIR/aliases/default/bin" "$HOME/.bun/bin"; do
  case ":$PATH:" in *":$_d:"*) ;; *) if [ -d "$_d" ]; then PATH="$_d:$PATH"; fi ;; esac
done
unset _d
export PATH
# fnm needs its per-shell environment for `fnm use` / `fnm install` to switch
# versions. Its path goes ahead of the default-version entry added above.
if [ -x "$FNM_DIR/fnm" ]; then
  if [ -n "${ZSH_VERSION:-}" ]; then eval "$("$FNM_DIR/fnm" env --shell zsh)"
  elif [ -n "${BASH_VERSION:-}" ]; then eval "$("$FNM_DIR/fnm" env --shell bash)"
  fi
fi
# mise: activates per-project tool versions as you cd. It only takes over a tool
# (node included) in a directory whose mise config names it; elsewhere the fnm
# default above stays in charge.
if command -v mise >/dev/null 2>&1; then
  if [ -n "${ZSH_VERSION:-}" ]; then eval "$(mise activate zsh)"
  elif [ -n "${BASH_VERSION:-}" ]; then eval "$(mise activate bash)"
  fi
fi

# YOLO launchers — fine HERE: egress is capped on the host and the host
# filesystem isn't mounted. Never copy these to a machine without that.
alias yolo-claude="claude --dangerously-skip-permissions"
alias yolo-codex="codex --dangerously-bypass-approvals-and-sandbox"
alias yolo-gemini="gemini --yolo"
alias yolo-cursor="agent --force"

if [ "$(id -un)" = dev ] && [ -d "$HOME/workspace" ]; then
  _n=0
  for _d in "$HOME"/workspace/*/; do
    [ -d "$_d" ] && _n=$((_n+1)) && _one="$_d"
  done
  if [ "$_n" = 1 ]; then cd "$_one"; else cd "$HOME/workspace"; fi
  unset _n _d _one
fi

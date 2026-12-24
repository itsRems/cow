#!/bin/sh
# Build cow and put it at ~/.local/bin/cow (or $1). The last step is a rename, so a cow that
# is running, or starts meanwhile, never sees half a file.
set -e
cd "$(dirname "$0")"
to=${1:-$HOME/.local/bin/cow}
mkdir -p "$(dirname "$to")"
go build -trimpath -o "$to.new" .
mv -f "$to.new" "$to"
echo "installed $to"
case ":$PATH:" in
*":$(dirname "$to"):"*) ;;
*) echo "$(dirname "$to") is not on your PATH: add it in your shell's profile" ;;
esac

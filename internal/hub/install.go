package hub

import (
	"bytes"
	"strings"
	"text/template"
)

// The script is POSIX sh for Linux and macOS. It installs the pinned aqt-rig, checked against the
// release's checksums, and runs init with the machine's id, the hub's report URL and its token,
// so init writes every file of aqt-rig's itself. The tools init downloads are pinned and checked,
// so it downloads them without asking. Its standard input is curl's output, so init reads any
// other question from the terminal when there is one.
var installScript = template.Must(template.New("install").Funcs(template.FuncMap{"q": shellQuote}).Parse(`#!/bin/sh
# Enrolls this machine in the aqt-rig hub at {{.Hub}} as {{.ID}}.
# It holds this machine's report token: run it once, on this machine only.
set -eu

id={{q .ID}}
hub={{q .Hub}}
repo={{q .Repo}}
profile={{q .Profile}}
version={{q .Version}}
releases={{q .Releases}}
token={{q .Token}}

say() { printf 'aqt-rig hub: %s\n' "$*" >&2; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) say "this script sets up Linux and macOS; on $(uname -s) install aqt-rig and run aqt-rig init yourself"; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) say "aqt-rig has no release for $(uname -m)"; exit 1 ;;
esac
for tool in curl git tar; do
  command -v "$tool" >/dev/null 2>&1 || { say "$tool is missing: install it, then run this command again"; exit 1; }
done
if [ "$(id -u)" = 0 ]; then
  say "this runs as root: aqt-rig sets up the account that runs it, so run it as the person's own user"
  exit 1
fi

if ! GIT_TERMINAL_PROMPT=0 git ls-remote "$repo" HEAD >/dev/null 2>&1; then
  say "git cannot read $repo yet. Log in to GitHub first (gh auth login, then gh auth setup-git), and run this command again"
  exit 1
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM HUP

file="aqt-rig_${version}_${os}_${arch}.tar.gz"
curl -fsSL --proto '=https' "$releases/v$version/$file" -o "$tmp/$file"
curl -fsSL --proto '=https' "$releases/v$version/checksums.txt" -o "$tmp/checksums.txt"
expected="$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")"
if command -v sha256sum >/dev/null 2>&1; then
  actual="$(sha256sum "$tmp/$file" | cut -d' ' -f1)"
else
  actual="$(shasum -a 256 "$tmp/$file" | cut -d' ' -f1)"
fi
if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then
  say "the checksum of $file does not match the release's checksums.txt"
  exit 1
fi
tar -xzf "$tmp/$file" -C "$tmp" aqt-rig
mkdir -p "$HOME/.local/bin"
cp "$tmp/aqt-rig" "$HOME/.local/bin/aqt-rig.new"
chmod 0755 "$HOME/.local/bin/aqt-rig.new"
mv -f "$HOME/.local/bin/aqt-rig.new" "$HOME/.local/bin/aqt-rig"
say "installed $("$HOME/.local/bin/aqt-rig" --version) in ~/.local/bin"

(umask 077 && printf '%s\n' "$token" >"$tmp/report.token")
set -- --id "$id" --report-url "$hub/api/report" --report-token-file "$tmp/report.token" --install-tools auto
if [ -n "$profile" ]; then
  set -- "$@" --profile "$profile"
fi
say "running aqt-rig init as $id"
if [ -t 1 ] && (: </dev/tty) 2>/dev/null; then
  "$HOME/.local/bin/aqt-rig" init "$@" "$repo" </dev/tty
else
  "$HOME/.local/bin/aqt-rig" init "$@" "$repo"
fi
`))

type installValues struct {
	ID, Hub, Repo, Profile, Version, Releases, Token string
}

func renderInstall(v installValues) ([]byte, error) {
	var b bytes.Buffer
	if err := installScript.Execute(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// shellQuote makes any string one word for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

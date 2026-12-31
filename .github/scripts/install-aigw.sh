#!/usr/bin/env bash
# Installs the Envoy AI Gateway's standalone binary, and the Envoy it runs, for
# TestAIGateway. Exports AIGW_BIN and AIGW_DATA_HOME through $GITHUB_ENV.
#
# The standalone binary needs no Docker or cluster, and the milo-linux runner
# has neither. Keep AIGW_VERSION on the version our environments run.
set -euo pipefail

AIGW_VERSION=v1.2.0

case "$(uname -s)/$(uname -m)" in
  Linux/x86_64)
    artifact=aigw-linux-amd64
    sha256=8c0b375261be88c4547eeb9afbf4cb3ca0bcfebbc29c8e97cc9f427f8d6bd6cd
    ;;
  Linux/aarch64 | Linux/arm64)
    artifact=aigw-linux-arm64
    sha256=3b9971171f9b02edbf04130f3ec209b5376b7f42c78f3e871b1785bac7d6c932
    ;;
  *)
    echo "install-aigw: no pinned gateway build for $(uname -s)/$(uname -m)" >&2
    exit 1
    ;;
esac

root="${RUNNER_TEMP:?RUNNER_TEMP must be set}/aigw"
mkdir -p "$root"
curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 -o "$root/aigw" \
  "https://github.com/envoyproxy/ai-gateway/releases/download/${AIGW_VERSION}/${artifact}"
echo "${sha256}  ${root}/aigw" | sha256sum -c -
chmod +x "$root/aigw"

# aigw picks the Envoy version and checks the download itself.
for attempt in 1 2 3; do
  TMPDIR="$root" AIGW_DATA_HOME="$root/data" "$root/aigw" download-envoy && break
  [ "$attempt" -lt 3 ] || exit 1
  sleep 5
done

{
  echo "AIGW_BIN=$root/aigw"
  echo "AIGW_DATA_HOME=$root/data"
} >>"${GITHUB_ENV:?GITHUB_ENV must be set}"

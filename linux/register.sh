#!/bin/bash
# Register one slot once. Run on the host as root from this directory:
#   gh api -X POST orgs/ORG/actions/runners/registration-token --jq .token |
#     ssh HOST 'cd /opt/orchard-runners && sudo ./register.sh runner-1 NAME LABELS'
# The one-hour registration token is read from stdin and never written to disk
# or a process argument. Only the slot's own runner credential is stored.
set -euo pipefail
slot=${1:?usage: register.sh SLOT NAME LABELS [GROUP] < token}
name=${2:?runner name required}
labels=${3:?comma-separated labels required}
group=${4:-Default}
[[ $slot =~ ^runner-[0-9]+$ ]] || { echo "slot must look like runner-1" >&2; exit 1; }
[[ -f .env ]] || { echo ".env missing (copy .env.example)" >&2; exit 1; }
set -a
# shellcheck disable=SC1091
. ./.env
set +a
: "${ORCHARD_GITHUB_URL:?set ORCHARD_GITHUB_URL in .env, e.g. https://github.com/example-org}"
read -r token
[[ -n $token ]] || { echo "registration token expected on stdin" >&2; exit 1; }
install -d -m 0700 -o 1001 -g 1001 "state/$slot"
docker run --rm -i -v "$PWD/state/$slot:/state" --entrypoint bash \
  "${RUNNER_IMAGE:-ghcr.io/actions/actions-runner:latest}" -c '
    read -r token
    ./config.sh --unattended --url "$1" --token "$token" --name "$2" \
      --labels "$3" --runnergroup "$4" --work _work --replace >/tmp/config.log 2>&1 \
      || { tail -5 /tmp/config.log >&2; exit 1; }
    cp .runner .credentials .credentials_rsaparams /state/' \
  register "$ORCHARD_GITHUB_URL" "$name" "$labels" "$group" <<<"$token"
echo "registered $name in $slot"

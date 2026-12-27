#!/bin/bash
# Runs runner.sh with stand-ins for Google Cloud and for the programs that need
# root. Every way through it has to end with the VM deleting itself.
# shellcheck disable=SC2016,SC2034,SC2154,SC2317,SC2329 # it replaces functions by name
set -u
cd "$(dirname "$0")" || exit 1
failed=0
delete="DELETE https://compute.googleapis.com/compute/v1/projects/p/zones/z-a/instances/sandspec-run-shop-20261227-101112-abcdef"

try() { # NAME, then what to change in the script
  local name=$1 change=$2 dir
  dir=$(mktemp -d)
  (
    # shellcheck source=runner.sh
    source ./runner.sh
    home=$dir/home log=$dir/home/setup.log
    meta() {
      case $1 in
        instance/name) echo sandspec-run-shop-20261227-101112-abcdef ;;
        instance/attributes/sandspec) printf 'SANDSPEC_PROJECT=p\nSANDSPEC_ZONE=z-a\nSANDSPEC_BUCKET=b\nSANDSPEC_VERSION=v1' ;;
      esac
    }
    api() {
      echo "api $*" >> "$dir/calls"
      case $* in *DELETE*) exit 0 ;; esac # the VM is gone
    }
    setup() { echo setup-ran; }
    pkill() { echo "pkill $*" >> "$dir/calls"; }
    pgrep() { return 1; }
    sleep() { :; }
    sync() { :; }
    as_runner() { echo "$* for $SANDSPEC_RUN with ${settings[*]}" >> "$dir/calls"; }
    eval "$change"
    main
  ) > "$dir/out" 2>&1
  calls=$(cat "$dir/calls")
  home=$dir/home
  if [[ $(tail -1 "$dir/calls") != *"$delete" ]]; then
    echo "FAIL $name: the VM does not delete itself: $calls"
    failed=1
  fi
}

want() { # TEXT in the calls of the last try
  if [[ $calls != *"$1"* ]]; then
    echo "FAIL: no \"$1\" in: $calls"
    failed=1
  fi
}

never() {
  if [[ $calls == *"$1"* ]]; then
    echo "FAIL: \"$1\" in: $calls"
    failed=1
  fi
}

try "a run" ""
want "sandspec-runner for shop-20261227-101112-abcdef with SANDSPEC_PROJECT=p SANDSPEC_ZONE=z-a SANDSPEC_BUCKET=b"
want "sandspec-runner sweep"

try "a runner that crashes" 'as_runner() { echo "$*" >> "$dir/calls"; [ "$*" != sandspec-runner ] || bash -c "kill -KILL \$\$"; }'
want "pkill -TERM -u sandspec"
want "sandspec-runner sweep"

try "a sweep that fails" 'as_runner() { echo "$*" >> "$dir/calls"; return 1; }'
want "sandspec-runner sweep"

try "a VM that cannot be set up" 'setup() { echo no network; return 1; }'
want "b/b/o?uploadType=media&name=runs%2Fshop-20261227-101112-abcdef%2Frunner.log"
want "name=runs%2Fshop-20261227-101112-abcdef%2Fstatus.json"
never "sandspec-runner"
python3 - "$home/status.json" << 'E' || failed=1
import json, sys
s = json.load(open(sys.argv[1]))
assert s["state"] == "failed" and s["finished_at"] and "log" in s["error"], s
E

try "a VM that starts again" 'mkdir -p "$home"; touch "$home/started"'
want "sandspec-runner sweep"
never "sandspec-runner for"

[ $failed = 0 ] && echo ok
exit $failed

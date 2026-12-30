#!/bin/bash
# The startup script of a runner VM. It runs as root, sets the VM up, plays one
# comparison, and then always ends in leave, which deletes the VM.
#
# It is what is left when the runner itself crashes: it then ends the
# simulation and removes the VMs that it started.

set -u
export DEBIAN_FRONTEND=noninteractive HOME=/root

go_url=https://go.dev/dl/go1.27.4.linux-amd64.tar.gz
go_sum=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
gcloud_url=https://dl.google.com/dl/cloudsdk/channels/rapid/downloads/google-cloud-cli-596.0.2-linux-x86_64.tar.gz
gcloud_sum=afa23b16c3c9fafd20eaab4b538d945584d8d5696adcd4a4183f0cc878ca974b

home=/var/lib/sandspec
log=$home/setup.log
user=sandspec

meta() {
  curl -sf --retry 10 --retry-connrefused --retry-delay 2 -H "Metadata-Flavor: Google" \
    "http://metadata.google.internal/computeMetadata/v1/$1"
}

# api calls Google Cloud as the runner's account. The token goes through a
# pipe, because arguments are visible to every process.
api() {
  local token
  token=$(meta instance/service-accounts/default/token | sed -E 's/.*"access_token" *: *"([^"]+)".*/\1/')
  printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -sf --retry 3 -K - "$@"
}

# leave deletes this VM, and tries again until it is gone.
leave() {
  sync
  while true; do
    api -o /dev/null -X DELETE "https://compute.googleapis.com/compute/v1/projects/$SANDSPEC_PROJECT/zones/$SANDSPEC_ZONE/instances/$instance"
    sleep 20
  done
}

save() { # NAME FILE
  api -o /dev/null -X POST -H "Content-Type: text/plain" --data-binary "@$2" \
    "https://storage.googleapis.com/upload/storage/v1/b/$SANDSPEC_BUCKET/o?uploadType=media&name=runs%2F$SANDSPEC_RUN%2F$1"
}

# as_runner runs a program without root and with the runner's settings only.
as_runner() {
  runuser -u "$user" -- env -i HOME="$home" TMPDIR="$home/tmp" GOPATH="$home/go" \
    PATH="$home/go/bin:/usr/local/go/bin:/opt/google-cloud-sdk/bin:/usr/bin:/bin" CLOUDSDK_CORE_DISABLE_PROMPTS=1 \
    CLOUDSDK_CORE_PROJECT="$SANDSPEC_PROJECT" SANDSPEC_RUN="$SANDSPEC_RUN" "${settings[@]}" "$@"
}

unpack() { # URL SUM DIRECTORY
  curl -sSfL --retry 5 -o /tmp/package "$1" && echo "$2  /tmp/package" | sha256sum -c - &&
    tar -xzf /tmp/package -C "$3" && rm /tmp/package
}

setup() {
  useradd --system --home-dir "$home" --shell /usr/sbin/nologin "$user" &&
    install -d -m 0700 -o "$user" "$home/tmp" && chown "$user" "$home" &&
    apt-get -o DPkg::Lock::Timeout=300 -q update &&
    apt-get -o DPkg::Lock::Timeout=300 -qy install git openssh-client procps &&
    unpack "$go_url" "$go_sum" /usr/local && unpack "$gcloud_url" "$gcloud_sum" /opt &&
    (cd "$home" && as_runner go install "github.com/TrunchbullCI/sandspec/cmd/sandspec-runner@$SANDSPEC_VERSION")
}

# finish cleans up after a runner, however it ended.
finish() {
  pkill -TERM -u "$user"
  for _ in $(seq 60); do
    pgrep -u "$user" > /dev/null || break
    sleep 1
  done
  pkill -KILL -u "$user"
  (cd "$home" && as_runner sandspec-runner sweep)
}

main() {
  instance=$(meta instance/name)
  local text now
  text=$(meta instance/attributes/sandspec)
  mapfile -t settings <<< "$text"
  local s
  for s in "${settings[@]}"; do
    declare -g "$s"
  done
  SANDSPEC_RUN=${instance#*-run-}

  mkdir -p "$home"
  if [ -e "$home/started" ]; then # the VM was restarted in the middle of a run
    finish
    leave
  fi
  touch "$home/started"
  if setup > "$log" 2>&1; then
    (cd "$home" && as_runner sandspec-runner)
    finish
  else
    now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    printf '{"state":"failed","started_at":"%s","updated_at":"%s","finished_at":"%s","attempts_done":0,"attempts_planned":0,"error":"the runner VM could not be set up; see the log"}' \
      "$now" "$now" "$now" > "$home/status.json"
    save runner.log "$log"
    save status.json "$home/status.json"
  fi
  leave
}

# The tests load the functions without starting.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main
fi

#!/bin/bash
# Installs sandspec in a Google Cloud project with Infrastructure Manager, or
# updates it. To change settings, run it again and name all that are not the
# defaults.
#
#   ./install.sh PROJECT OWNER/NAME[,OWNER/NAME...] [VARIABLE=VALUE...]
#
# NOT YET TESTED ON GOOGLE CLOUD.

set -euo pipefail
cd "$(dirname "$0")"

if [ $# -lt 2 ]; then
  sed -n '2,9s/^# \{0,1\}//p' "$0" >&2
  exit 2
fi
project=$1
repositories=$2
shift 2
name=sandspec
zone=us-central1-a
inputs=$(mktemp -d)
trap 'rm -r "$inputs"' EXIT
printf 'project = "%s"\nrepositories = ["%s"]\n' "$project" "${repositories//,/\",\"}" > "$inputs/inputs.tfvars"
for input in "$@"; do
  variable=${input%%=*} value=${input#*=}
  case $variable in
    name) name=$value ;;
    zone) zone=$value ;;
  esac
  case $value in
    \[*) ;; # a list
    *) value="\"$value\"" ;;
  esac
  echo "$variable = $value" >> "$inputs/inputs.tfvars"
done
region=${zone%-*}
installer=$name-installer@$project.iam.gserviceaccount.com
setup=gs://$project-$name-setup

gcloud services enable config.googleapis.com compute.googleapis.com iam.googleapis.com \
  cloudresourcemanager.googleapis.com serviceusage.googleapis.com secretmanager.googleapis.com \
  storage.googleapis.com --project "$project"

# This bucket is for copies of these files and for logs. Infrastructure Manager
# would make some of its own, which would stay after sandspec-cloud remove.
if ! place=$(gcloud storage buckets describe "$setup" --project "$project" --format 'value(location)' 2> /dev/null); then
  gcloud storage buckets create "$setup" --project "$project" --location "$region" \
    --uniform-bucket-level-access --public-access-prevention
elif [ "$(echo "$place" | tr '[:upper:]' '[:lower:]')" != "$region" ]; then
  echo "$name is already installed in $place. Name its zone with zone=..., or remove it first." >&2
  exit 1
fi

# Infrastructure Manager acts as this account. Only this installation uses it,
# and sandspec-cloud remove deletes it.
if ! gcloud iam service-accounts describe "$installer" --project "$project" > /dev/null 2>&1; then
  gcloud iam service-accounts create "$name-installer" --project "$project" --display-name "sandspec installer"
  sleep 10 # it takes a moment until it can be named in a policy
fi
for role in config.agent compute.networkAdmin compute.securityAdmin compute.instanceAdmin.v1 iam.roleAdmin \
  iam.serviceAccountAdmin iam.serviceAccountUser resourcemanager.projectIamAdmin secretmanager.admin \
  serviceusage.serviceUsageAdmin storage.admin; do
  gcloud projects add-iam-policy-binding "$project" --member "serviceAccount:$installer" \
    --role "roles/$role" --condition None --format none
done

gcloud infra-manager deployments apply "projects/$project/locations/$region/deployments/$name" \
  --service-account "projects/$project/serviceAccounts/$installer" \
  --project "$project" --local-source . --stage-bucket "$setup" --artifacts-gcs-bucket "$setup/artifacts" --inputs-file "$inputs/inputs.tfvars"

echo "Installed. Next, add a model key:"
echo "  sandspec-cloud keys set ANTHROPIC_API_KEY --cloud gcp --project $project --stack $name"

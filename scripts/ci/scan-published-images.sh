#!/usr/bin/env bash
# Rescan the image players are running. A CVE disclosed against a dependency
# or the alpine base makes a shipped build unsafe while every workflow stays
# green, because nothing ran; this is the scheduled check that notices.
#
# Scans the digest the last deploy recorded as :production, falling back to
# :latest until a release has recorded one. Exit status is scan-image.sh's.
set -euo pipefail

report_dir="${1:?Usage: scan-published-images.sh REPORT_DIRECTORY IMAGE_REPOSITORY}"
repo="${2:?Usage: scan-published-images.sh REPORT_DIRECTORY IMAGE_REPOSITORY}"
summary="${GITHUB_STEP_SUMMARY:-/dev/stdout}"
scanner="$(dirname "$0")/scan-image.sh"
mkdir -p "$report_dir"

resolve() {
  local manifest
  manifest=$(docker buildx imagetools inspect "$repo:$1" --format '{{json .Manifest}}') || return 1
  jq -er '.digest | select(test("^sha256:[a-f0-9]{64}$"))' <<< "$manifest"
}

if digest=$(resolve production 2>/dev/null); then
  label=production
elif digest=$(resolve latest 2>/dev/null); then
  label='latest (no production record yet)'
else
  echo "Could not resolve $repo:production or $repo:latest." >&2
  exit 1
fi

report="$report_dir/${digest#sha256:}.json"
status=0
"$scanner" "$repo@$digest" "$report" || status=$?

{
  echo '### Published image scan'
  echo
  echo 'Fixable HIGH and CRITICAL findings fail the scan. Unfixed ones are reported.'
  echo
  echo '| Image | Digest | High | Critical | Fixable | Result |'
  echo '| --- | --- | ---: | ---: | ---: | --- |'
  if [[ -f "$report" ]]; then
    count() { jq "[.Results[]?.Vulnerabilities[]? | $1] | length" "$report"; }
    case "$status" in 0) result=Clean ;; 3) result='Fixable findings' ;; *) result='Scanner error' ;; esac
    printf '| %s | %s | %s | %s | %s | %s |\n' "$label" "\`$digest\`" \
      "$(count 'select(.Severity == "HIGH")')" "$(count 'select(.Severity == "CRITICAL")')" \
      "$(count 'select((.FixedVersion // "") != "")')" "$result"
  else
    printf '| %s | %s | - | - | - | Scanner error |\n' "$label" "\`$digest\`"
  fi
} >> "$summary"

exit "$status"

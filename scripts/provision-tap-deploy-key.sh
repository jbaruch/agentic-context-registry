#!/usr/bin/env bash
set -euo pipefail

readonly SOURCE_REPOSITORY="jbaruch/agentic-context-registry"
readonly TAP_REPOSITORY="jbaruch/homebrew-agentic-context-registry"
readonly TAP_SSH_URL="git@github.com:jbaruch/homebrew-agentic-context-registry.git"
readonly DEPLOY_KEY_TITLE="acr-release-formula"
readonly SECRET_NAME="HOMEBREW_TAP_DEPLOY_KEY"
readonly POSITIVE_KEY_ID='^[123456789][0123456789]*$'

temporary_directory=""
phase=""
staged_key_id=""
existing_key_ids=()
cleanup_started=false
pending_signal=""

usage() {
  printf 'Usage: %s [--rotate]\n' "${0##*/}"
  printf 'Provision the release deploy key for %s.\n' "${TAP_REPOSITORY}"
  printf 'Without --rotate, complete provisioning is unchanged and a deploy key without %s is repaired by rotation.\n' \
    "${SECRET_NAME}"
  printf 'Each deploy key deletion is limited to five seconds. Inspect any reported key ID before retrying.\n'
  printf 'Local temporary-directory removal is limited to five seconds. Inspect any reported directory before retrying.\n'
  printf 'If a secret upload outcome is unknown, keep the reported keys and coordinate recovery before retrying with --rotate.\n'
}

cleanup() {
  local prior_ids=none IFS=,
  if [[ "${#existing_key_ids[@]}" -gt 0 ]]; then
    prior_ids="${existing_key_ids[*]}"
  fi

  case "${phase}" in
    registering)
      if ! read_staged_key_id "${temporary_directory}/response"; then
        printf 'Deploy key registration may have succeeded, but no safe new ID was returned.\n' >&2
        printf 'Before retrying, inspect exact-title %s deploy keys in %s and compare with preflight IDs (%s).\n' \
          "${DEPLOY_KEY_TITLE}" "${TAP_REPOSITORY}" "${prior_ids}" >&2
      fi
      ;;
    uploading)
      printf 'Outcome unknown for %s upload to %s. Preserving staged deploy key %s and prior deploy key IDs (%s) in %s.\n' \
        "${SECRET_NAME}" "${SOURCE_REPOSITORY}" "${staged_key_id}" "${prior_ids}" "${TAP_REPOSITORY}" >&2
      printf 'Do not delete these keys or retry without --rotate, which can report unchanged.\n' >&2
      printf 'Coordinate with the release owner to avoid overlapping rotations and inspect the reported IDs. Once this attempt is settled, use --rotate if needed, verify tap authentication, and inspect any undeleted IDs. Secret presence does not identify the active key.\n' >&2
      ;;
    cleaning_superseded)
      if [[ -n "${pending_signal}" ]]; then
        printf 'Deploy key %s is active (secret upload acknowledged). Superseded-key cleanup was interrupted.\n' "${staged_key_id}" >&2
        if [[ "${prior_ids}" != none ]]; then
          printf 'Superseded deploy key IDs not confirmed deleted (%s). Inspect those IDs in %s before retrying. A rerun without --rotate can report unchanged.\n' \
            "${prior_ids}" "${TAP_REPOSITORY}" >&2
        fi
      fi
      ;;
  esac

  if [[ ( "${phase}" == registering || "${phase}" == verifying ) && -n "${staged_key_id}" ]]; then
    printf 'Removing staged deploy key %s after provisioning did not complete.\n' "${staged_key_id}" >&2
    # delete_deploy_key reports an unconfirmed DELETE. Proceed to local cleanup.
    if delete_deploy_key "${staged_key_id}"; then :; fi
  fi
  if [[ -n "${temporary_directory}" ]] && ! run_child 5 rm -rf -- "${temporary_directory}"; then
    printf 'Could not remove local key material. Inspect and remove %s before retrying.\n' "${temporary_directory}" >&2
  fi
  # No cleanup work remains. Preserve the first signal's native exit status.
  trap '' INT TERM HUP
  if [[ -n "${pending_signal}" ]]; then
    trap - EXIT "${pending_signal}"
    kill -s "${pending_signal}" "$$"
  fi
  return 0
}

signal_group() {
  local signal="$1" pid="$2"
  # The group may have already exited between wait and signal delivery.
  if ! kill -s "${signal}" -- "-${pid}" 2>/dev/null && kill -0 -- "-${pid}" 2>/dev/null; then
    printf 'Could not send %s to child process group %s.\n' "${signal}" "${pid}" >&2
  fi
}

run_child() {
  local deadline="$1" status=0 pid timer="" signal_at_start="${pending_signal}"
  shift
  # Job control gives the command its own group, including any Git SSH child.
  # Waiting on an asynchronous command lets Bash run the signal trap promptly.
  "$@" <&0 &
  pid=$!
  if [[ "${deadline}" -gt 0 ]]; then
    (
      # Keep sleep in the timer's group so canceling the timer also stops sleep.
      set +m
      sleep "${deadline}"
      signal_group KILL "${pid}"
    ) &
    timer=$!
  fi
  wait "${pid}" 2>/dev/null || status=$?
  if [[ -n "${timer}" ]]; then
    signal_group KILL "${timer}"
    # Reap the timer whether it finished or was canceled.
    if wait "${timer}" 2>/dev/null; then :; fi
  fi
  # The signal handler may have reaped this job before wait could confirm it.
  if [[ "${pending_signal}" != "${signal_at_start}" ]]; then
    return 1
  fi
  return "${status}"
}

handle_signal() {
  trap '' INT TERM HUP
  pending_signal="$1"
  local pid
  # Bash already tracks the command and optional timer, even if the signal
  # arrived before run_child assigned $! to its local variable.
  while IFS= read -r pid; do
    if [[ -z "${pid}" ]]; then
      continue
    fi
    signal_group "${pending_signal}" "${pid}"
    if kill -0 -- "-${pid}" 2>/dev/null; then
      sleep 1
      signal_group KILL "${pid}"
    fi
    # Reap the interrupted command before removing any of its inputs.
    if wait "${pid}" 2>/dev/null; then :; fi
  done <<< "$(jobs -p)"
  # EXIT alone owns cleanup. If it is already running, let it finish without
  # retrying the interrupted operation.
  if [[ "${cleanup_started}" == false ]]; then
    exit 1
  fi
  return 0
}

require_command() {
  local command_name="$1"
  if ! command -v "${command_name}" >/dev/null; then
    printf 'Required command %s is unavailable; install it and retry.\n' "${command_name}" >&2
    return 1
  fi
}

delete_deploy_key() {
  local key_id="$1"
  if ! run_child 5 gh api --method DELETE "repos/${TAP_REPOSITORY}/keys/${key_id}" >/dev/null; then
    printf 'Could not remove deploy key %s from %s; inspect the repository deploy keys before retrying.\n' \
      "${key_id}" "${TAP_REPOSITORY}" >&2
    return 1
  fi
}

read_staged_key_id() {
  local record="" key_id prior_id LC_ALL=C
  # Read through EOF, preserving newlines. A successful read found a NUL.
  if IFS= read -r -d '' record < "$1"; then
    return 1
  fi
  key_id="${record%$'\n'}"
  if [[ "${record}" == "${key_id}" || ! "${key_id}" =~ ${POSITIVE_KEY_ID} ]]; then
    return 1
  fi
  if [[ "${#existing_key_ids[@]}" -gt 0 ]]; then
    for prior_id in "${existing_key_ids[@]}"; do
      if [[ "${key_id}" == "${prior_id}" ]]; then
        return 1
      fi
    done
  fi
  staged_key_id="${key_id}"
}

main() {
  local rotate=false
  case "$#" in
    0) ;;
    1)
      case "$1" in
        --rotate) rotate=true ;;
        -h | --help)
          usage
          return 0
          ;;
        *)
          usage >&2
          printf 'Unknown argument %s; pass --rotate or no argument.\n' "$1" >&2
          return 2
          ;;
      esac
      ;;
    *)
      usage >&2
      printf 'Too many arguments; pass --rotate or no argument.\n' >&2
      return 2
      ;;
  esac

  local command_name
  for command_name in gh git mkdir ssh ssh-keygen; do
    require_command "${command_name}"
  done

  set -m
  trap 'cleanup_started=true; cleanup' EXIT
  trap 'handle_signal INT' INT
  trap 'handle_signal TERM' TERM
  trap 'handle_signal HUP' HUP
  local directory_candidate="${TMPDIR:-/tmp}/acr-tap-deploy-key.$$.$RANDOM.$RANDOM"
  if ! run_child 0 mkdir -m 700 -- "${directory_candidate}"; then
    printf 'Could not create a private temporary directory. Check TMPDIR and retry.\n' >&2
    return 1
  fi
  temporary_directory="${directory_candidate}"
  local response="${temporary_directory}/response"

  if ! run_child 0 gh auth status --hostname github.com >/dev/null; then
    printf 'GitHub CLI is not authenticated; run gh auth login --hostname github.com and retry.\n' >&2
    return 1
  fi

  if ! run_child 0 gh api "repos/${TAP_REPOSITORY}/keys" --paginate \
    --jq ".[] | select(.title == \"${DEPLOY_KEY_TITLE}\") | .id" > "${response}"; then
    printf 'Could not list deploy keys for %s; confirm your GitHub access and retry.\n' "${TAP_REPOSITORY}" >&2
    return 1
  fi

  local existing_output
  existing_output="$(<"${response}")"
  local existing_key_id
  while IFS= read -r existing_key_id; do
    if [[ -z "${existing_key_id}" ]]; then
      continue
    fi
    if [[ ! "${existing_key_id}" =~ ${POSITIVE_KEY_ID} ]]; then
      printf 'GitHub returned an invalid preflight deploy key ID. Inspect %s deploy keys and retry.\n' \
        "${TAP_REPOSITORY}" >&2
      return 1
    fi
    existing_key_ids+=("${existing_key_id}")
  done <<< "${existing_output}"

  if ! run_child 0 gh secret list --repo "${SOURCE_REPOSITORY}" --json name \
    --jq ".[] | select(.name == \"${SECRET_NAME}\") | .name" > "${response}"; then
    printf 'Could not check %s for %s; confirm Actions secret administration access and retry.\n' \
      "${SECRET_NAME}" "${SOURCE_REPOSITORY}" >&2
    return 1
  fi
  local secret_output secret_present=false
  secret_output="$(<"${response}")"
  if [[ "${secret_output}" == "${SECRET_NAME}" ]]; then
    secret_present=true
  fi

  if [[ "${#existing_key_ids[@]}" -gt 0 && "${secret_present}" == true && "${rotate}" == false ]]; then
    printf '{"action":"unchanged","deployKeyTitle":"%s","secret":"%s","sourceRepository":"%s","tapRepository":"%s","undeletedDeployKeyIds":[]}\n' \
      "${DEPLOY_KEY_TITLE}" "${SECRET_NAME}" "${SOURCE_REPOSITORY}" "${TAP_REPOSITORY}"
    return 0
  fi

  local repair_incomplete=false
  if [[ "${#existing_key_ids[@]}" -gt 0 && "${secret_present}" == false && "${rotate}" == false ]]; then
    repair_incomplete=true
    printf 'Provisioning is incomplete: %s has the deploy key but %s lacks %s; rotating the unrecoverable key.\n' \
      "${TAP_REPOSITORY}" "${SOURCE_REPOSITORY}" "${SECRET_NAME}" >&2
  fi

  local private_key="${temporary_directory}/deploy-key"
  local public_key="${private_key}.pub"
  local known_hosts="${temporary_directory}/known-hosts"

  printf 'Fetching GitHub published SSH host keys.\n' >&2
  if ! run_child 0 gh api https://api.github.com/meta \
    --jq '.ssh_keys[] | "github.com " + .' > "${known_hosts}"; then
    printf 'Could not fetch GitHub SSH host keys over TLS; confirm access to https://api.github.com/meta and retry.\n' >&2
    return 1
  fi
  if [[ ! -s "${known_hosts}" ]]; then
    printf 'GitHub metadata returned no SSH host keys; retry after confirming https://api.github.com/meta lists ssh_keys.\n' >&2
    return 1
  fi

  printf 'Generating a new deploy key for %s.\n' "${TAP_REPOSITORY}" >&2
  if ! run_child 0 ssh-keygen -q -t ed25519 -N '' -C "${DEPLOY_KEY_TITLE}" -f "${private_key}"; then
    printf 'Could not generate an ed25519 key pair; confirm ssh-keygen works and retry.\n' >&2
    return 1
  fi

  local public_key_material
  public_key_material="$(<"${public_key}")"
  : > "${response}"
  phase=registering
  if ! run_child 0 gh api --method POST "repos/${TAP_REPOSITORY}/keys" \
    --raw-field title="${DEPLOY_KEY_TITLE}" \
    --raw-field key="${public_key_material}" \
    --field read_only=false \
    --jq '.id' > "${response}"; then
    printf 'Could not confirm write deploy key registration on %s. Check deploy-key administration access.\n' \
      "${TAP_REPOSITORY}" >&2
    return 1
  fi
  if ! read_staged_key_id "${response}"; then
    return 1
  fi
  phase=verifying

  printf 'Verifying the staged deploy key against %s.\n' "${TAP_REPOSITORY}" >&2
  if ! GIT_SSH_COMMAND="ssh -i ${private_key} -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=${known_hosts}" \
    run_child 0 git ls-remote "${TAP_SSH_URL}" > "${temporary_directory}/ls-remote.out"; then
    printf 'The staged deploy key could not authenticate to %s; removing it before retry.\n' \
      "${TAP_REPOSITORY}" >&2
    return 1
  fi

  printf 'Storing %s for %s.\n' "${SECRET_NAME}" "${SOURCE_REPOSITORY}" >&2
  phase=uploading
  if ! run_child 0 gh secret set "${SECRET_NAME}" --repo "${SOURCE_REPOSITORY}" < "${private_key}" >/dev/null; then
    return 1
  fi
  phase=cleaning_superseded

  # Keep failed and unattempted IDs visible to the EXIT trap on interruption.
  local key_index
  if [[ "${#existing_key_ids[@]}" -gt 0 ]]; then
    for key_index in "${!existing_key_ids[@]}"; do
      existing_key_id="${existing_key_ids[key_index]}"
      printf 'Removing superseded deploy key %s from %s.\n' "${existing_key_id}" "${TAP_REPOSITORY}" >&2
      if delete_deploy_key "${existing_key_id}"; then
        unset 'existing_key_ids[key_index]'
      fi
    done
  fi
  local undeleted_key_ids_json="[]"
  if [[ "${#existing_key_ids[@]}" -gt 0 ]]; then
    local undeleted_key_ids
    undeleted_key_ids="$(IFS=,; printf '%s' "${existing_key_ids[*]}")"
    printf 'Warning: the new credential is active, but superseded deploy key IDs %s could not be removed; delete them from %s.\n' \
      "${undeleted_key_ids}" "${TAP_REPOSITORY}" >&2
    undeleted_key_ids_json="[${undeleted_key_ids}]"
  fi
  phase=""

  local action="created"
  if [[ "${repair_incomplete}" == true ]]; then
    action="repaired"
  elif [[ "${rotate}" == true ]]; then
    action="rotated"
  fi
  printf '{"action":"%s","deployKeyTitle":"%s","secret":"%s","sourceRepository":"%s","tapRepository":"%s","undeletedDeployKeyIds":%s}\n' \
    "${action}" "${DEPLOY_KEY_TITLE}" "${SECRET_NAME}" "${SOURCE_REPOSITORY}" "${TAP_REPOSITORY}" \
    "${undeleted_key_ids_json}"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi

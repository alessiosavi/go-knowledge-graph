#!/usr/bin/env bash
# shellcheck disable=SC2016 # jq owns its variables.
# Box operator entry point. Keep raw Docker, curl and eval diagnostics private.
set -Eeuo pipefail
set +x
umask 077
export LC_ALL=C
exec 3>&2 2>/dev/null

usage() {
  printf '%s\n' 'usage: gate-run.sh --candidate <sha> --candidate-env <file> --manifest <file> --cap <usd> --budget <file> --scorer <gkg> [--vocabulary <file>] [--run-id <new-id> | --resume <run-id>]'
}
fail() { printf 'gkg-gate: %s\n' "$1" >&3; exit 1; }

# shellcheck source=deploy/aws/box/gate-lib.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/gate-lib.sh"
script_dir=$(dirname -- "$(realpath -- "${BASH_SOURCE[0]}")")

candidate='' candidate_env='' manifest='' cap='' budget='' scorer='' vocabulary='' resume='' run_id=''
while (($#)); do
  case "$1" in
    --help|-h) usage; exit 0 ;;
    --candidate|--candidate-env|--manifest|--cap|--budget|--scorer|--vocabulary|--resume|--run-id)
      (($#>=2)) && [[ -n $2 && $2 != --* ]] || fail 'missing flag value'
      flag=${1#--}
      flag=${flag//-/_}
      [[ -z ${!flag} ]] || fail 'repeated flag'
      printf -v "$flag" '%s' "$2"
      shift 2 ;;
    *) usage >&3; fail 'unknown flag' ;;
  esac
done
[[ $candidate =~ ^[0-9a-f]{40}$ && -f $candidate_env && -f $manifest &&
  -f $budget && -n $scorer && $cap =~ ^(0|[1-9][0-9]*)(\.([0-9]+))?$ &&
  $cap =~ [1-9] ]] || { usage >&3; fail 'invalid or missing required arguments'; }
[[ -z $run_id || -z $resume ]] || fail 'choose a new run id or resume'
for specified_id in "$run_id" "$resume"; do
  [[ -z $specified_id || $specified_id =~ ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$ ]] || fail 'invalid run id'
done
scorer=$(command -v -- "$scorer") && [[ -f $scorer && -x $scorer ]] || fail 'scorer executable not found'
scorer=$(realpath -- "$scorer") || fail 'cannot resolve scorer'
root=$(realpath -- "${GKG_ROOT:-/opt/gkg}") || fail 'cannot resolve deployed checkout'
gate_root=$(realpath -- "${GKG_GATE_ROOT:-/var/lib/gkg-gate}") || fail 'cannot resolve gate directory'
[[ -d $gate_root ]] || fail 'stage the gate directory before running'
manifest=$(realpath -- "$manifest") || fail 'cannot resolve manifest'
manifest_dir=$(dirname -- "$manifest")
candidate_env=$(realpath -- "$candidate_env") || fail 'cannot resolve candidate env'

# Check the override in decimal text, so a rounded 4.00 cannot authorize >4.
if [[ -z $resume && -z $run_id ]]; then
  run_id="$(date -u +%Y%m%dT%H%M%SZ)-$(od -An -N6 -tx1 /dev/urandom | tr -d '[:space:]')"
elif [[ -n $resume ]]; then
  run_id=$resume
fi
whole=${cap%%.*}
fraction=${cap#*.}
if ((${#whole} > 1)) || [[ $whole -gt 4 || ( $whole == 4 && $cap == *.* && $fraction =~ [1-9] ) ]]; then
  [[ -f $gate_root/overrides/cap-$run_id.txt ]] || fail "cap exceeds 4.00 USD; owner override required for $run_id"
fi
arm_cap=$(jq -ner --argjson cap "$cap" '$cap/2 | select(isfinite and .>0)') || fail 'invalid arm cap'

# The lock also excludes a second gate against the same box and staged files.
exec 9>"$gate_root/.runner.lock" || fail 'cannot open gate lock'
flock -n 9 || fail 'another gate runner holds the lock'
work=$(mktemp -d) || fail 'cannot create private working directory'
trap 'rm -rf -- "$work"' EXIT
trap 'exit 1' HUP INT TERM
# Let the caller handle a failed command substitution through its exit status.
trap 'if (( BASH_SUBSHELL == 0 )); then fail "runner I/O or command failure at line $LINENO"; fi' ERR
canonical_work=$(realpath -- "$work") || fail 'cannot resolve private working directory'
work=$canonical_work

run="$gate_root/runs/$run_id"
record="$run/run.json"
published="$gate_root/reports/$run_id"
cp -- "$manifest" "$work/manifest.json"
cp -- "$budget" "$work/budget.json"
manifest_hash=$(digest "$work/manifest.json")
budget_hash=$(digest "$work/budget.json")
jq -e '
  def usd: type=="number" and isfinite and .>=0;
  def tokens: type=="number" and isfinite and .>0 and .<=9007199254740991 and floor==.;
  [.base,.candidate] | all(.[];
    (.model|type=="string" and length>0) and (.ceiling_source|type=="string" and length>0) and
    ([.price_in_per_mtok,.price_out_per_mtok,.embedding_usd]|all(.[];usd)) and
    ([.max_prompt_tokens,.output_ceiling_tokens]|all(.[];tokens)))
' "$work/budget.json" >/dev/null || fail 'invalid budget file'
manifest_inputs
[[ $manifest == "$gate_root/$domain/"* ]] || fail 'manifest must be staged under its gate domain'

publish() {
  [[ $(digest "$manifest") == "$manifest_hash" ]] || fail 'manifest digest changed before scoring'
  mkdir -p -- "$gate_root/reports"
  [[ ! -e $published ]] || fail 'run report already published'
  local stage result problem
  problem=$(ledger_problem yes)
  if [[ -n $problem ]]; then
    update_run --arg error "$problem" '.terminal_failure=$error'
  fi
  problem=$(jq -r '.terminal_failure // ""' "$record")
  stage=$(mktemp -d "$gate_root/reports/.report-$run_id.XXXXXXXX") || fail 'cannot prepare report directory'
  if ! result=$("$scorer" eval-gate score --manifest "$manifest" --run "$run" --out "$stage") ||
    [[ ! -s $stage/report.json || ! -s $stage/report.md ]]; then
    rm -rf -- "$stage"
    fail 'scorer failed to produce both reports'
  fi
  jq -e --arg result "$result" '.status==$result and
    (.status=="PASS" or .status=="FAIL" or .status=="NEEDS-LABELS" or .status=="INCOMPLETE")' \
    "$stage/report.json" >/dev/null || fail 'invalid scorer verdict'
  mv -- "$stage" "$published"
  printf '%s\n' "$result"
  if [[ -n $problem ]]; then fail "$problem"; fi
}

if [[ -n $resume ]]; then
  [[ -f $record ]] || fail 'resume run not found'
  jq -e --arg id "$run_id" --arg sha "$candidate" --arg cap "$cap" --arg manifest "$manifest_hash" --arg budget "$budget_hash" '
    .version==1 and .run_id==$id and .candidate_sha==$sha and .authorized_cap==$cap and
    .manifest_sha256==$manifest and .budget_sha256==$budget
  ' "$record" >/dev/null || fail 'resume identity or input digest mismatch'
  if jq -e '.terminal_failure != null' "$record" >/dev/null; then
    # The recorded stop is enough to publish INCOMPLETE without a live probe.
    if jq -e '.finalized | not' "$record" >/dev/null; then update_run '.finalized=true'; fi
    publish
    exit 0
  fi
  vocab_hash=$(jq -r --arg domain "$domain" '.vocabulary[$domain] // ""' "$record")
else
  vocab_hash=
  if [[ -n $vocabulary ]]; then
    [[ -f $vocabulary ]] || fail 'missing vocabulary file'
    vocab_hash=$(digest "$vocabulary")
  fi
fi
if [[ -n $vocab_hash ]]; then
  [[ $vocab_hash =~ ^[0-9a-f]{64}$ ]] || fail 'invalid vocabulary digest'
  vocab_dir="$gate_root/vocabulary/$vocab_hash"
  vocab_file="$vocab_dir/$domain.json"
  if [[ -z $resume && ! -e $vocab_file ]]; then
    mkdir -p -- "$vocab_dir"
    install -m 0644 -- "$vocabulary" "$vocab_dir/.staged"
    [[ $(digest "$vocab_dir/.staged") == "$vocab_hash" ]] || fail 'vocabulary digest changed during staging'
    mv -- "$vocab_dir/.staged" "$vocab_file"
  fi
fi
verify_vocabulary() {
  if [[ -n $vocabulary ]]; then
    [[ -f $vocabulary && $(digest "$vocabulary") == "$vocab_hash" ]] || fail 'input vocabulary digest mismatch'
  fi
  vocabulary_matches || fail 'staged vocabulary digest mismatch'
}
vocabulary_matches() {
  [[ -z $vocab_hash || ( -f $vocab_file && ! -L $vocab_file && $(digest "$vocab_file") == "$vocab_hash" ) ]]
}
verify_vocabulary

if [[ -n $resume ]] && jq -e '.finalized' "$record" >/dev/null; then
  publish
  exit 0
fi
# The live Compose project is found without loading its dotenv file.
docker ps --filter label=com.docker.compose.service=gkg --format '{{.ID}}' >"$work/live"
mapfile -t live <"$work/live"
(( ${#live[@]} == 1 )) && [[ ${live[0]} =~ ^[a-zA-Z0-9]+$ ]] || fail 'expected one live Compose gkg service'
docker inspect "${live[0]}" >"$work/live.json"
project=$(jq -er --arg root "$root" '.[0].Config.Labels |
  select(.["com.docker.compose.project.working_dir"] as $dir | $dir==$root or $dir==($root+"/deploy")) |
  .["com.docker.compose.project"] | select(type=="string" and length>0)' "$work/live.json") ||
  fail 'live Compose service does not match the deployed checkout'
project_dir=$(jq -er '.[0].Config.Labels["com.docker.compose.project.working_dir"]' "$work/live.json")
base_sha=$(<"$root/.deployed-sha")
[[ $base_sha =~ ^[0-9a-f]{40}$ ]] || fail 'invalid deployed base SHA'
base_image=$(jq -er '.[0].Image | select(type=="string" and startswith("sha256:"))' "$work/live.json")
network=$(jq -er '.[0].NetworkSettings.Networks | keys | select(length==1) | .[0]' "$work/live.json")
port=$(jq -er '.[0].NetworkSettings.Ports["8080/tcp"] |
  map(select(.HostIp=="127.0.0.1")) | select(length==1) | .[0].HostPort |
  select(test("^[0-9]{1,5}$"))' "$work/live.json") || fail 'live service has no loopback port'
base_url="http://127.0.0.1:$port"
jq -ec '.[0].Config.Env' "$work/live.json" | encode_env "$work/base.env" || fail 'invalid live service environment'
awk '/^GKG_API_KEY=./ {print "Authorization: Bearer " substr($0,13); found=1} END {exit !found}' \
  "$work/base.env" >"$work/header" || fail 'live service bearer unavailable'
base_env_hash=$(digest "$work/base.env")

phase=start
if [[ -z $resume ]]; then
  mkdir -p -- "$gate_root/runs"
  [[ ! -e $run ]] || fail 'run directory already exists'
  setup=$(mktemp -d "$gate_root/runs/.run-$run_id.XXXXXXXX")
  mkdir -- "$setup/outputs" "$setup/receipts" "$setup/ledgers"
  jq -n --arg id "$run_id" --arg base "$base_sha" --arg sha "$candidate" --arg cap "$cap" \
    --argjson usd "$cap" --arg domain "$domain" --arg vocab "$vocab_hash" \
    --arg budget "$budget_hash" --arg manifest "$manifest_hash" '
    {version:1,run_id:$id,base_sha:$base,candidate_sha:$sha,authorized_cap:$cap,cap_usd:$usd,
     budget_sha256:$budget,manifest_sha256:$manifest,finalized:false,terminal_failure:null,phases:[],
     attempts:[],relaunches:[],ledger_genesis:{},
     vocabulary:(if $vocab=="" then {} else {($domain):$vocab} end)}
  ' >"$setup/run.json"
  mv -- "$setup" "$run"
else
  jq -e --arg sha "$base_sha" '.base_sha==$sha' "$record" >/dev/null || fail 'deployed base SHA changed'
  if jq -e '.phases | length > 0' "$record" >/dev/null; then phase=resume; fi
fi
printf 'gkg-gate: run %s\n' "$run_id" >&3

finish() {
  local problem=${1:-} evidence
  if [[ -n $problem ]]; then
    update_run --arg error "$problem" '.terminal_failure=$error'
  fi
  if evidence=$(collect_probe end); then
    if [[ -z $problem ]]; then problem=$(probe_problem "$evidence"); fi
  else
    evidence=null
    problem=${problem:-end_probe_failed}
  fi
  update_run --arg error "$problem" --argjson evidence "$evidence" '
    if $evidence != null then .phases += [$evidence] else . end |
    .finalized=true | .terminal_failure=(if $error=="" then null else $error end)'
  publish
  exit 0
}

if [[ -n $resume ]]; then
  problem=$(ledger_problem yes)
  if [[ -n $problem ]]; then finish "$problem"; fi
fi
evidence=$(collect_probe "$phase") || finish probe_failed
update_run --argjson evidence "$evidence" '.phases += [$evidence]'
problem=$(probe_problem "$evidence")
if [[ -n $problem ]]; then finish "$problem"; fi

# Render the candidate's files with Compose's live project directory so its
# resolved paths have the same meaning on deploy. Build only from the archive.
checkout="$work/candidate"
mkdir -- "$checkout"
git -C "$root" archive "$candidate" | tar -xf - -C "$checkout" || finish candidate_checkout_failed
compose=(docker compose --project-name "$project" --project-directory "$project_dir" --env-file "$candidate_env"
         -f "$checkout/deploy/docker-compose.yml")
if [[ ${LIGHT:-0} == 1 ]]; then compose+=(-f "$checkout/deploy/compose.light.yml"); fi
if [[ -n ${COMPOSE_EXTRA:-} ]]; then compose+=(-f "$COMPOSE_EXTRA"); fi
journal_override=$(/bin/sh "$script_dir/logging-mode.sh" "${LOGGING_MODE_FILE:-$root/logging.mode}" select-only) ||
  finish logging_mode_failed
if [[ -n $journal_override ]]; then compose+=(-f "$checkout/$journal_override"); fi
GKG_ENV_FILE="$candidate_env" "${compose[@]}" config --format json >"$work/compose.json" || finish compose_render_failed
compose_hash=$(jq -ceS '.services.gkg | objects' "$work/compose.json" | sha256sum | cut -d' ' -f1) ||
  finish compose_render_failed
vocab_parent=
if [[ -n $vocab_hash ]]; then
  vocab_parent=$(jq -er '
    .services.gkg.environment |
    if has("GKG_VOCABULARY_DIR") then .GKG_VOCABULARY_DIR else "/etc/gkg/data/vocabulary" end |
    select(type=="string" and startswith("/") and (test("[\u0000-\u001f\",]")|not)) |
    if .=="/" then . else sub("/$";"") |
      select(split("/")[1:] | all(.[]; .!="" and .!="." and .!="..")) end
  ' "$work/compose.json") || finish invalid_vocabulary_directory
  vocab_dest="${vocab_parent%/}/$domain.json"
fi
jq -e '.services.gkg.environment | select(type=="object") |
  to_entries | map(select(.value!=null) | .key+"="+(.value|tostring))' "$work/compose.json" |
  encode_env "$work/candidate.env" || finish candidate_env_invalid
candidate_env_hash=$(digest "$work/candidate.env")

jq -er '.[0].Mounts | .[] |
  select(.Type=="bind" and .RW==false and (.Destination=="/labels" or .Destination=="/etc/gkg/data")) |
  [.Source,.Destination]|@tsv' "$work/live.json" >"$work/base.binds" || finish missing_base_config_mounts
jq -er --arg labels "$root/labels" --arg archived "$checkout/labels" '
  .services.gkg.volumes | .[] | select(.type=="bind" and .read_only==true) |
  if .target=="/labels" and .source==$labels then [$archived,.target]|@tsv
  elif .target=="/labels" or .target=="/etc/gkg/data" then [.source,.target]|@tsv
  else error("unrecognized read-only config mount") end' "$work/compose.json" >"$work/candidate.binds" ||
  finish invalid_candidate_config_mounts
cp -- "$work/base.binds" "$work/base.mounts"
prepare_candidate_binds
base_binds_hash=$(config_bind_digest base) || finish config_changed
candidate_binds_hash=$(config_bind_digest candidate) || finish config_changed
bindings=$(jq -nc --arg base_sha "$base_sha" --arg base_image "$base_image" --arg base_env "$base_env_hash" \
  --arg candidate_env "$candidate_env_hash" --arg config "$compose_hash" --arg network "$network" \
  --arg base "$base_binds_hash" --arg candidate "$candidate_binds_hash" '
  {$base_sha,$base_image,$base_env,$candidate_env,$config,$network,config_bind_sha256:{$base,$candidate}}')
if jq -e '.bindings == null' "$record" >/dev/null; then
  update_run --argjson bindings "$bindings" '.bindings=$bindings'
else
  jq -e --argjson binding "$bindings" '.bindings.config_bind_sha256==$binding.config_bind_sha256' "$record" >/dev/null ||
    finish config_changed
  jq -e --argjson binding "$bindings" '(.bindings|del(.candidate_image))==$binding' "$record" >/dev/null ||
    fail 'resume launch evidence digest mismatch'
fi

image_binding=$(jq -r '.bindings.candidate_image // ""' "$record")
if [[ -n $image_binding ]] && candidate_image=$(docker image inspect --format '{{.Id}}' "$image_binding"); then
  [[ $candidate_image == "$image_binding" ]] || finish invalid_candidate_image
else
  jq -e '.attempts | length == 0' "$record" >/dev/null || finish candidate_image_missing
  tag="gkg-gate:$candidate"
  docker build --tag "$tag" --file "$checkout/deploy/Dockerfile.gkg" "$checkout" >/dev/null || finish candidate_build_failed
  candidate_image=$(docker image inspect --format '{{.Id}}' "$tag") || finish candidate_image_missing
  [[ $candidate_image == sha256:* && $candidate_image != *$'\n'* ]] || finish invalid_candidate_image
  update_run --arg image "$candidate_image" '.bindings.candidate_image=$image'
fi
write_ledgers || finish invalid_ledger

record_attempt_exit() {
  local status=$1 snapshot=$2 bytes hash
  if ! cp -- "$run/ledgers/$arm.jsonl" "$snapshot" || [[ ! -s $snapshot ]]; then
    if [[ $status == 4 ]]; then finish ledger_stop; fi
    finish invalid_ledger
  fi
  bytes=$(ledger_bytes "$snapshot")
  hash=$(digest "$snapshot")
  update_run --arg id "$invocation" --argjson status "$status" --argjson bytes "$bytes" --arg hash "$hash" '
    (.attempts[] | select(.invocation_id==$id)) +=
      {exit_status:$status,ledger_prefix_bytes:$bytes,ledger_prefix_sha256:$hash}'
}

record_receipt() {
  local status=$1 item=$2 summary=$3 ended output_hash rows
  ended=$(now)
  output_hash=$(digest "$output")
  rows=$(wc -l <"$output" | tr -d '[:space:]')
  jq -n --argjson item "$item" --argjson status "$status" --arg end "$ended" \
    --arg run "$run_id" --arg git "$git_sha" --arg image "$image" --arg env "$env_hash" \
    --arg config "$config_hash" --arg binds "$binds_hash" --arg vocab "$arm_vocab" --arg budget "$budget_hash" \
    --arg output "$output_hash" --argjson rows "$rows" --argjson ledger "$summary" '
    $item | {version:1,run_id:$run,arm,set,repeat,attempt,invocation_id,history_profile,started_at,
      ended_at:$end,exit_status:$status,rows_written:$rows,truncated_bytes,
      git_sha:$git,image_id:$image,env_sha256:$env,rendered_config_sha256:$config,
      config_bind_sha256:$binds,
      vocabulary_sha256:$vocab,budget_sha256:$budget,questions_sha256,output_sha256:$output,
      ledger:("ledgers/"+.arm+".jsonl"),settled_usd:$ledger.settled,
      ledger_prefix_bytes,ledger_prefix_sha256}
  ' >"$run/.receipt"
  mv -- "$run/.receipt" "$receipt"
}

launch_attempt() {
  local allotment=$1 resumed=$2 src dest genesis status=0 removed
  vocabulary_matches || finish vocabulary_digest_mismatch
  verify_config_binds || finish config_changed
  [[ $(digest "$work/questions/$set") == "$questions_sha" ]] || finish questions_digest_mismatch
  if [[ $resumed == yes ]]; then
    removed=$(truncate_tail "$output") || finish output_truncation_failed
    update_run --arg at "$(now)" --arg id "$invocation" --argjson removed "$removed" '
      .relaunches += [{at:$at,invocation_id:$id,phase:"relaunch"}] |
      (.attempts[]|select(.invocation_id==$id)).truncated_bytes += $removed'
  fi
  mounts=()
  while IFS=$'\t' read -r src dest; do
    bind_mount "$src" "$dest" ',readonly'
  done <"$work/$arm.mounts"
  if [[ -n $arm_vocab ]]; then
    bind_mount "$vocab_file" "$vocab_dest" ',readonly'
  fi
  bind_mount "$work/questions/$set" /gate.questions.jsonl ',readonly'
  bind_mount "$output" /gate.output.jsonl ''
  bind_mount "$run/ledgers/$arm.jsonl" /gate.ledger.jsonl ''
  genesis=$(jq -er --arg arm "$arm" '.ledger_genesis[$arm]' "$record")
  docker run --name "$invocation" --read-only --no-healthcheck --log-driver none \
    --cap-drop ALL --security-opt no-new-privileges --user "$uid_gid" \
    --network "$network" --memory 768m --cpus 1 --env-file /dev/stdin "${mounts[@]}" \
    "$image" eval-agent --snapshot "$run_id" --route responses --arm "$arm" --provider-arm DS \
    --questions /gate.questions.jsonl --out /gate.output.jsonl --ledger /gate.ledger.jsonl \
    --ledger-genesis "$genesis" --manifest "$questions_sha" --run-id "$invocation" \
    --allotment "$allotment" --history-profile "$profile" <"$work/$arm.env" >/dev/null || status=$?
  # 125 is a Docker error. A daemon disconnect can leave the container alive
  # with no eval-agent exit status, so do not admit a fresh invocation.
  if [[ $status == 125 ]]; then
    finish ambiguous_interruption
  fi
  record_attempt_exit "$status" "$snapshot"
}

run_slot() {
  local arm=$1 set=$2 profile=$3 questions_sha=$4 repeat=$5 attempt=1
  local git_sha image env_hash config_hash binds_hash arm_vocab item summary status allotment resumed container
  local invocation output receipt problem fields bytes hash snapshot="$work/receipt-ledger"
  if [[ $arm == base ]]; then
    git_sha=$base_sha image=$base_image env_hash=$base_env_hash config_hash=
    binds_hash=$base_binds_hash arm_vocab=
  else
    git_sha=$candidate image=$candidate_image env_hash=$candidate_env_hash config_hash=$compose_hash
    binds_hash=$candidate_binds_hash arm_vocab=$vocab_hash
  fi
  while :; do
    invocation="$run_id-$arm-$set-$repeat-$attempt"
    output="$run/outputs/$invocation.jsonl"
    receipt="$run/receipts/$invocation.json"
    if [[ -f $receipt ]]; then
      status=$(jq -er '.exit_status' "$receipt")
    else
      resumed=no
      item=$(jq -c --arg id "$invocation" '[.attempts[]|select(.invocation_id==$id)] | first // null' "$record")
      if [[ $item == null ]]; then
        # Verify and account from the same ledger bytes before granting a new allotment.
        cp -- "$run/ledgers/$arm.jsonl" "$work/admission-ledger" || finish invalid_ledger
        problem=$(ledger_problem no "$arm")
        if [[ -n $problem ]]; then finish "$problem"; fi
        summary=$(ledger_summary "$arm" "$invocation" "$work/admission-ledger") || finish invalid_ledger
        allotment=$(next_allotment "$arm" "$(jq -r '.committed' <<<"$summary")")
        if [[ $allotment == 0 ]]; then
          if ((attempt>1)); then finish budget_exhausted_by_failed_attempt; fi
          finish budget_exhausted
        fi
        touch -- "$output"
        update_run --arg id "$invocation" --arg arm "$arm" --arg set "$set" --arg profile "$profile" \
          --arg questions_sha "$questions_sha" --arg at "$(now)" --argjson repeat "$repeat" \
          --argjson attempt "$attempt" --argjson allotment "$allotment" '
          .attempts += [{invocation_id:$id,arm:$arm,set:$set,repeat:$repeat,attempt:$attempt,state:"started",
             started_at:$at,history_profile:$profile,questions_sha256:$questions_sha,
             allotment_usd:$allotment,truncated_bytes:0}]'
      else
        allotment=$(jq -r '.allotment_usd' <<<"$item")
        status=$(jq -r '.exit_status // ""' <<<"$item")
        if [[ -z $status ]]; then
          container=$(docker ps -a --filter "name=^/$invocation$" --format '{{.ID}}') ||
            fail 'cannot check interrupted invocation'
          if [[ -n $container ]]; then
            status=$(docker inspect "$container" | jq -er '.[0].State |
              if .Status=="exited" then .ExitCode else empty end') ||
              fail 'interrupted invocation container has yet to exit'
            record_attempt_exit "$status" "$snapshot"
          else
            problem=$(ledger_problem no)
            if [[ -n $problem ]]; then finish "$problem"; fi
            summary=$(ledger_summary "$arm" "$invocation") || finish ambiguous_interruption
            jq -e '.closed' <<<"$summary" >/dev/null || finish ambiguous_interruption
            resumed=yes
          fi
        fi
      fi
      if [[ $item == null || $resumed == yes ]]; then
        launch_attempt "$allotment" "$resumed"
      fi
      item=$(jq -ce --arg id "$invocation" '.attempts[]|select(.invocation_id==$id)' "$record")
      fields=$(jq -er '[.exit_status,.ledger_prefix_bytes,.ledger_prefix_sha256] | @tsv' <<<"$item")
      IFS=$'\t' read -r status bytes hash <<<"$fields"
      # Use the checkpointed bytes for accounting, closure and receipt evidence.
      read_ledger_prefix "$run/ledgers/$arm.jsonl" "$bytes" "$hash" "$snapshot" || finish ledger_rollback
      problem=$(attempt_allotment_problem "$invocation" "$snapshot")
      if [[ -n $problem ]]; then finish "$problem"; fi
      if ! summary=$(ledger_summary "$arm" "$invocation" "$snapshot"); then
        if [[ $status != 0 ]]; then record_receipt "$status" "$item" '{"settled":null}'; fi
        if [[ $status == 4 ]]; then finish ledger_stop; fi
        finish invalid_ledger
      fi
      if [[ $status == 0 ]] && ! jq -e '.closed' <<<"$summary" >/dev/null; then
        finish invalid_ledger
      fi
      record_receipt "$status" "$item" "$summary"
      docker rm "$invocation" >/dev/null || true
    fi
    case "$status" in
      0) return ;;
      4) finish ledger_stop ;;
    esac
    # A16 allows a fresh invocation after a known failure. Limit each slot to
    # one such retry, and let the ledger commitment determine admission.
    if ((attempt>=2)); then finish eval_agent_failed; fi
    attempt=$((attempt+1))
  done
}

uid_gid="$(id -u):$(id -g)"
max_repeat=$(cut -f4 "$work/sets" | sort -nr | head -n 1)
for ((repeat=1; repeat<=max_repeat; repeat++)); do
  while IFS=$'\t' read -r set file questions_sha repeats profile; do
    if ((repeat<=repeats)); then
      run_slot base "$set" "$profile" "$questions_sha" "$repeat"
      run_slot candidate "$set" "$profile" "$questions_sha" "$repeat"
    fi
  done <"$work/sets"
done
verify_config_binds || finish config_changed
finish

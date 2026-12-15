#!/usr/bin/env bash
# shellcheck shell=bash
# shellcheck disable=SC2016,SC2154 # jq variables and inputs from gate-run.sh.

now() { date -u +%FT%TZ; }
digest() { sha256sum <"$1" | cut -d' ' -f1; }

update_run() {
  jq "$@" "$record" >"$run/.run.json" && mv -f -- "$run/.run.json" "$record"
}

# Docker's env-file format is literal KEY=VALUE with one entry per line.
# Refuse values it cannot carry losslessly.
encode_env() {
  jq -er '
    if type != "array" or any(.[]; type != "string" or
       (test("^[A-Za-z_][A-Za-z0-9_]*=")|not) or test("[\r\n\u0000]"))
       or (map(split("=")[0]) | length != (unique|length))
    then error("environment cannot be represented") else sort[] end
  ' >"$1"
}

collect_probe() {
  local phase=$1 at in_flight=0 done_count=0 status count marks
  at=$(now)
  for status in received fetched chunked extracted merged verifying 'done'; do
    count=$(curl -q -fsS --noproxy '*' --connect-timeout 2 --max-time 15 \
      -H "@$work/header" "$base_url/v1/documents?domain=$domain&status=$status&limit=1000" |
      jq -er 'if (.documents|type) == "array" then .documents|length else error("invalid documents") end') || return 1
    if [[ $status == "done" ]]; then
      done_count=$count
    else
      in_flight=$((in_flight + count))
    fi
  done
  marks=$(curl -q -fsS --noproxy '*' --connect-timeout 2 --max-time 15 \
    -H "@$work/header" "$base_url/v1/products/stores" |
    jq -ce --arg domain "$domain" --argjson done_count "$done_count" '
      def count: type=="number" and .>=0 and floor==.;
      def nullable_string: .==null or type=="string";
      if (.stores|type) != "array" or (has("active_release_id")|not) or
        (.active_release_id|nullable_string|not) then error("invalid stores") else . end |
      .stores as $stores |
      {domain:$domain,active_release_id,done_documents:$done_count,stores:
        (reduce $stores[] as $store ({};
          if ($store.store|type)!="string" or ($store.store|length)==0 or has($store.store) then
            error("invalid store identity")
          else .[$store.store] = ($store |
            if (has("release_id") and has("pushed_at") and has("materialized_activation_seq") and
              (.release_id|nullable_string) and (.pushed_at|nullable_string) and
              (.materialized_activation_seq|.==null or count) and
              ([.seen_seq,.snapshot_seq,.product_count,.edge_count,(.variant_count // 0)]|all(.[];count)))
            then {seen_seq,snapshot_seq,product_count,edge_count,variant_count:(.variant_count // 0),
                  pushed_at,release_id,materialized_activation_seq}
            else error("invalid store watermark") end)
          end))}
    ') || return 1
  jq -nc --arg phase "$phase" --arg at "$at" --argjson flight "$in_flight" --argjson marks "$marks" \
    '{phase:$phase,at:$at,idle:{in_flight_documents:$flight},watermarks:$marks}'
}

probe_problem() {
  jq -r --argjson probe "$1" '
    if $probe.idle.in_flight_documents != 0 then "non-idle"
    elif $probe.watermarks != .phases[0].watermarks then "watermarks_changed"
    else "" end
  ' "$record"
}

manifest_inputs() {
  local file wanted actual path
  jq -e '
    def name: type=="string" and test("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,62}$");
    def path: type=="string" and test("^[^/\\\u0000-\u001f]+(/[^/\\\u0000-\u001f]+)*$") and
      (split("/")|all(.[]; .!="." and .!=".."));
    .version == 1 and (.domain|type=="string" and test("^[a-z0-9-]{1,40}$")) and
    (.kind=="regression" or .kind=="promotion") and (.labels|path) and
    ([.thresholds.t1,.thresholds.t2,.thresholds.floor]|all(.[];type=="number" and isfinite)) and
    (.files|type)=="object" and (.files[.gold] != null and .files[.rubrics] != null and .files[.labels]==null) and
    (.files|to_entries|all(.[]; (.key|path) and (.value|type=="string" and test("^[a-f0-9]{64}$")))) and
    (.sets|type)=="array" and any(.sets[]; .name=="normal") and
    ([.sets[].name]|length==(unique|length)) and
    (. as $m | all(.sets[]; (.name|name) and .kind=="fixed" and (.file|path) and $m.files[.file]!=null and
      ((.repeats // 0)|type=="number" and .>=0 and .<=2147483647 and floor==.) and
      ((.history_profile // "commerce")|.=="commerce" or .=="webui")))
  ' "$work/manifest.json" >/dev/null || fail 'invalid gate manifest'
  domain=$(jq -r '.domain' "$work/manifest.json")
  mkdir -- "$work/questions"
  while IFS=$'\t' read -r file wanted; do
    path=$(realpath -- "$manifest_dir/$file") || fail 'cannot resolve pinned manifest file'
    [[ $path == "$manifest_dir/"* && -f $path ]] || fail 'pinned manifest file is outside the manifest directory'
    actual=$(digest "$path") || fail 'cannot hash pinned manifest file'
    [[ $actual == "$wanted" ]] || fail 'manifest file digest mismatch'
  done < <(jq -r '.files|to_entries[]|[.key,.value]|@tsv' "$work/manifest.json")
  jq -r '. as $m | .sets[] | [.name,.file,$m.files[.file],(if (.repeats // 0)==0 then 3 else .repeats end),
         (.history_profile // "commerce")]|@tsv' "$work/manifest.json" >"$work/sets"
  local set
  while IFS=$'\t' read -r set file wanted _ _; do
    cp -- "$manifest_dir/$file" "$work/questions/$set" || fail 'cannot stage questions'
    [[ $(digest "$work/questions/$set") == "$wanted" ]] || fail 'questions digest mismatch'
    jq -se --arg domain "$domain" 'length>0 and all(.[]; .domain==$domain and .include==["all"] and
      (.id|type=="string" and length>0))' "$work/questions/$set" >/dev/null || fail 'invalid questions'
  done <"$work/sets"
}

write_ledgers() {
  local arm genesis
  for arm in base candidate; do
    jq -c --arg arm "$arm" --arg t "$(now)" --argjson cap "$arm_cap" '
      .[$arm] | {ledger:"gkg-g1t2",provider:"DS",model,cap_usd:$cap,price_in_per_mtok,price_out_per_mtok,
        output_ceiling_tokens,ceiling_source,created:$t}
    ' "$work/budget.json" >"$run/ledgers/$arm.jsonl"
    genesis=$(digest "$run/ledgers/$arm.jsonl")
    update_run --arg arm "$arm" --arg genesis "$genesis" '.ledger_genesis[$arm]=$genesis'
  done
}

# Replay the arm ledger's accounting rows. Settles without usage retain their
# reservation. An unclosed allotment commits at least its full face value.
ledger_summary() {
  local arm=$1 invocation=$2 ledger="$run/ledgers/$1.jsonl" genesis
  genesis=$(jq -er --arg arm "$arm" '.ledger_genesis[$arm]' "$record") || return 1
  [[ $(head -n 1 "$ledger" | sha256sum | cut -d' ' -f1) == "$genesis" ]] || return 1
  [[ $(tail -c 1 "$ledger" | od -An -tu1 | tr -d '[:space:]') == 10 ]] || return 1
  jq -cse --arg arm "$arm" --arg id "$invocation" --slurpfile run "$record" '
    def usd: type=="number" and isfinite and .>=0;
    ($run[0].attempts | map(select(.arm==$arm)) | INDEX(.invocation_id)) as $attempts |
    reduce .[1:][] as $r ({};
      ($attempts[$r.run_id] // error("unknown invocation")) as $attempt |
      $r.run_id as $rid |
      if $r.family!="A" or $r.manifest!=$attempt.questions_sha256 then error("ledger identity mismatch") else . end |
      if $r.kind=="allot" and .[$rid]==null and ($r.allotment_usd|usd) and $r.allotment_usd==$attempt.allotment_usd then
        .[$rid]={allot:$r.allotment_usd,closed:false,settled:0,reservations:{}}
      elif .[$rid]==null or .[$rid].closed then error("unexpected ledger row")
      elif $r.kind=="close" then .[$rid].closed=true
      elif ($r.id|type)!="string" or ($r.attempt|type)!="number" or ($r.reserved_usd|usd|not) then
        error("invalid reservation identity")
      else
        ([$r.id,$r.attempt]|@json) as $key |
        if $r.kind=="reserve" and .[$rid].reservations[$key]==null and $r.settled_usd==null then
          .[$rid].reservations[$key]={reserved:$r.reserved_usd,cost:$r.reserved_usd,settled:false}
        elif $r.kind=="settle" and .[$rid].reservations[$key]!=null and
            (.[$rid].reservations[$key].settled|not) and .[$rid].reservations[$key].reserved==$r.reserved_usd and
            ($r.settled_usd|.==null or usd) then
          .[$rid].reservations[$key].settled=true |
          .[$rid].reservations[$key].cost=($r.settled_usd // $r.reserved_usd) |
          .[$rid].settled+=($r.settled_usd // 0)
        else error("invalid reservation transition") end
      end
    ) |
    {closed:(.[$id].closed // false),settled:(.[$id].settled // 0),
     committed:([to_entries[]|select(.key!=$id)|.value|
        ([.reservations[].cost]|add // 0) as $spent |
        if .closed then $spent else ([$spent,.allot]|max) end]|add // 0)}
  ' "$ledger"
}

next_allotment() {
  local arm=$1 committed=$2
  jq -nr --arg arm "$arm" --argjson cap "$arm_cap" --argjson committed "$committed" \
    --slurpfile b "$work/budget.json" --slurpfile r "$record" '
      $b[0][$arm] as $b |
      ([$r[0].attempts[]|select(.arm==$arm)]|length+1) as $launches |
      ($b.embedding_usd*$launches) as $emb |
      (($b.max_prompt_tokens*$b.price_in_per_mtok+
         $b.output_ceiling_tokens*$b.price_out_per_mtok)/1000000) as $margin |
      # Round down to a nanodollar and leave room for floating-point sums.
      ([$cap,$committed,$emb,$margin]|max) as $scale |
      (($cap-$committed-$emb-$margin-$scale*1e-12*$launches)*1e9|floor)/1e9 |
      if isfinite and .>0 then tostring else "0" end
    '
}

truncate_tail() {
  local file=$1 size clean
  size=$(wc -c <"$file")
  if ((size == 0)) || [[ $(tail -c 1 "$file" | od -An -tu1 | tr -d '[:space:]') == 10 ]]; then
    printf '0\n'
    return
  fi
  clean=$(LC_ALL=C awk '{before=total; total+=length($0)+1} END {print before+0}' "$file") || return 1
  truncate -s "$clean" -- "$file" || return 1
  printf '%d\n' "$((size-clean))"
}

bind_mount() {
  local src=$1 dest=$2 mode=$3
  [[ $src == /* && $dest == /* && $src != *[\"\,]* && $dest != *[\"\,]* &&
    $src != *$'\n'* && $dest != *$'\n'* && -e $src ]] || fail 'invalid or missing gate bind mount'
  mounts+=(--mount "type=bind,src=$src,dst=$dest$mode")
}

prepare_candidate_binds() {
  local src dest prepared="$work/candidate.mounts" parent mountpoint
  while IFS=$'\t' read -r src dest; do
    if [[ $src == "$root/labels" && $dest == /labels ]]; then
      src="$checkout/labels"
    fi
    if [[ -n $vocab_hash && $vocab_dest == "$dest/"* ]]; then
      # The nested file mount needs a mountpoint inside the read-only parent.
      # Prepare it in a copy of the config directory on the box.
      parent="$work/vocab-parent"
      mkdir -- "$parent"
      cp -a -- "$src/." "$parent/"
      mountpoint=$(realpath -m -- "$parent/${vocab_dest#"$dest/"}")
      [[ $mountpoint == "$parent/"* ]] || finish invalid_vocabulary_mountpoint
      mkdir -p -- "$(dirname -- "$mountpoint")"
      [[ ! -e $mountpoint || -f $mountpoint ]] || finish invalid_vocabulary_mountpoint
      touch -- "$mountpoint"
      src=$parent
    fi
    printf '%s\t%s\n' "$src" "$dest" >>"$prepared"
  done <"$work/candidate.binds"
  mv -- "$prepared" "$work/candidate.binds"
}

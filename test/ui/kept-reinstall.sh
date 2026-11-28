# Real ZFS kept-data reinstall & set-aside test (#347):
#   1. Install t-kr on its own ZFS dataset zroot/t-krapps/t-kr and write sentinel v1
#   2. Delete t-kr keeping data -> verify System -> Cleanup shows it with "Install again"
#   3. Click "Install again", toggle "Start fresh instead" -> verify wizard says
#      "It will be set aside.", install fresh t-kr
#   4. Verify fresh dataset has no sentinel v1, set-aside dataset keeps sentinel v1
#      and appears as a kept copy in History -> Restore points, and deleting t-kr
#      with data destroys both cleanly
LOCS_FILE=/tmp/fjord-ui-kr-locations.json

before() {
  on "zfs list zroot/t-krapps >/dev/null 2>&1 || zfs create -o mountpoint=/t-krapps zroot/t-krapps"
  curl -s --max-time 20 -b "$FJORD_COOKIE" "$FJORD/api/settings/storage" > "$LOCS_FILE"
  locs=$(python3 -c 'import json,sys; l=json.load(open(sys.argv[1])).get("locations") or []; print(json.dumps({"locations": ["/t-krapps"] + [x for x in l if x != "/t-krapps"]}))' "$LOCS_FILE")
  curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
}

main() {
  run_js kept-reinstall -e STEP=install-first || return 1
  on "printf 'old-zfs-v1\n' > /t-krapps/t-kr/sentinel.txt"
  run_js kept-reinstall -e STEP=delete-and-fresh || return 1

  # Verify fresh dataset has no old sentinel and set-aside dataset preserved it.
  if on "[ ! -e /t-krapps/t-kr/sentinel.txt ]"; then
    say "PASS host fresh dataset: old sentinel is not in the fresh install"
  else
    say "FAIL host fresh dataset: old sentinel leaked into fresh install"
  fi
  if on "ls /t-krapps/t-kr.kept-*/sentinel.txt >/dev/null 2>&1 && grep -qx 'old-zfs-v1' /t-krapps/t-kr.kept-*/sentinel.txt"; then
    say "PASS host set-aside dataset: old-zfs-v1 preserved in t-kr.kept-*"
  else
    say "FAIL host set-aside dataset: missing t-kr.kept-*/sentinel.txt"
  fi

  run_js kept-reinstall -e STEP=cleanup || return 1
  if on "! zfs list -H -o name -r zroot/t-krapps | grep -q '^zroot/t-krapps/t-kr'"; then
    say "PASS host ZFS clean: both fresh and set-aside datasets destroyed"
  else
    say "FAIL host ZFS still has t-kr datasets: $(on 'zfs list -H -o name -r zroot/t-krapps | grep "^zroot/t-krapps/t-kr" | tr "\n" " "')"
  fi
}

after() {
  del_stack t-kr
  on "zfs destroy -rf zroot/t-krapps >/dev/null 2>&1 || true; rm -rf /t-krapps"
  locs=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); l=d.get("locations") or []; print(json.dumps({"locations": [] if l == [d.get("default")] else l}))' "$LOCS_FILE" 2>/dev/null)
  [ -n "$locs" ] && curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
  rm -f "$LOCS_FILE"
}

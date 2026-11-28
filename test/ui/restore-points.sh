# Real ZFS restore-points, daily scheduler, Keep forever, and kept-data lifecycle
# test. Uses disposable zroot/t-rpapps (/t-rpapps) and restores storage locations
# cleanly in after().
LOCS_FILE=/tmp/fjord-ui-rp-locations.json

before() {
  on "zfs list zroot/t-rpapps >/dev/null 2>&1 || zfs create -o mountpoint=/t-rpapps zroot/t-rpapps"
  curl -s --max-time 20 -b "$FJORD_COOKIE" "$FJORD/api/settings/storage" > "$LOCS_FILE"
  locs=$(python3 -c 'import json,sys; l=json.load(open(sys.argv[1])).get("locations") or []; print(json.dumps({"locations": ["/t-rpapps"] + [x for x in l if x != "/t-rpapps"]}))' "$LOCS_FILE")
  curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
}

main() {
  # Phase 1: Install t-rp on zroot/t-rpapps/t-rp, write sentinel v1, save manual restore point.
  run_js restore-points -e STEP=setup || return 1
  on "printf 'v1\n' > /t-rpapps/t-rp/sentinel.txt"
  run_js restore-points -e STEP=save-manual || return 1

  # Phase 2: Mutate sentinel to v2, restore manual snapshot keeping current data, verify v1 is back.
  on "printf 'v2\n' > /t-rpapps/t-rp/sentinel.txt"
  run_js restore-points -e STEP=restore-and-keep || return 1
  if on "[ \"\$(cat /t-rpapps/t-rp/sentinel.txt 2>/dev/null)\" = v1 ]"; then
    say "PASS host sentinel rolled back from v2 to v1"
  else
    say "FAIL host sentinel expected v1, got $(on 'cat /t-rpapps/t-rp/sentinel.txt 2>/dev/null')"
  fi

  # Phase 3: Toggle Keep forever on kept copy, delete kept copy, test Daily policy + Save now + unchanged skip.
  run_js restore-points -e STEP=daily-and-kept || return 1

  # Phase 4: Verify host cleanup of kept data after UI delete in System -> Cleanup.
  if on "! zfs list -H -o name -r zroot/t-rpapps | grep -q '^zroot/t-rpapps/t-rp'"; then
    say "PASS host ZFS clean: t-rp dataset and kept copies destroyed"
  else
    say "FAIL host ZFS still has t-rp datasets: $(on 'zfs list -H -o name -r zroot/t-rpapps | grep "^zroot/t-rpapps/t-rp" | tr "\n" " "')"
  fi
}

after() {
  del_stack t-rp
  on "zfs destroy -rf zroot/t-rpapps >/dev/null 2>&1 || true; rm -rf /t-rpapps"
  locs=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); l=d.get("locations") or []; print(json.dumps({"locations": [] if l == [d.get("default")] else l}))' "$LOCS_FILE" 2>/dev/null)
  [ -n "$locs" ] && curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
  rm -f "$LOCS_FILE"
}

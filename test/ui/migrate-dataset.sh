# Real ZFS dataset migration test: existing dataset adoption in place,
# in-place single-app move (with backup copy), stateless "No app data" badge,
# and cross-location bulk "Move all" (removing old folders). Creates disposable
# zroot/t-migapps (/t-migapps) and /t-migplain for the duration of the test and
# puts storage locations back afterwards.
LOCS_FILE=/tmp/fjord-ui-mig-locations.json

before() {
  on "zfs list zroot/t-migapps >/dev/null 2>&1 || zfs create -o mountpoint=/t-migapps zroot/t-migapps"
  on "zfs list zroot/t-migapps/t-mig-exist >/dev/null 2>&1 || zfs create zroot/t-migapps/t-mig-exist"
  on "mkdir -p /t-migapps/t-mig-a /t-migplain/t-mig-b /t-migplain/t-mig-c && printf 'exist-v1\n' > /t-migapps/t-mig-exist/sentinel.txt && printf 'alpha-v1\n' > /t-migapps/t-mig-a/sentinel.txt && printf 'beta-v1\n' > /t-migplain/t-mig-b/sentinel.txt && printf 'gamma-v1\n' > /t-migplain/t-mig-c/sentinel.txt && chmod 644 /t-migapps/t-mig-exist/sentinel.txt /t-migapps/t-mig-a/sentinel.txt /t-migplain/t-mig-b/sentinel.txt /t-migplain/t-mig-c/sentinel.txt"
  curl -s --max-time 20 -b "$FJORD_COOKIE" "$FJORD/api/settings/storage" > "$LOCS_FILE"
  locs=$(python3 -c 'import json,sys; l=json.load(open(sys.argv[1])).get("locations") or []; extra=["/t-migapps","/t-migplain"]; print(json.dumps({"locations": extra + [x for x in l if x not in extra]}))' "$LOCS_FILE")
  curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
}

after() {
  # Verify host ZFS datasets, sentinels, and backup/cleanup state before tearing down.
  if on "zfs list -H -o fjord:stack zroot/t-migapps/t-mig-exist 2>/dev/null | grep -qx t-mig-exist && [ \"\$(cat /t-migapps/t-mig-exist/sentinel.txt 2>/dev/null)\" = exist-v1 ] && zfs list -H -t snapshot -o name zroot/t-migapps/t-mig-exist 2>/dev/null | grep -q '@fjord-manual-' && ! ls -d /t-migapps/t-mig-exist.pre-dataset-* >/dev/null 2>&1"; then
    echo "PASS host zroot/t-migapps/t-mig-exist: existing dataset adopted in place with snapshot and no backup folder"
  else
    echo "FAIL host zroot/t-migapps/t-mig-exist: tag, sentinel, snapshot, or backup check failed"
  fi
  if on "zfs list -H -o fjord:stack zroot/t-migapps/t-mig-a 2>/dev/null | grep -qx t-mig-a && [ \"\$(cat /t-migapps/t-mig-a/sentinel.txt 2>/dev/null)\" = alpha-v1 ]"; then
    echo "PASS host zroot/t-migapps/t-mig-a: dataset tagged and sentinel intact"
  else
    echo "FAIL host zroot/t-migapps/t-mig-a: missing dataset, wrong tag, or sentinel mismatch"
  fi
  if on "ls -d /t-migapps/t-mig-a.pre-dataset-* >/dev/null 2>&1"; then
    echo "PASS host backup kept: /t-migapps/t-mig-a.pre-dataset-* exists"
  else
    echo "FAIL host backup kept: no /t-migapps/t-mig-a.pre-dataset-* found"
  fi
  if on "zfs list -H -o fjord:stack zroot/t-migapps/t-mig-b 2>/dev/null | grep -qx t-mig-b && zfs list -H -o fjord:stack zroot/t-migapps/t-mig-c 2>/dev/null | grep -qx t-mig-c && [ \"\$(cat /t-migapps/t-mig-b/sentinel.txt 2>/dev/null)\" = beta-v1 ] && [ \"\$(cat /t-migapps/t-mig-c/sentinel.txt 2>/dev/null)\" = gamma-v1 ]"; then
    echo "PASS host bulk cross-location datasets: t-mig-b and t-mig-c moved with sentinels intact"
  else
    echo "FAIL host bulk cross-location datasets: missing dataset or sentinel mismatch"
  fi
  if on "[ ! -e /t-migplain/t-mig-b ] && [ ! -e /t-migplain/t-mig-c ] && ! ls -d /t-migplain/t-mig-*.pre-dataset-* >/dev/null 2>&1"; then
    echo "PASS host bulk cleanup: old /t-migplain folders removed when backup unchecked"
  else
    echo "FAIL host bulk cleanup: old /t-migplain folders still present"
  fi

  del_stack t-mig-exist t-mig-a t-mig-b t-mig-c t-mig-none
  on "zfs destroy -rf zroot/t-migapps >/dev/null 2>&1 || true; rm -rf /t-migapps /t-migplain"
  locs=$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); l=d.get("locations") or []; print(json.dumps({"locations": [] if l == [d.get("default")] else l}))' "$LOCS_FILE" 2>/dev/null)
  [ -n "$locs" ] && curl -s -o /dev/null --max-time 20 -b "$FJORD_COOKIE" -H "Origin: $FJORD" -H 'Content-Type: application/json' -d "$locs" "$FJORD/api/settings/storage"
  rm -f "$LOCS_FILE"
}

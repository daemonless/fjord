# Seed a disposable CNI conflist on v6lab (quiet lab bridge with no DHCP wire
# mismatch) so network-edit.js can test idle full edits, safe-while-attached
# guards, pinned-IP refusal, and the expandable apps list without touching any
# real network.
before() {
  del_stack t-netedit
  del_net t-netedit-net podman
  on 'cat > /usr/local/etc/cni/net.d/t-netedit-net.conflist' <<'EOF'
{
  "cniVersion": "0.4.0",
  "name": "t-netedit-net",
  "plugins": [
    {
      "type": "epair",
      "master": "v6lab",
      "ipam": {
        "type": "host-local",
        "routes": [{"dst": "0.0.0.0/0"}],
        "ranges": [[{"subnet": "10.99.0.0/24", "gateway": "10.99.0.1", "rangeStart": "10.99.0.200", "rangeEnd": "10.99.0.250"}]]
      },
      "capabilities": {"ips": true, "mac": true}
    }
  ]
}
EOF
}

after() {
  del_stack t-netedit
  del_net t-netedit-net podman
  if on 'test -e /usr/local/etc/cni/net.d/t-netedit-net.conflist'; then
    echo "FAIL t-netedit-net: still on the host after Delete"
    on 'rm -f /usr/local/etc/cni/net.d/t-netedit-net.conflist'
  else
    echo "PASS t-netedit-net: removed through fjordd"
  fi
}

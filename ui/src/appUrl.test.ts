import { describe, it, expect, vi } from 'vitest';
import { openHow, appUrl, safeHttpUrl, setDirectHost } from './appUrl';

describe('appUrl', () => {
  // On its own LAN address a service publishes nothing, so the port comes from
  // the compose -- and only the container side listens there. notes' web
  // linked to 192.168.4.106:8001, its old host port.
  it('uses the container port at a service’s own address', () => {
    const compose = 'services:\n  web:\n    x-fjord-published:\n      - "8001:8000"\n';
    const url = appUrl({
      compose,
      ownAddress: true,
      linkHost: '192.168.4.106',
      status: { containers: [{ address: '192.168.4.106', ports: [] }] },
    });
    expect(url).toBe('http://192.168.4.106:8000');
  });

  // syncthing mid-update: on lan-dhcp and the bridge, the lease not
  // back yet, podman reporting its 10.89 bridge address first. Open went to
  // http://10.89.1.6:8384. No link beats a wrong one.
  it('never links to the engine\'s own pick for a stack on a LAN', () => {
    const compose = 'services:\n  syncthing:\n    ports:\n      - "8384:8384"\nx-fjord:\n  web_port: "8384"\n';
    const midUpdate = { compose, ownAddress: true, status: { containers: [{ address: '10.89.1.6', ports: [] }] } };
    expect(appUrl(midUpdate)).toBe('');
    expect(appUrl({ ...midUpdate, linkHost: '192.168.4.142' })).toBe('http://192.168.4.142:8384');
  });

  // spike-lan: whoami on lan, nothing published, no web port. The header
  // said "no address on lan yet" with the address in the Services panel.
  it('links an app on its own address that maps no port', () => {
    const compose = 'services:\n  web:\n    image: docker.io/traefik/whoami:v1.10\n';
    const lan = { compose, ownAddress: true, linkHost: '192.168.4.185' };
    expect(appUrl({ ...lan, status: { containers: [{ exposed: [8080] }] } })).toBe('http://192.168.4.185:8080');
    expect(appUrl({ ...lan, status: { containers: [{}] } })).toBe('http://192.168.4.185');
  });

  it('uses the host port when the link goes to the host', () => {
    vi.stubGlobal('location', { hostname: 'testhost' });
    const compose = 'services:\n  web:\n    ports:\n      - "8001:8000"\n';
    expect(appUrl({ compose, status: { containers: [{ ports: [] }] } })).toBe('http://testhost:8001');
    vi.unstubAllGlobals();
  });

  // clamav and mariadb have no web UI, and the catalog says so by leaving
  // out web_port. The first published port is a TCP socket, not a page.
  it('offers no link for a catalog app without a web port', () => {
    const compose = 'services:\n  clamav:\n    ports:\n      - "3310:3310"\n';
    expect(appUrl({ compose, state: { origin: { type: 'catalog' } }, status: { containers: [{ ports: [{ hostPort: 3310, containerPort: 3310 }] }] } })).toBe('');
  });

  it('still links a catalog app that has one', () => {
    const compose = 'services:\n  tautulli:\n    ports:\n      - "8181:8181"\n\nx-fjord:\n  web_port: "8181"\n';
    vi.stubGlobal('location', { hostname: 'testhost' });
    expect(appUrl({ compose, state: { origin: { type: 'catalog' } } })).toBe('http://testhost:8181');
    vi.unstubAllGlobals();
  });

  it('uses directHost instead of off-host proxy location.hostname for published ports', () => {
    const compose = 'services:\n  zot:\n    ports:\n      - "5000:5000"\n\nx-fjord:\n  web_port: "5000"\n';
    vi.stubGlobal('location', { hostname: 'fjord-fresh.testbench.example' });
    setDirectHost('192.168.86.222');
    try {
      expect(appUrl({ compose, state: { origin: { type: 'catalog' } } })).toBe('http://192.168.86.222:5000');
    } finally {
      setDirectHost('');
      vi.unstubAllGlobals();
    }
  });
});

// web_port is the host side (${WEB_PORT}). At a service's own address only
// the container side listens, so a renumbered host port must not leak into
// the link.
describe('appUrl web_port hint', () => {
  const compose =
    'services:\n  app:\n    x-fjord-published:\n      - "${WEB_PORT}:8181"\n\nx-fjord:\n  web_port: "${WEB_PORT}"\n';
  it('uses the container port at the service’s own address', () => {
    expect(
      appUrl({ compose, env: 'WEB_PORT=9000\n', ownAddress: true, linkHost: '192.168.4.235', state: { origin: { type: 'catalog' } } }),
    ).toBe('http://192.168.4.235:8181');
  });
  it('keeps the host port when the link goes to the host', () => {
    vi.stubGlobal('location', { hostname: 'testhost' });
    const onHost = compose.replace('x-fjord-published', 'ports');
    expect(appUrl({ compose: onHost, env: 'WEB_PORT=9000\n', state: { origin: { type: 'catalog' } } })).toBe('http://testhost:9000');
    vi.unstubAllGlobals();
  });
  it('uses the container port on host networking, where the mapping is parked', () => {
    vi.stubGlobal('location', { hostname: 'testhost' });
    const parked = 'services:\n  app:\n    x-fjord-published:\n      - "${WEB_PORT}:3000"\n    network_mode: host\n\nx-fjord:\n  web_port: "${WEB_PORT}"\n';
    expect(appUrl({ compose: parked, env: 'WEB_PORT=3131\n', state: { origin: { type: 'catalog' } } })).toBe('http://testhost:3000');
    vi.unstubAllGlobals();
  });
  it('keeps a host-network hint that maps nothing', () => {
    const hostNet = 'services:\n  app:\n    network_mode: host\n\nx-fjord:\n  web_port: "8123"\n';
    expect(appUrl({ compose: hostNet, ownAddress: true, linkHost: '192.168.4.10' })).toBe('http://192.168.4.10:8123');
  });
});

// The note beside Open for an app on its own address: the container port
// is the app's, web_port is the host's, and the two can differ.
describe('openHow', () => {
  const own = 'services:\n  app:\n    networks:\n      lan86:\n        ipv4_address: 192.168.86.14\n    x-fjord-published:\n      - "${WEB_PORT}:80"\n\nx-fjord:\n  web_port: "${WEB_PORT}"\n';
  it('explains the container port against web_port', () => {
    expect(openHow({ compose: own, env: 'WEB_PORT=8094', ownAddress: true } as any)).toBe("on its own address: port 80 is the app's own; 8094 would be this host's");
  });
  it('says only that it is on its own address when the ports agree', () => {
    const same = own.replace('${WEB_PORT}:80', '${WEB_PORT}:8094');
    expect(openHow({ compose: same, env: 'WEB_PORT=8094', ownAddress: true } as any)).toBe('on its own address');
  });
  it('says nothing for an app behind the host', () => {
    const behind = 'services:\n  app:\n    ports:\n      - "8094:80"\n\nx-fjord:\n  web_port: "8094"\n';
    expect(openHow({ compose: behind, env: '' } as any)).toBe('');
  });
});

describe('safeHttpUrl', () => {
  it('accepts http and https URLs', () => {
    expect(safeHttpUrl('http://192.168.1.10:8080')).toBe('http://192.168.1.10:8080');
    expect(safeHttpUrl('https://radarr.apps.lan/')).toBe('https://radarr.apps.lan/');
    expect(safeHttpUrl('  https://example.com/path  ')).toBe('https://example.com/path');
  });

  it('rejects non-http schemes and invalid URLs', () => {
    expect(safeHttpUrl('javascript:alert(1)')).toBe('');
    expect(safeHttpUrl('data:text/html,<script>alert(1)</script>')).toBe('');
    expect(safeHttpUrl('vbscript:msgbox(1)')).toBe('');
    expect(safeHttpUrl('file:///etc/passwd')).toBe('');
    expect(safeHttpUrl('not a url')).toBe('');
    expect(safeHttpUrl('')).toBe('');
    expect(safeHttpUrl(null)).toBe('');
    expect(safeHttpUrl(undefined)).toBe('');
  });
});

describe('persistent jails without web UI', () => {
  it('omits Open URL on a bare persistent jail on its own LAN IP unless a web port is configured', () => {
    const bareJail = {
      compose: 'services:\n  runtime:\n    image: ghcr.io/freebsd/freebsd-runtime:15.2\n',
      ownAddress: true,
      linkHost: '192.168.1.50',
      state: { persistent_jail: true, origin: { type: 'jail' } },
    };
    expect(appUrl(bareJail)).toBe('');

    const webJail = {
      ...bareJail,
      compose:
        'x-fjord:\n  info:\n    web_port: 8080\nservices:\n  runtime:\n    image: ghcr.io/freebsd/freebsd-runtime:15.2\n    ports:\n      - "8080:8080"\n',
      state: { persistent_jail: true, origin: { type: 'jail' } },
    };
    expect(appUrl(webJail)).toBe('http://192.168.1.50:8080');
  });
});

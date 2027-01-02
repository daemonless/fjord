import { describe, expect, it } from 'vitest';
import { clearDemoStorage, DemoSandbox, type DemoFixturesBundle } from './sandbox';

function makeMemoryStorage(): Storage {
  const map = new Map<string, string>();
  return {
    get length() {
      return map.size;
    },
    clear() {
      map.clear();
    },
    getItem(key: string) {
      return map.has(key) ? map.get(key)! : null;
    },
    key(index: number) {
      return Array.from(map.keys())[index] ?? null;
    },
    removeItem(key: string) {
      map.delete(key);
    },
    setItem(key: string, value: string) {
      map.set(key, value);
    },
  };
}

async function readStreamText(stream?: ReadableStream<Uint8Array>): Promise<string> {
  if (!stream) return '';
  const reader = stream.getReader();
  const dec = new TextDecoder();
  let out = '';
  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    out += dec.decode(value, { stream: true });
  }
  out += dec.decode();
  return out;
}

function sampleFixtures(): DemoFixturesBundle {
  return {
    version: 'abc123def456',
    generatedAt: '2026-09-21T00:00:00Z',
    get: {
      '/api/about': { os: 'freebsd', arch: 'amd64', version: '0.5.0', catalogs: 1 },
      '/api/settings/storage': { appData: ['/containers'] },
      '/api/settings/storage/datasets': { suggestedDataset: 'zroot/containers' },
      '/api/folder-sets': {
        sets: [{ id: 'movies', name: 'Movies', folders: ['/tank/movies'] }],
        presets: [{ name: 'Movies', match: 'MOVIE' }],
      },
      '/api/catalogs': [
        { id: 'local', name: 'Local', url: '', apps: 2, enabled: true },
      ],
      '/catalog/catalog.json': {
        apps: [
          {
            id: 'radarr',
            name: 'Radarr',
            image: 'example/radarr',
            version: '7.0.3',
            variants: [
              { id: 'latest', version: '7.0.3', image: 'example/radarr:latest' },
              { id: 'nightly', version: '7.1.0', image: 'example/radarr:nightly' },
            ],
            icon: '/catalog/local/icons/radarr.svg',
            manifest_url: '/catalog/local/manifests/radarr.yaml',
            sources: [
              {
                catalog: 'local',
                icon: '/catalog/local/icons/radarr.svg',
                manifest_url: '/catalog/local/manifests/radarr.yaml',
              },
            ],
          },
          {
            id: 'vaultwarden',
            name: 'Vaultwarden',
            image: 'example/vaultwarden',
            version: '1.37.2',
            icon: '/catalog/local/icons/vaultwarden.svg',
            manifest_url: '/catalog/local/manifests/vaultwarden.yaml',
          },
        ],
      },
      '/api/stacks': [
        {
          name: 'radarr',
          displayName: 'Radarr',
          state: {
            display_name: 'Radarr',
            app_version: '7.0.2',
            desired_state: 'running',
            installed_at: '2026-09-14T00:00:00Z',
            origin: { type: 'catalog', app_id: 'radarr', catalog: 'local' },
          },
          status: { state: 'running', containers: [{ name: 'radarr_1', service: 'radarr', state: 'running' }] },
          services: [{ name: 'radarr', state: 'running' }],
        },
      ],
      '/api/stacks/radarr': {
        name: 'radarr',
        displayName: 'Radarr',
        compose: 'name: radarr\nservices:\n  radarr:\n    image: example/radarr:latest\n    volumes:\n      - /containers/radarr/config:/config\n',
        env: 'WEB_PORT=7878\n',
        state: {
          display_name: 'Radarr',
          app_version: '7.0.2',
          desired_state: 'running',
          installed_at: '2026-09-14T00:00:00Z',
          origin: { type: 'catalog', app_id: 'radarr', catalog: 'local' },
        },
        status: { state: 'running', containers: [{ name: 'radarr_1', service: 'radarr', state: 'running' }] },
        services: [{ name: 'radarr', state: 'running' }],
      },
      '/api/stacks/radarr/restore-points': {
        dataset: 'zroot/containers/radarr',
        hasZfs: true,
        currentVersion: '7.0.2',
        policy: 'updates',
        snapshots: [],
        keptCopies: [],
      },
      '/api/stacks/radarr/update-check': {
        state: 'available',
        fromVersion: '7.0.2',
        toVersion: '7.0.3',
        services: [{ service: 'radarr', state: 'available', fromVersion: '7.0.2', toVersion: '7.0.3' }],
      },
      '/api/updates': {
        stacks: {
          radarr: { state: 'available', fromVersion: '7.0.2', toVersion: '7.0.3' },
        },
        checkedAt: '2026-09-21T00:00:00Z',
        refreshing: false,
      },
      '/api/maintenance/leftovers': {
        folders: [
          {
            name: 'vaultwarden',
            appId: 'vaultwarden',
            path: '/containers/vaultwarden',
            version: '1.37.1',
            restorePoints: 1,
          },
        ],
      },
      '/api/adopt': [
        {
          id: 'c1',
          name: 'prowlarr',
          image: 'example/prowlarr:latest',
          state: 'running',
          engine: 'podman',
          service: 'prowlarr',
          compose: 'name: prowlarr\nservices:\n  prowlarr:\n    image: example/prowlarr:latest\n    ports:\n      - "9696:9696"\n',
        },
        {
          id: 'syncthing',
          name: 'syncthing',
          image: 'example/syncthing:latest',
          state: 'running',
          engine: 'appjail',
          service: 'syncthing',
          compose: 'name: syncthing\nservices:\n  syncthing:\n    image: example/syncthing:latest\n    ports:\n      - "8384:8384"\n',
        },
      ],
      '/api/adopt/names': ['prowlarr', 'syncthing'],
      '/api/names': { ready: true, domain: 'home.arpa', names: {} },
      '/api/networks': [{ name: 'lan', driver: 'epair', subnet: '192.168.1.0/24', engines: ['podman', 'appjail'] }],
      '/api/history': [],
    },
    manifests: {
      vaultwarden: 'name: vaultwarden\nservices:\n  vaultwarden:\n    image: example/vaultwarden:latest\n',
    },
  };
}

describe('DemoSandbox', () => {
  it('rewrites local catalog paths, shifts relative timestamps, and builds variant trains', async () => {
    const nowMs = Date.parse('2026-12-08T00:00:00Z');
    const sb = new DemoSandbox(sampleFixtures(), { baseUrl: './', nowMs });

    const catRes = await sb.handle('GET', new URL('http://localhost/catalog/catalog.json'), '', fetch);
    expect(catRes.status).toBe(200);
    expect(catRes.json.apps[0].icon).toBe('./catalog/local/icons/radarr.svg');
    expect(catRes.json.apps[0].manifest_url).toBe('./catalog/local/manifests/radarr.yaml');

    const detail = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr'), '', fetch);
    // Installed 7 days before generatedAt -> shifted to 7 days before nowMs (2026-12-01)
    expect(detail.json.state.installed_at).toBe('2026-12-01T00:00:00.000Z');

    const vers = await sb.handle('GET', new URL('http://localhost/api/registry/versions?image=example/radarr'), '', fetch);
    expect(Object.keys(vers.json)).toEqual(['latest', 'nightly']);
    expect(vers.json.nightly[0].version).toBe('7.1.0');
  });

  it('deduplicates concurrent remote catalog hydrations and rebases seeded stack versions', async () => {
    const fx = sampleFixtures();
    fx.get['/api/catalogs'] = [
      { id: 'remote', name: 'Remote', url: 'https://catalog.example.test/v1', apps: 0, enabled: true },
    ];
    fx.get['/api/apps/radarr/plan'] = { name: 'radarr', engine: 'podman', manifest: 'stale' };

    let fetchCount = 0;
    const fakeFetch = (async () => {
      fetchCount++;
      await new Promise((r) => setTimeout(r, 25));
      return new Response(
        JSON.stringify({
          icon: 'icon.svg',
          apps: [
            {
              id: 'radarr',
              name: 'Radarr',
              image: 'example/radarr',
              version: '8.2.5',
              icon: 'icons/radarr.svg',
              manifest_url: 'manifests/radarr.yaml',
            },
          ],
        }),
        { status: 200 },
      );
    }) as unknown as typeof fetch;

    const sb = new DemoSandbox(fx);
    const [r1, r2] = await Promise.all([
      sb.handle('GET', new URL('http://localhost/catalog/catalog.json'), '', fakeFetch),
      sb.handle('GET', new URL('http://localhost/catalog/catalog.json'), '', fakeFetch),
    ]);
    expect(fetchCount).toBe(1);
    expect(r1.json.apps[0].catalog_icon).toBe('https://catalog.example.test/v1/icon.svg');
    expect(r2.json.apps[0].version).toBe('8.2.5');

    // Live catalog apps bypass stale precomputed plans so InstallWizard loads live manifestUrl
    const planRes = await sb.handle('GET', new URL('http://localhost/api/apps/radarr/plan'), '', fakeFetch);
    expect(planRes.status).toBe(404);

    // Radarr update-check and fleet updates rebased onto live version 8.2.5 (from 8.2.4)
    const upd = await sb.handle('GET', new URL('http://localhost/api/updates'), '', fakeFetch);
    expect(upd.json.stacks.radarr.toVersion).toBe('8.2.5');
    expect(upd.json.stacks.radarr.fromVersion).toBe('8.2.4');
  });

  it('streams stack updates, clears nested updates.stacks, supports POST /api/updates, and versions sessionStorage', async () => {
    const storage = makeMemoryStorage();
    const sb = new DemoSandbox(sampleFixtures(), { storage });

    const res = await sb.handle('POST', new URL('http://localhost/api/stacks/radarr/update'), '{}', fetch);
    expect(res.status).toBe(200);
    const log = await readStreamText(res.stream);
    expect(log).toContain('saving ZFS restore point');

    const upd = await sb.handle('GET', new URL('http://localhost/api/updates'), '', fetch);
    expect(upd.json.stacks.radarr.state).toBe('current');

    const sbReloaded = new DemoSandbox(sampleFixtures(), { storage });
    const detail = await sbReloaded.handle('GET', new URL('http://localhost/api/stacks/radarr'), '', fetch);
    expect(detail.json.state.app_version).toBe('7.0.3');

    clearDemoStorage(storage);
    const sbReset = new DemoSandbox(sampleFixtures(), { storage });
    const resetDetail = await sbReset.handle('GET', new URL('http://localhost/api/stacks/radarr'), '', fetch);
    expect(resetDetail.json.state.app_version).toBe('7.0.2');

    const fleetPost = await sbReset.handle('POST', new URL('http://localhost/api/updates'), '{}', fetch);
    expect(fleetPost.status).toBe(200);
    expect(fleetPost.json.updating).toEqual(['radarr']);
  });

  it('resolves zfs_dataset & choices on install, preserves kept snapshots, and populates displayName + volumes', async () => {
    const sb = new DemoSandbox(sampleFixtures());
    const manifest = `name: vaultwarden
services:
  vaultwarden:
    image: example/vaultwarden:latest
    volumes:
      - "\${CONFIG_DATA}:/config"
x-fjord:
  info:
    web_port: "80"
  choices:
    - id: database
      default: postgres
      options:
        - id: postgres
          defaults:
            DB_DIR: '{{base}}/{{stack}}/postgres'
          services: |
            postgres:
              image: example/postgres:17
              volumes:
                - "\${DB_DIR}:/var/lib/postgresql/data"
  variables:
    - name: CONFIG_DATA
      type: zfs_dataset
      default: config
`;
    const installRes = await sb.handle(
      'POST',
      new URL('http://localhost/api/apps/install'),
      JSON.stringify({
        name: 'vaultwarden',
        app_id: 'vaultwarden',
        manifest,
        choices: { database: 'postgres' },
        values: {},
        givenName: 'vault',
      }),
      fetch,
    );
    expect(installRes.status).toBe(200);
    await readStreamText(installRes.stream);

    const detail = await sb.handle('GET', new URL('http://localhost/api/stacks/vaultwarden'), '', fetch);
    expect(detail.json.displayName).toBe('Vaultwarden');
    expect(detail.json.services).toHaveLength(2);
    expect(detail.json.services[0].volumes[0]).toMatchObject({
      source: '/containers/vaultwarden/config',
      dest: '/config',
      kind: 'bind',
    });
    expect(detail.json.services[1].volumes[0].source).toBe('/containers/vaultwarden/postgres');

    // Kept data snapshot preserved!
    const rp = await sb.handle('GET', new URL('http://localhost/api/stacks/vaultwarden/restore-points'), '', fetch);
    expect(rp.json.snapshots).toHaveLength(1);
  });

  it('handles adopt JSON contract (B2), catalog CRUD (B3), compose mounts/pass-env, rename, snapshots, and leftovers', async () => {
    const sb = new DemoSandbox(sampleFixtures());

    // B2: Adopt second candidate (syncthing on appjail) returning JSON { id, started }
    const adoptRes = await sb.handle(
      'POST',
      new URL('http://localhost/api/adopt'),
      JSON.stringify({ container: 'syncthing', engine: 'appjail', replace: true }),
      fetch,
    );
    expect(adoptRes.status).toBe(200);
    expect(adoptRes.json).toEqual({ id: 'syncthing', started: true });
    const adoptedStack = await sb.handle('GET', new URL('http://localhost/api/stacks/syncthing'), '', fetch);
    expect(adoptedStack.json.services[0].ports[0].hostPort).toBe(8384);

    // B3: POST /api/catalogs appends to array without corrupting store
    const addCat = await sb.handle(
      'POST',
      new URL('http://localhost/api/catalogs'),
      JSON.stringify({ name: 'Custom', url: 'http://localhost/custom' }),
      fetch,
    );
    expect(addCat.status).toBe(200);
    const cats = await sb.handle('GET', new URL('http://localhost/api/catalogs'), '', fetch);
    expect(Array.isArray(cats.json)).toBe(true);
    expect(cats.json).toHaveLength(2);

    // Compose mounts & pass-env transforms
    const mountAdd = await sb.handle(
      'POST',
      new URL('http://localhost/api/compose/mounts'),
      JSON.stringify({
        op: 'add',
        compose: 'name: radarr\nservices:\n  radarr:\n    image: example/radarr:latest\n',
        env: '',
        service: 'radarr',
        kind: 'bind',
        source: '/tank/movies',
        dest: '/movies',
        readOnly: true,
      }),
      fetch,
    );
    expect(mountAdd.status).toBe(200);
    expect(mountAdd.json.compose).toContain('/tank/movies:/movies:ro');
    expect(mountAdd.json.services[0].volumes[0]).toMatchObject({ source: '/tank/movies', dest: '/movies', readOnly: true });

    const passEnv = await sb.handle(
      'POST',
      new URL('http://localhost/api/compose/pass-env'),
      JSON.stringify({
        compose: mountAdd.json.compose,
        env: 'FOO=bar\n',
        service: 'radarr',
        names: ['FOO'],
      }),
      fetch,
    );
    expect(passEnv.json.compose).toContain('FOO=${FOO}');

    // Rename with newName, snapshot PATCH forever & DELETE ?snapshot=, folder-sets keeping presets, leftover removal
    await sb.handle('POST', new URL('http://localhost/api/stacks/radarr/rename'), JSON.stringify({ newName: 'Radarr 4K' }), fetch);
    const renamed = await sb.handle('GET', new URL('http://localhost/api/stacks'), '', fetch);
    expect(renamed.json.find((s: any) => s.name === 'radarr').displayName).toBe('Radarr 4K');

    const snap = await sb.handle('POST', new URL('http://localhost/api/stacks/radarr/snapshots'), JSON.stringify({ note: 'test' }), fetch);
    await sb.handle(
      'PATCH',
      new URL('http://localhost/api/stacks/radarr/snapshots'),
      JSON.stringify({ snapshot: snap.json.name, forever: false }),
      fetch,
    );
    const rpAfterPatch = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr/restore-points'), '', fetch);
    expect(rpAfterPatch.json.snapshots[0].keepForever).toBe(false);

    await sb.handle(
      'DELETE',
      new URL(`http://localhost/api/stacks/radarr/snapshots?snapshot=${encodeURIComponent(snap.json.name)}`),
      '',
      fetch,
    );
    const rpAfterDel = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr/restore-points'), '', fetch);
    expect(rpAfterDel.json.snapshots).toHaveLength(0);

    await sb.handle(
      'PUT',
      new URL('http://localhost/api/folder-sets'),
      JSON.stringify({ sets: [{ name: 'Anime', folders: ['/tank/anime'] }] }),
      fetch,
    );
    const fsGet = await sb.handle('GET', new URL('http://localhost/api/folder-sets'), '', fetch);
    expect(fsGet.json.presets).toHaveLength(1);
    expect(fsGet.json.sets[0].name).toBe('Anime');

    const delLeftover = await sb.handle(
      'POST',
      new URL('http://localhost/api/maintenance/leftovers'),
      JSON.stringify({ path: '/containers/vaultwarden' }),
      fetch,
    );
    expect(delLeftover.status).toBe(204);
    const leftovers = await sb.handle('GET', new URL('http://localhost/api/maintenance/leftovers'), '', fetch);
    expect(leftovers.json.folders).toHaveLength(0);

    // Stacks without x-fjord.login return 204 No Content so no sign-in banner is shown
    const radarrLogin = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr/login'), '', fetch);
    expect(radarrLogin.status).toBe(204);

    // Installing an app with x-fjord.login auto-generates secret password and serves 200 login view
    const qbitInstall = await sb.handle(
      'POST',
      new URL('http://localhost/api/apps/install'),
      JSON.stringify({
        app_id: 'qbittorrent',
        name: 'qbittorrent',
        manifest: [
          'services:',
          '  qbittorrent:',
          '    image: example/qbittorrent:latest',
          'x-fjord:',
          '  info:',
          '    id: qbittorrent',
          '    web_port: "8080"',
          '  variables:',
          '    - name: WEBUI_PASSWORD',
          '      type: secret',
          '  login:',
          '    user: admin',
          '    password: "${WEBUI_PASSWORD}"',
        ].join('\n'),
      }),
      fetch,
    );
    await readStreamText(qbitInstall.stream);
    const qbitLogin = await sb.handle('GET', new URL('http://localhost/api/stacks/qbittorrent/login'), '', fetch);
    expect(qbitLogin.status).toBe(200);
    expect(qbitLogin.json.user).toBe('admin');
    expect(qbitLogin.json.password).toBe('demo-qbittorrent-pass9');
    expect(qbitLogin.json.default).toBeUndefined();
    expect(qbitLogin.json.dismissed).toBeUndefined();

    const hidden = await sb.handle(
      'POST',
      new URL('http://localhost/api/stacks/qbittorrent/login'),
      JSON.stringify({ dismissed: true }),
      fetch,
    );
    expect(hidden.status).toBe(200);
    expect(hidden.json.dismissed).toBe(true);
    const restored = await sb.handle(
      'POST',
      new URL('http://localhost/api/stacks/qbittorrent/login'),
      JSON.stringify({ dismissed: false }),
      fetch,
    );
    expect(restored.status).toBe(200);
    expect(restored.json.dismissed).toBeUndefined();
  });

  it('persists dismissing a stack GPU setup hint', async () => {
    const fx = sampleFixtures();
    fx.get['/api/stacks/radarr'].gpu = {
      mode: 'optional',
      available: true,
      hardware: true,
      enabled: true,
      hint: 'Enable VA-API (/dev/dri/renderD128).',
      hintPending: true,
      devices: ['/dev/dri/renderD128'],
    };
    const sb = new DemoSandbox(fx, { storage: makeMemoryStorage() });
    const before = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr'), '', fetch);
    expect(before.json.gpu.hintPending).toBe(true);

    const dismiss = await sb.handle(
      'POST',
      new URL('http://localhost/api/stacks/radarr/hints/dismiss'),
      JSON.stringify({ id: 'gpu' }),
      fetch,
    );
    expect(dismiss.status).toBe(204);
    const afterDismiss = await sb.handle('GET', new URL('http://localhost/api/stacks/radarr'), '', fetch);
    expect(afterDismiss.json.gpu.hintPending).toBe(false);
  });
});

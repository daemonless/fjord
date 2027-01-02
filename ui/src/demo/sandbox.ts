import * as yaml from 'js-yaml';

export interface DemoFixturesBundle {
  version?: string;
  generatedAt?: string;
  get: Record<string, any>;
  manifests: Record<string, string>;
}

export interface ActionOutputRecord {
  action: string;
  started: string;
  done: boolean;
  text: string;
}

interface PersistedState {
  get: Record<string, any>;
  manifests: Record<string, string>;
  outputs: Record<string, ActionOutputRecord>;
  extraDirs: string[];
  versionsRebased?: boolean;
}

export interface SandboxResult {
  status: number;
  headers?: Record<string, string>;
  json?: any;
  text?: string;
  stream?: ReadableStream<Uint8Array>;
}

export const STORAGE_KEY_PREFIX = 'fjord.demo.v2';

export function clearDemoStorage(storage?: Storage | null): void {
  if (!storage) return;
  try {
    const keys: string[] = [];
    for (let i = 0; i < storage.length; i++) {
      const k = storage.key(i);
      if (k && k.startsWith('fjord.demo.')) keys.push(k);
    }
    for (const k of keys) storage.removeItem(k);
  } catch {}
}

function clone<T>(v: T): T {
  return JSON.parse(JSON.stringify(v));
}

function slugify(input: string): string {
  const s = input
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, '-')
    .replace(/^-+|-+$/g, '');
  return s || 'app';
}

const ISO_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z$/;

function shiftTimestamps<T>(val: T, deltaMs: number): T {
  if (!deltaMs) return val;
  if (typeof val === 'string') {
    if (ISO_RE.test(val)) {
      const t = Date.parse(val);
      if (!Number.isNaN(t) && t > 946684800000) {
        return new Date(t + deltaMs).toISOString() as unknown as T;
      }
    }
    return val;
  }
  if (Array.isArray(val)) {
    return val.map((item) => shiftTimestamps(item, deltaMs)) as unknown as T;
  }
  if (val && typeof val === 'object') {
    const out: Record<string, any> = {};
    for (const [k, v] of Object.entries(val)) {
      out[k] = shiftTimestamps(v, deltaMs);
    }
    return out as T;
  }
  return val;
}

function parseEnvMap(envText?: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const raw of String(envText || '').split('\n')) {
    const line = raw.trim();
    if (!line || line.startsWith('#')) continue;
    const eq = line.indexOf('=');
    if (eq > 0) {
      out[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
    }
  }
  return out;
}

function expandEnv(str: string, env: Record<string, string>): string {
  return str.replace(/\$\{([A-Za-z0-9_]+)(?::-([^}]*))?\}/g, (_m, key, def) => {
    const v = env[key];
    return v !== undefined && v !== '' ? v : (def ?? '');
  });
}

function stepBackVersion(ver: string): string {
  const m = /^(.*?\.)(\d+)([_-].*)?$/.exec(ver);
  if (!m) return ver + '-prev';
  const n = parseInt(m[2], 10);
  if (n > 0) return `${m[1]}${n - 1}${m[3] || ''}`;
  return ver + '-prev';
}

export function buildServiceViews(
  composeText: string,
  envText: string,
  directorText = '',
  stackName = 'app',
  status?: any,
): any[] {
  const env = parseEnvMap(envText);
  const ctrs: any[] = Array.isArray(status?.containers) ? status.containers : [];

  if (directorText.trim()) {
    let dDoc: any = {};
    try {
      const cleaned = directorText.replace(/!ENV\s+/g, '');
      dDoc = yaml.load(cleaned) || {};
    } catch {}
    const volDefs: Record<string, any> = dDoc?.volumes || {};
    const svcs: Record<string, any> = dDoc?.services || {};
    return Object.entries(svcs).map(([svcName, rawSvc]: [string, any]) => {
      const ctr = ctrs.find((c) => c.service === svcName || c.name === rawSvc?.name) || ctrs[0];
      const volumes: any[] = [];
      for (const vEntry of rawSvc?.volumes || []) {
        if (typeof vEntry === 'object' && vEntry) {
          for (const [volKey, dest] of Object.entries(vEntry)) {
            const rawDev = String(volDefs[volKey]?.device || volKey);
            volumes.push({
              source: expandEnv(rawDev, env),
              dest: String(dest),
              kind: 'bind',
            });
          }
        }
      }
      const live: Record<string, string> = ctr?.addresses ? { ...ctr.addresses } : {};
      const nets = Object.entries(live).map(([network, ip]) => ({ network, service: svcName, ip }));
      return {
        name: svcName,
        container: ctr?.name || rawSvc?.name || `${stackName}_${svcName}`,
        image: String(rawSvc?.image || ''),
        state: ctr?.state || status?.state || 'stopped',
        address: Object.values(live)[0] || '',
        networks: nets.length ? nets : undefined,
        live: Object.keys(live).length ? live : undefined,
        volumes: volumes.length ? volumes : undefined,
      };
    });
  }

  let doc: any = {};
  try {
    doc = yaml.load(composeText) || {};
  } catch {}
  const topVols = new Set(Object.keys(doc?.volumes || {}));
  const svcs: Record<string, any> = doc?.services || {};

  return Object.entries(svcs).map(([svcName, rawSvc]: [string, any]) => {
    const s = rawSvc || {};
    const ctr = ctrs.find((c) => c.service === svcName) || (Object.keys(svcs).length === 1 ? ctrs[0] : null);
    const volumes: any[] = [];
    for (const v of s.volumes || []) {
      if (typeof v === 'string') {
        const expanded = expandEnv(v, env);
        const parts = expanded.split(':');
        if (parts.length >= 2) {
          const src = parts[0];
          const dst = parts[1];
          const opts = parts[2] ? parts[2].split(',').filter(Boolean) : [];
          const isBind = src.startsWith('/') || src.startsWith('.');
          volumes.push({
            source: src,
            dest: dst,
            name: !isBind && topVols.has(src) ? src : undefined,
            kind: isBind ? 'bind' : 'volume',
            readOnly: opts.includes('ro') || undefined,
            options: opts.length ? opts : undefined,
          });
        }
      } else if (v && typeof v === 'object' && v.target) {
        const src = expandEnv(String(v.source || ''), env);
        const isBind = v.type === 'bind' || src.startsWith('/');
        const opts = v.read_only ? ['ro'] : [];
        volumes.push({
          source: src,
          dest: String(v.target),
          name: !isBind ? src : undefined,
          kind: isBind ? 'bind' : 'volume',
          readOnly: v.read_only ? true : undefined,
          options: opts.length ? opts : undefined,
        });
      }
    }

    const networks: any[] = [];
    if (Array.isArray(s.networks)) {
      s.networks.forEach((n: string, i: number) => networks.push({ network: n, service: svcName, iface: `eth${i}` }));
    } else if (s.networks && typeof s.networks === 'object') {
      Object.entries(s.networks).forEach(([netName, cfg]: [string, any], i: number) => {
        networks.push({
          network: netName,
          service: svcName,
          ip: cfg?.ipv4_address ? expandEnv(String(cfg.ipv4_address), env) : undefined,
          mac: cfg?.mac_address ? String(cfg.mac_address) : undefined,
          iface: `eth${i}`,
        });
      });
    }

    const ports: any[] = [];
    for (const p of s.ports || []) {
      const ps = expandEnv(String(p), env);
      const m = /^(?:[\d.]+:)?(\d+):(\d+)(?:\/(tcp|udp))?$/.exec(ps);
      if (m) {
        ports.push({
          hostPort: parseInt(m[1], 10),
          containerPort: parseInt(m[2], 10),
          protocol: m[3] || 'tcp',
        });
      }
    }

    const live: Record<string, string> = ctr?.addresses ? { ...ctr.addresses } : {};
    const hostNet = s.network_mode === 'host';
    const noNet = s.network_mode === 'none';

    return {
      name: svcName,
      container: ctr?.name || s.container_name || `${stackName}_${svcName}_1`,
      image: s.image ? expandEnv(String(s.image), env) : '',
      state: ctr?.state || status?.state || 'stopped',
      address: Object.values(live)[0] || '',
      hostNetwork: hostNet || undefined,
      noNetwork: noNet || undefined,
      networks: networks.length ? networks : undefined,
      live: Object.keys(live).length ? live : undefined,
      volumes: volumes.length ? volumes : undefined,
      ports: (ctr?.ports?.length ? ctr.ports : ports).length ? (ctr?.ports?.length ? ctr.ports : ports) : undefined,
    };
  });
}

export class DemoSandbox {
  private baseline: DemoFixturesBundle;
  private state: PersistedState;
  private storage: Storage | null;
  private storageKey: string;
  private emitEvent: (ev: any) => void;
  private onUnhandledMutation?: (method: string, path: string) => void;
  private catalogPromise: Promise<void> | null = null;
  private remoteCatalogApps = new Set<string>();
  private baseUrl: string;

  constructor(
    fixtures: DemoFixturesBundle,
    opts: {
      storage?: Storage | null;
      emitEvent?: (ev: any) => void;
      onUnhandledMutation?: (method: string, path: string) => void;
      baseUrl?: string;
      nowMs?: number;
    } = {},
  ) {
    this.baseline = clone(fixtures);
    this.storage = opts.storage ?? null;
    this.storageKey = `${STORAGE_KEY_PREFIX}.${fixtures.version || 'dev'}`;
    this.emitEvent = opts.emitEvent ?? (() => {});
    this.onUnhandledMutation = opts.onUnhandledMutation;
    this.baseUrl = opts.baseUrl ?? './';
    this.state = this.loadInitial(opts.nowMs ?? Date.now());
  }

  private computeDeltaMs(nowMs: number): number {
    if (!this.baseline.generatedAt) return 0;
    const gen = Date.parse(this.baseline.generatedAt);
    return Number.isNaN(gen) ? 0 : Math.max(0, nowMs - gen);
  }

  private loadInitial(nowMs: number): PersistedState {
    try {
      const raw = this.storage?.getItem(this.storageKey);
      if (raw) {
        const parsed = JSON.parse(raw);
        if (parsed && typeof parsed === 'object' && parsed.get) {
          return {
            get: parsed.get,
            manifests: { ...clone(this.baseline.manifests), ...(parsed.manifests || {}) },
            outputs: parsed.outputs || {},
            extraDirs: Array.isArray(parsed.extraDirs) ? parsed.extraDirs : [],
            versionsRebased: !!parsed.versionsRebased,
          };
        }
      }
    } catch {}
    const delta = this.computeDeltaMs(nowMs);
    const fresh: PersistedState = {
      get: shiftTimestamps(clone(this.baseline.get), delta),
      manifests: clone(this.baseline.manifests),
      outputs: {},
      extraDirs: [],
      versionsRebased: false,
    };
    this.rewriteLocalCatalogPaths(fresh.get['/catalog/catalog.json']);
    return fresh;
  }

  save(): void {
    try {
      this.storage?.setItem(this.storageKey, JSON.stringify(this.state));
    } catch {}
  }

  reset(nowMs = Date.now()): void {
    clearDemoStorage(this.storage);
    const delta = this.computeDeltaMs(nowMs);
    this.state = {
      get: shiftTimestamps(clone(this.baseline.get), delta),
      manifests: clone(this.baseline.manifests),
      outputs: {},
      extraDirs: [],
      versionsRebased: false,
    };
    this.rewriteLocalCatalogPaths(this.state.get['/catalog/catalog.json']);
    this.catalogPromise = null;
    this.remoteCatalogApps.clear();
  }

  private defaultAppDataRoot(): string {
    const locs = this.state.get['/api/settings/storage']?.appData;
    return Array.isArray(locs) && locs[0] ? String(locs[0]) : '/containers';
  }

  private defaultDatasetRoot(): string {
    return String(this.state.get['/api/settings/storage/datasets']?.suggestedDataset || 'zroot/containers');
  }

  getSampleHostsInfo(): { domain: string; lanPrefix: string } {
    const domain = String(this.state.get['/api/names']?.domain || 'home.arpa');
    const nets: any[] = Array.isArray(this.state.get['/api/networks']) ? this.state.get['/api/networks'] : [];
    const lan = nets.find((n) => n.name === 'lan' && typeof n.subnet === 'string');
    const prefix = lan ? String(lan.subnet).split('.').slice(0, 3).join('.') + '.' : '192.168.1.';
    return { domain, lanPrefix: prefix };
  }

  getCompanionDemoApp(u: URL): { app: 'reverse-proxy' | 'pkg-cache'; subpath: string } | null {
    const namesDoc = this.state.get['/api/names'] || {};
    const domain = String(namesDoc.domain || 'home.arpa');
    const trustName = String(namesDoc.trustName || `proxy.${domain}`);
    const host = u.hostname.toLowerCase();
    const port = u.port;
    const directHost = String(this.getAbout().directHost || '192.168.1.10');

    const matchesStack = (appId: 'reverse-proxy' | 'pkg-cache', defaultPort: string): boolean => {
      if (appId === 'reverse-proxy' && host === trustName.toLowerCase()) return true;
      for (const st of this.getStacks()) {
        const stAppId = st?.state?.origin?.app_id || st?.name;
        if (stAppId !== appId) continue;
        const nEntry = namesDoc.names?.[st.name];
        if (nEntry?.url) {
          try {
            if (new URL(String(nEntry.url)).hostname.toLowerCase() === host) return true;
          } catch {}
        }
        if (st.linkHost && String(st.linkHost).toLowerCase() === host) return true;
        if (st.networkIp && String(st.networkIp).toLowerCase() === host) return true;
        for (const c of st.status?.containers || []) {
          for (const ip of Object.values(c.addresses || {})) {
            if (String(ip).toLowerCase() === host) return true;
          }
        }
        if (host === directHost && port === defaultPort) return true;
      }
      return false;
    };

    if (matchesStack('reverse-proxy', '8443')) {
      return { app: 'reverse-proxy', subpath: u.pathname || '/' };
    }
    if (matchesStack('pkg-cache', '80')) {
      return { app: 'pkg-cache', subpath: u.pathname || '/' };
    }
    return null;
  }

  private getCatalogSourcesList(): any[] {
    const catMeta = this.state.get['/api/catalogs'];
    if (Array.isArray(catMeta)) return catMeta;
    if (Array.isArray(catMeta?.sources)) return catMeta.sources;
    return [];
  }

  private setCatalogSourcesList(list: any[]): void {
    this.state.get['/api/catalogs'] = list;
    const about = this.state.get['/api/about'];
    if (about && typeof about === 'object') {
      about.catalogs = list.filter((s) => s.id !== 'local').length;
    }
  }

  private rewriteLocalCatalogPaths(doc: any): void {
    if (!doc || !Array.isArray(doc.apps)) return;
    const prefix = `${this.baseUrl.replace(/\/?$/, '/')}catalog/`;
    const fix = (u: unknown) =>
      typeof u === 'string' && u.startsWith('/catalog/') ? prefix + u.slice('/catalog/'.length) : u;
    for (const a of doc.apps) {
      a.icon = fix(a.icon);
      a.catalog_icon = fix(a.catalog_icon);
      a.manifest_url = fix(a.manifest_url);
      if (Array.isArray(a.sources)) {
        for (const s of a.sources) {
          s.icon = fix(s.icon);
          s.catalog_icon = fix(s.catalog_icon);
          s.manifest_url = fix(s.manifest_url);
        }
      }
    }
  }

  async hydrateRemoteCatalogs(realFetch: typeof fetch, force = false): Promise<void> {
    if (force) {
      this.catalogPromise = null;
    }
    if (!this.catalogPromise) {
      this.catalogPromise = this.doHydrateRemoteCatalogs(realFetch, force);
    }
    return this.catalogPromise;
  }

  private async doHydrateRemoteCatalogs(realFetch: typeof fetch, force: boolean): Promise<void> {
    const sources = this.getCatalogSourcesList();
    const activeSources = sources.filter(
      (s) => s && s.enabled !== false && !s.disabled && typeof s.url === 'string' && s.url.startsWith('https://'),
    );
    if (!activeSources.length) {
      if (sources.length && sources.every((s) => s.enabled === false || s.disabled)) {
        this.state.get['/catalog/catalog.json'] = { apps: [] };
      }
      return;
    }

    const grouped = new Map<string, any>();
    let anyLoaded = false;

    for (const src of activeSources) {
      const root = String(src.url).replace(/\/+$/, '');
      try {
        const ctrl = new AbortController();
        const timer = setTimeout(() => ctrl.abort(), 4000);
        const res = await realFetch(`${root}/catalog.json`, {
          cache: force ? 'no-store' : 'no-cache',
          signal: ctrl.signal,
        });
        clearTimeout(timer);
        if (!res.ok) continue;
        const doc = await res.json();
        anyLoaded = true;
        const rawApps: any[] = Array.isArray(doc?.apps) ? doc.apps : [];
        src.apps = rawApps.length;
        src.fetchedAt = new Date().toISOString();
        const catIcon =
          typeof doc?.icon === 'string' && doc.icon
            ? doc.icon.startsWith('http')
              ? doc.icon
              : `${root}/${doc.icon.replace(/^\/+/, '')}`
            : src.icon || '';
        if (catIcon) src.icon = catIcon;

        for (const raw of rawApps) {
          if (!raw?.id) continue;
          const a = clone(raw);
          const rawIcon =
            typeof a.icon === 'string' && a.icon
              ? a.icon.startsWith('http')
                ? a.icon
                : `${root}/${a.icon.replace(/^\/+/, '')}`
              : '';
          const icon = rawIcon.replace(/^(https:\/\/api\.iconify\.design\/[a-z0-9-]+):([a-z0-9-]+\.svg)/i, '$1/$2');
          const manifestUrl =
            typeof a.manifest_url === 'string' && a.manifest_url
              ? a.manifest_url.startsWith('http')
                ? a.manifest_url
                : `${root}/${a.manifest_url.replace(/^\/+/, '')}`
              : `${root}/manifests/${a.id}.yaml`;
          const srcEntry = {
            catalog: src.id,
            catalog_name: src.name || src.id,
            catalog_icon: catIcon,
            manifest_url: manifestUrl,
            icon,
            image: a.image,
            version: a.version,
            variants: a.variants,
            parts: a.parts,
            description: a.description,
            upstream_url: a.upstream_url,
            web_url: a.web_url,
          };
          const existing = grouped.get(a.id);
          if (existing) {
            existing.sources.push(srcEntry);
          } else {
            a.catalog = src.id;
            a.catalog_name = src.name || src.id;
            a.catalog_icon = catIcon;
            a.icon = icon;
            a.manifest_url = manifestUrl;
            a.sources = [srcEntry];
            grouped.set(a.id, a);
          }
        }
      } catch {
        // Offline or blocked: keep embedded seed catalog.
      }
    }

    if (anyLoaded) {
      this.remoteCatalogApps = new Set(grouped.keys());
      const merged = Array.from(grouped.values()).sort((a, b) => {
        const na = String(a.name || a.id).toLowerCase();
        const nb = String(b.name || b.id).toLowerCase();
        if (na !== nb) return na < nb ? -1 : 1;
        return String(a.id) < String(b.id) ? -1 : 1;
      });
      this.state.get['/catalog/catalog.json'] = { apps: merged };
      if (!this.state.versionsRebased) {
        this.rebaseSeededVersions(grouped);
        this.state.versionsRebased = true;
      }
    }
  }

  private rebaseSeededVersions(liveById: Map<string, any>): void {
    const updDoc = this.state.get['/api/updates'];
    const updResults = updDoc?.stacks || updDoc?.results || updDoc || {};

    for (const summary of this.getStacks()) {
      const name = summary.name;
      const detail = this.getStack(name);
      const appId = detail?.state?.origin?.app_id || summary?.state?.origin?.app_id;
      const live = appId ? liveById.get(appId) : null;
      if (!live?.version || !detail?.state) continue;

      const liveVer = String(live.version);
      const updCheck = this.state.get[`/api/stacks/${name}/update-check`];
      if (updCheck?.state === 'available') {
        const fromVer = stepBackVersion(liveVer);
        detail.state.app_version = fromVer;
        updCheck.fromVersion = fromVer;
        updCheck.toVersion = liveVer;
        if (Array.isArray(updCheck.services)) {
          for (const s of updCheck.services) {
            if (s.state === 'available') {
              s.fromVersion = fromVer;
              s.toVersion = liveVer;
            }
          }
        }
        if (updResults[name]) {
          updResults[name].fromVersion = fromVer;
          updResults[name].toVersion = liveVer;
          if (Array.isArray(updResults[name].services)) {
            for (const s of updResults[name].services) {
              s.fromVersion = fromVer;
              s.toVersion = liveVer;
            }
          }
        }
        const chg = this.state.get[`/api/stacks/${name}/changes`];
        if (chg) {
          chg.versionFrom = fromVer;
          chg.versionTo = liveVer;
          if (Array.isArray(chg.changed) && chg.changed[0]) {
            chg.changed[0].from = fromVer;
            chg.changed[0].to = liveVer;
          }
        }
        const rp = this.state.get[`/api/stacks/${name}/restore-points`];
        if (rp) rp.currentVersion = fromVer;
      } else {
        detail.state.app_version = liveVer;
        const rp = this.state.get[`/api/stacks/${name}/restore-points`];
        if (rp) rp.currentVersion = liveVer;
      }
      this.syncStackSummary(detail);
    }
  }

  getAbout(): any {
    return this.state.get['/api/about'] || {};
  }

  getStack(name: string): any | null {
    return this.state.get[`/api/stacks/${name}`] || null;
  }

  private getStacks(): any[] {
    return Array.isArray(this.state.get['/api/stacks']) ? this.state.get['/api/stacks'] : [];
  }

  private setStacks(list: any[]): void {
    this.state.get['/api/stacks'] = list;
  }

  private syncStackSummary(detail: any): void {
    const list = this.getStacks();
    const summary = clone(detail);
    delete summary.director;
    delete summary.makejail;
    summary.busy = detail.busy || '';
    if (detail.state?.display_name) {
      summary.displayName = detail.state.display_name;
    }
    const idx = list.findIndex((s) => s.name === detail.name);
    if (idx >= 0) list[idx] = { ...list[idx], ...summary };
    else list.push(summary);
    this.setStacks(list);
  }

  private setUpdateStatus(name: string, status: any): void {
    const updDoc = this.state.get['/api/updates'];
    if (!updDoc) return;
    const map =
      updDoc.stacks && typeof updDoc.stacks === 'object'
        ? updDoc.stacks
        : updDoc.results && typeof updDoc.results === 'object'
          ? updDoc.results
          : typeof updDoc === 'object'
            ? updDoc
            : null;
    if (!map) return;
    if (status === null) delete map[name];
    else map[name] = status;
  }

  private appendHistory(entry: {
    stack: string;
    action: string;
    trigger?: string;
    result?: string;
    message?: string;
    services?: string[];
    changes?: any[];
  }): void {
    const item = {
      at: new Date().toISOString(),
      stack: entry.stack,
      action: entry.action,
      trigger: entry.trigger || 'you',
      result: entry.result || 'ok',
      message: entry.message,
      services: entry.services,
      changes: entry.changes,
    };
    const all: any[] = Array.isArray(this.state.get['/api/history']) ? this.state.get['/api/history'] : [];
    all.unshift(item);
    this.state.get['/api/history'] = all.slice(0, 100);

    const key = `/api/stacks/${entry.stack}/history`;
    const perStack: any[] = Array.isArray(this.state.get[key]) ? this.state.get[key] : [];
    perStack.unshift(item);
    this.state.get[key] = perStack.slice(0, 50);
  }

  async handle(
    method: string,
    url: URL,
    bodyText: string,
    realFetch: typeof fetch,
    signal?: AbortSignal | null,
  ): Promise<SandboxResult> {
    const path = url.pathname;
    const full = path + url.search;
    const parseBody = () => {
      try {
        return bodyText ? JSON.parse(bodyText) : {};
      } catch {
        return {};
      }
    };

    if (method === 'GET' && path === '/catalog/catalog.json') {
      await this.hydrateRemoteCatalogs(realFetch);
      return { status: 200, json: clone(this.state.get['/catalog/catalog.json'] || { apps: [] }) };
    }

    const manifestMatch = /^\/(?:demo\/)?catalog\/([^/]+)\/manifests\/([^/]+)\.yaml$/.exec(path);
    if (method === 'GET' && manifestMatch) {
      const appId = decodeURIComponent(manifestMatch[2]);
      if (this.state.manifests[appId]) {
        return {
          status: 200,
          headers: { 'Content-Type': 'text/yaml; charset=utf-8' },
          text: this.state.manifests[appId],
        };
      }
      return { status: 404, text: 'manifest not found' };
    }

    if (path === '/api/auth/login' || path === '/api/auth/setup') {
      const b = parseBody();
      this.state.get['/api/auth/state'] = {
        off: false,
        account: true,
        signedIn: true,
        user: b.user || b.username || 'admin',
      };
      this.save();
      return { status: 200, json: { ok: true } };
    }
    if (path === '/api/auth/logout') {
      const cur = this.state.get['/api/auth/state'] || { off: false, account: true, user: 'admin' };
      this.state.get['/api/auth/state'] = { ...cur, signedIn: false };
      this.save();
      return { status: 200, json: { ok: true } };
    }
    if (path === '/api/auth/password' || path.startsWith('/api/auth/sessions')) {
      return { status: 200, json: { ok: true } };
    }
    if (path === '/api/auth/step-up') {
      const cur = this.state.get['/api/auth/step-up'] || { active: true, enabled: false };
      if (method === 'PUT') {
        const b = parseBody();
        const next = { ...cur, enabled: !!b.enabled };
        this.state.get['/api/auth/step-up'] = next;
        this.save();
        return { status: 200, json: next };
      }
      return { status: 200, json: { active: true, enabled: !!cur.enabled } };
    }

    if (method === 'GET' && path === '/api/ports/free') {
      return { status: 200, json: this.checkFreePorts(url.searchParams.get('ports') || '') };
    }

    if (path === '/api/browse') {
      if (method === 'POST') {
        const b = parseBody();
        const p = String(b.path || '').replace(/\/+$/, '') || '/';
        if (!this.state.extraDirs.includes(p)) this.state.extraDirs.push(p);
        this.save();
        return { status: 200, json: { path: p } };
      }
      return { status: 200, json: this.browseVirtual(url.searchParams.get('path') || '/') };
    }

    if (method === 'POST' && path === '/api/compose/mounts') {
      return this.transformComposeMounts(parseBody());
    }
    if (method === 'POST' && path === '/api/compose/pass-env') {
      return this.transformComposePassEnv(parseBody());
    }

    const appPlanMatch = /^\/api\/apps\/([^/]+)\/plan$/.exec(path);
    if (method === 'GET' && appPlanMatch) {
      await this.hydrateRemoteCatalogs(realFetch);
      const appId = decodeURIComponent(appPlanMatch[1]);
      // When the live remote catalog loaded this app, let InstallWizard resolve
      // directly from the live catalog manifestUrl so choices and versions never drift.
      if (this.remoteCatalogApps.has(appId)) {
        return { status: 404, json: { error: 'use live catalog manifest' } };
      }
      const eng = url.searchParams.get('engine') || '';
      const pre = this.state.get[`/api/apps/${appId}/plan`];
      if (pre && (!eng || eng === (pre.engine || 'podman'))) {
        const out = clone(pre);
        const nextSlug = this.nextStackName(appId);
        const oldPrefix = `${this.defaultAppDataRoot()}/${out.name || appId}`;
        const newPrefix = `${url.searchParams.get('appData') || this.defaultAppDataRoot()}/${nextSlug}`;
        out.name = nextSlug;
        if (out.values && oldPrefix !== newPrefix) {
          for (const [k, v] of Object.entries(out.values)) {
            if (typeof v === 'string' && v.startsWith(oldPrefix)) {
              out.values[k] = newPrefix + v.slice(oldPrefix.length);
            }
          }
        }
        if (out.paths && oldPrefix !== newPrefix) {
          for (const [k, arr] of Object.entries(out.paths)) {
            if (Array.isArray(arr)) {
              out.paths[k] = arr.map((p) =>
                typeof p === 'string' && p.startsWith(oldPrefix) ? newPrefix + p.slice(oldPrefix.length) : p,
              );
            }
          }
        }
        return { status: 200, json: out };
      }
      return { status: 404, json: { error: 'use client manifest plan' } };
    }

    if (method === 'POST' && path === '/api/apps/size') {
      return { status: 200, json: this.estimateSize(parseBody()) };
    }

    if (method === 'GET' && path === '/api/registry/versions') {
      await this.hydrateRemoteCatalogs(realFetch);
      return { status: 200, json: this.registryVersions(url.searchParams.get('image') || '') };
    }
    if (method === 'GET' && path === '/api/registry/rolling') {
      await this.hydrateRemoteCatalogs(realFetch);
      const train = url.searchParams.get('train') || 'latest';
      const vers = this.registryVersions(url.searchParams.get('image') || '');
      const match = vers[train]?.[0]?.version || Object.values(vers)[0]?.[0]?.version || '';
      return { status: 200, json: { version: match } };
    }
    if (method === 'GET' && path === '/api/registry/platforms') {
      const about = this.getAbout();
      const host = `${about.os || 'freebsd'}/${about.arch || 'amd64'}`;
      return { status: 200, json: { platforms: [host], host, runsHere: true } };
    }

    if (method === 'POST' && path === '/api/apps/install') {
      return this.installApp(parseBody());
    }

    if (method === 'POST' && path === '/api/adopt') {
      return this.adoptContainer(parseBody());
    }

    if (method === 'POST' && path === '/api/stacks/reorder') {
      const b = parseBody();
      const order: string[] = Array.isArray(b.order) ? b.order : Array.isArray(b) ? b : [];
      const list = this.getStacks();
      order.forEach((name, idx) => {
        const s = list.find((it) => it.name === name);
        if (s?.state) s.state.order = idx + 1;
        const d = this.getStack(name);
        if (d?.state) d.state.order = idx + 1;
      });
      this.save();
      return { status: 200, json: { ok: true } };
    }

    const noticesDismissMatch = /^\/api\/stacks\/([^/]+)\/notices\/dismiss$/.exec(path);
    if (method === 'POST' && noticesDismissMatch) {
      const name = decodeURIComponent(noticesDismissMatch[1]);
      const d = this.getStack(name);
      if (d?.state?.failure_notices) {
        for (const n of d.state.failure_notices) n.dismissed = true;
        this.syncStackSummary(d);
        this.save();
      }
      return { status: 204, text: '' };
    }

    const keptRestoreMatch = /^\/api\/stacks\/([^/]+)\/kept\/restore$/.exec(path);
    if (method === 'POST' && keptRestoreMatch) {
      const name = decodeURIComponent(keptRestoreMatch[1]);
      this.appendHistory({ stack: name, action: 'rollback', message: 'Restored kept copy' });
      this.save();
      return { status: 200, json: { ok: true } };
    }

    const stackActionMatch = /^\/api\/stacks\/([^/]+)\/([a-z-]+)$/.exec(path);
    if (stackActionMatch) {
      const name = decodeURIComponent(stackActionMatch[1]);
      const sub = stackActionMatch[2];
      if (method === 'GET' && sub === 'output') {
        return {
          status: 200,
          json: this.state.outputs[name] || { action: '', started: '', done: true, text: '' },
        };
      }
      if (method === 'GET' && sub === 'logs') {
        return this.streamLogs(name, url, signal);
      }
      if (method === 'GET' && sub === 'login') {
        return this.resolveStackLogin(name);
      }
      if (method === 'POST' && sub === 'login') {
        const d = this.getStack(name);
        if (!d) return { status: 404, text: `Stack not found: ${name}` };
        const body = parseBody();
        if (typeof body?.dismissed !== 'boolean') {
          return { status: 400, text: 'dismissed boolean required' };
        }
        const cur = this.resolveStackLogin(name);
        if (cur.status === 204) return { status: 204 };
        d.state = d.state || { schema_version: 1, engine: d.engine || 'podman' };
        const hints: string[] = Array.isArray(d.state.pending_hints) ? [...d.state.pending_hints] : [];
        if (body.dismissed) {
          d.state.pending_hints = hints.filter((h) => h !== 'login');
        } else if (!hints.includes('login')) {
          d.state.pending_hints = [...hints, 'login'];
        }
        this.save();
        return this.resolveStackLogin(name);
      }
      if (method === 'GET' && sub === 'migrate-dataset') {
        return { status: 200, json: { eligible: false, dataset: `${this.defaultDatasetRoot()}/${name}` } };
      }
      if (
        method === 'POST' &&
        ['up', 'down', 'restart', 'update', 'rollback', 'recreate', 'apply'].includes(sub)
      ) {
        return this.streamLifecycle(name, sub, parseBody());
      }
      if (method === 'POST' && sub === 'save') {
        return this.saveStack(name, parseBody());
      }
      if (method === 'POST' && sub === 'dismiss-failure') {
        const d = this.getStack(name);
        if (d?.state) delete d.state.last_failure;
        if (d) this.syncStackSummary(d);
        this.save();
        return { status: 200, json: { ok: true } };
      }
      if (
        method === 'POST' &&
        ['group', 'rename', 'policy', 'restart-policy', 'recovery-policy', 'set-tag', 'unpin', 'auto-rollback'].includes(sub)
      ) {
        return this.mutateStackMeta(name, sub, parseBody());
      }
      if (sub === 'snapshots') {
        return this.mutateSnapshots(name, method, url, parseBody());
      }
      if (sub === 'kept' && method === 'DELETE') {
        const rp = this.state.get[`/api/stacks/${name}/restore-points`];
        if (rp && Array.isArray(rp.keptCopies)) {
          const target = url.searchParams.get('dataset') || parseBody().dataset;
          rp.keptCopies = rp.keptCopies.filter((k: any) => k.dataset !== target);
          this.save();
        }
        return { status: 204, text: '' };
      }
      if (method === 'POST' && sub === 'restore') {
        return this.restoreSnapshot(name, parseBody());
      }
    }

    const rpPolicyMatch = /^\/api\/stacks\/([^/]+)\/restore-points\/policy$/.exec(path);
    if (method === 'POST' && rpPolicyMatch) {
      const name = decodeURIComponent(rpPolicyMatch[1]);
      const b = parseBody();
      const rp = this.state.get[`/api/stacks/${name}/restore-points`];
      if (rp && b.policy) rp.policy = b.policy;
      const d = this.getStack(name);
      if (d?.state && b.policy) {
        d.state.restore_point_policy = b.policy;
        this.syncStackSummary(d);
      }
      this.save();
      return { status: 200, json: rp || { ok: true } };
    }

    const hintDismissMatch = /^\/api\/stacks\/([^/]+)\/hints\/dismiss$/.exec(path);
    if (method === 'POST' && hintDismissMatch) {
      const name = decodeURIComponent(hintDismissMatch[1]);
      const b = parseBody();
      const d = this.getStack(name);
      if (d?.gpu && b.id === 'gpu') {
        d.gpu.hintPending = false;
        this.save();
      } else if (d?.state && b.id === 'login') {
        if (Array.isArray(d.state.pending_hints)) {
          d.state.pending_hints = d.state.pending_hints.filter((h: string) => h !== 'login');
        }
        this.save();
      }
      return { status: 204 };
    }

    const stackDirectMatch = /^\/api\/stacks\/([^/]+)$/.exec(path);
    if (method === 'DELETE' && stackDirectMatch) {
      const name = decodeURIComponent(stackDirectMatch[1]);
      return this.deleteStack(name, url.searchParams.get('data') === '1');
    }

    if (method === 'POST' && path === '/api/updates') {
      return this.updateAllFleet(parseBody());
    }

    if (method === 'POST' && path === '/api/catalog/refresh') {
      await this.hydrateRemoteCatalogs(realFetch, true);
      return { status: 200, json: { ok: true } };
    }

    if (method === 'GET' && path === '/api/catalogs/directory') {
      if (!Array.isArray(this.state.get['/api/catalogs/directory'])) {
        const hostOS = String(this.state.get['/api/about']?.os || 'freebsd');
        let entries: any[] = [];
        try {
          const res = await realFetch('https://catalog.daemonless.io/v1/catalogs.json');
          if (res.ok) {
            const doc = await res.json();
            const raw = Array.isArray(doc) ? doc : Array.isArray(doc?.catalogs) ? doc.catalogs : [];
            entries = raw.filter((e: any) => !Array.isArray(e?.os) || e.os.length === 0 || e.os.includes(hostOS));
          }
        } catch {}
        if (entries.length === 0) {
          const st = this.state.get['/api/setup/state'] || {};
          if (st.defaultCatalog) {
            entries = [{ id: st.defaultCatalogName || 'daemonless', name: st.defaultCatalogName || 'daemonless', url: st.defaultCatalog }];
          }
        }
        this.state.get['/api/catalogs/directory'] = entries;
      }
      return { status: 200, json: this.state.get['/api/catalogs/directory'] };
    }

    if (path === '/api/catalogs' || path.startsWith('/api/catalogs/')) {
      if (method !== 'GET') {
        return await this.mutateCatalogs(method, path, parseBody(), realFetch);
      }
    }

    if (method === 'POST' && path === '/api/maintenance/leftovers') {
      const b = parseBody();
      const targetPath = String(b.path || '');
      const leftovers = this.state.get['/api/maintenance/leftovers'];
      if (leftovers && Array.isArray(leftovers.folders)) {
        leftovers.folders = leftovers.folders.filter((f: any) => f.path !== targetPath);
        this.save();
      }
      return { status: 204, text: '' };
    }

    if (method === 'POST' && path === '/api/maintenance/prune') {
      const df = this.state.get['/api/maintenance/df'];
      if (df && Array.isArray(df.rows)) {
        for (const r of df.rows) {
          r.reclaimable = '0B';
          r.rawReclaimable = 0;
          r.total = r.active;
        }
      }
      this.save();
      return { status: 200, json: { reclaimed: '654MB', output: 'Pruned unused images and containers.' } };
    }

    if (method === 'DELETE' && path.startsWith('/api/host-notices/')) {
      const id = decodeURIComponent(path.slice('/api/host-notices/'.length));
      const list = this.state.get['/api/host-notices'];
      if (Array.isArray(list)) {
        this.state.get['/api/host-notices'] = list.filter((n: any) => n.id !== id);
        this.save();
      }
      return { status: 204, text: '' };
    }

    if (method === 'POST' && path.startsWith('/api/jobs/')) {
      return { status: 200, json: { ok: true } };
    }

    if (path.startsWith('/api/conditions/') && method === 'POST') {
      const b = parseBody();
      const setup = this.state.get['/api/setup'];
      if (path === '/api/conditions/mute' && setup && b.id) {
        const muted = new Set<string>(Array.isArray(setup.muted) ? setup.muted : []);
        if (b.muted === false) muted.delete(b.id);
        else muted.add(b.id);
        setup.muted = Array.from(muted);
      }
      const conds = this.state.get['/api/conditions'];
      if (Array.isArray(conds) && b.id) {
        this.state.get['/api/conditions'] = conds.filter((c: any) => c.id !== b.id);
      }
      this.save();
      this.emitEvent({ type: 'conditions', conditions: this.state.get['/api/conditions'] || [] });
      return { status: 200, json: { ok: true } };
    }

    if (path.startsWith('/api/volumes') && method !== 'GET') {
      return this.mutateVolumes(method, path, parseBody());
    }

    if (path.startsWith('/api/networks') && method !== 'GET') {
      return this.mutateNetworks(method, url, parseBody());
    }

    if (path.startsWith('/api/names') && method !== 'GET') {
      return this.mutateNames(method, path, parseBody());
    }

    if (path.startsWith('/api/engine') && method !== 'GET') {
      return this.mutateEngine(path, parseBody());
    }

    if (path === '/api/setup/state' && method === 'POST') {
      const b = parseBody();
      this.state.get['/api/setup/state'] = { ...(this.state.get['/api/setup/state'] || {}), ...b };
      this.save();
      return { status: 200, json: clone(this.state.get['/api/setup/state']) };
    }

    if (
      method !== 'GET' &&
      (path.startsWith('/api/settings/') ||
        path === '/api/folder-sets' ||
        path === '/api/plugins' ||
        path.startsWith('/api/autoupdate'))
    ) {
      return this.mutateSettings(method, path, parseBody());
    }

    if (method === 'GET' && path === '/api/networks' && url.searchParams.has('stack')) {
      const st = this.getStack(url.searchParams.get('stack') || '');
      const eng = st?.state?.engine || 'podman';
      const byEng = this.state.get[`/api/networks?engine=${eng}`];
      if (byEng) return { status: 200, json: clone(byEng) };
    }

    if (method === 'GET') {
      if (full in this.state.get) {
        return { status: 200, json: clone(this.state.get[full]) };
      }
      if (path in this.state.get) {
        return { status: 200, json: clone(this.state.get[path]) };
      }
      if (path.endsWith('/changes')) {
        return { status: 200, json: { packages: false, class: 'unknown', auto: { act: false, reason: '' } } };
      }
      if (path.endsWith('/kept')) {
        return { status: 200, json: [] };
      }
    }

    if (method !== 'GET') {
      this.onUnhandledMutation?.(method, path);
      return { status: 501, json: { error: `Not simulated in the browser demo (${method} ${path})` } };
    }

    return { status: 404, json: { error: `not captured in demo: ${path}` } };
  }

  private transformComposeMounts(req: any): SandboxResult {
    const composeText = String(req.compose || '');
    const envText = String(req.env || '');
    const directorText = String(req.director || '');
    const op = String(req.op || 'list');
    const opts: string[] = Array.isArray(req.options) ? [...req.options] : [];
    if (req.readOnly && !opts.includes('ro')) opts.unshift('ro');

    if (directorText.trim()) {
      const views = buildServiceViews('', envText, directorText, req.name || 'app');
      if (!op || op === 'list') {
        const mounts = views.flatMap((v) =>
          (v.volumes || []).map((m: any) => ({ ...m, service: v.name })),
        );
        return { status: 200, json: { mounts } };
      }
      if (op === 'add' && req.kind === 'volume') {
        return { status: 400, text: "an AppJail stack mounts host folders; named volumes are podman's" };
      }
      let dDoc: any = {};
      try {
        dDoc = yaml.load(directorText.replace(/!ENV\s+/g, '')) || {};
      } catch {}
      dDoc.services = dDoc.services || {};
      dDoc.volumes = dDoc.volumes || {};
      const svcName = req.service || Object.keys(dDoc.services)[0];
      const svc = dDoc.services[svcName];
      if (svc) {
        svc.volumes = Array.isArray(svc.volumes) ? svc.volumes : [];
        if (op === 'add') {
          const key = slugify(req.dest || 'mount').replace(/-/g, '_');
          dDoc.volumes[key] = { device: req.source };
          svc.volumes.push({ [key]: req.dest });
        } else if (op === 'remove') {
          svc.volumes = svc.volumes.filter((entry: any) => !entry || Object.values(entry)[0] !== req.dest);
        }
      }
      const nextDirector = yaml.dump(dDoc, { lineWidth: 120 });
      return {
        status: 200,
        json: {
          director: nextDirector,
          services: buildServiceViews('', envText, nextDirector, req.name || 'app'),
        },
      };
    }

    let doc: any = {};
    try {
      doc = yaml.load(composeText) || {};
    } catch {
      return { status: 400, text: 'invalid compose YAML' };
    }
    doc.services = doc.services || {};
    const svcName = req.service || Object.keys(doc.services)[0];
    const views = buildServiceViews(composeText, envText);

    if (!op || op === 'list') {
      const mounts = views.flatMap((v) =>
        (v.volumes || []).map((m: any) => ({ ...m, service: v.name })),
      );
      return { status: 200, json: { mounts } };
    }

    const svc = doc.services[svcName];
    if (!svc) return { status: 400, text: `unknown service ${svcName}` };
    svc.volumes = Array.isArray(svc.volumes) ? svc.volumes : [];
    const env = parseEnvMap(envText);

    const destOf = (entry: any): string => {
      if (typeof entry === 'string') return expandEnv(entry, env).split(':')[1] || '';
      return String(entry?.target || '');
    };
    const srcOf = (entry: any): string => {
      if (typeof entry === 'string') return expandEnv(entry, env).split(':')[0] || '';
      return String(entry?.source || '');
    };

    if (op === 'add') {
      const suffix = opts.length ? `:${opts.join(',')}` : '';
      svc.volumes = svc.volumes.filter((e: any) => destOf(e) !== req.dest);
      svc.volumes.push(`${req.source}:${req.dest}${suffix}`);
      if (req.kind === 'volume') {
        doc.volumes = doc.volumes || {};
        doc.volumes[req.source] = doc.volumes[req.source] || { external: true };
      }
    } else if (op === 'remove') {
      const removedSrcs = svc.volumes.filter((e: any) => destOf(e) === req.dest).map(srcOf);
      svc.volumes = svc.volumes.filter((e: any) => destOf(e) !== req.dest);
      if (!svc.volumes.length) delete svc.volumes;
      if (doc.volumes) {
        for (const rSrc of removedSrcs) {
          const stillUsed = Object.values(doc.services).some((other: any) =>
            (other?.volumes || []).some((e: any) => srcOf(e) === rSrc),
          );
          if (!stillUsed) delete doc.volumes[rSrc];
        }
        if (!Object.keys(doc.volumes).length) delete doc.volumes;
      }
    } else if (op === 'options') {
      svc.volumes = svc.volumes.map((e: any) => {
        if (destOf(e) !== req.dest) return e;
        const src = typeof e === 'string' ? e.split(':')[0] : e.source;
        const suffix = opts.length ? `:${opts.join(',')}` : '';
        return `${src}:${req.dest}${suffix}`;
      });
    }

    const nextCompose = yaml.dump(doc, { lineWidth: 120 });
    return {
      status: 200,
      json: {
        compose: nextCompose,
        services: buildServiceViews(nextCompose, envText),
      },
    };
  }

  private transformComposePassEnv(req: any): SandboxResult {
    const composeText = String(req.compose || '');
    const envText = String(req.env || '');
    const names: string[] = Array.isArray(req.names) ? req.names : [];
    let doc: any = {};
    try {
      doc = yaml.load(composeText) || {};
    } catch {
      return { status: 400, text: 'invalid compose YAML' };
    }
    const svcName = req.service || Object.keys(doc.services || {})[0];
    const svc = doc.services?.[svcName];
    if (!svc) return { status: 400, text: 'service not found' };

    if (Array.isArray(svc.environment) || !svc.environment) {
      const list: string[] = Array.isArray(svc.environment) ? [...svc.environment] : [];
      const have = new Set(list.map((l) => String(l).split('=')[0]));
      for (const n of names) {
        if (!have.has(n)) list.push(`${n}=\${${n}}`);
      }
      svc.environment = list;
    } else if (typeof svc.environment === 'object') {
      for (const n of names) {
        if (!(n in svc.environment)) svc.environment[n] = `\${${n}}`;
      }
    }

    const nextCompose = yaml.dump(doc, { lineWidth: 120 });
    return {
      status: 200,
      json: {
        compose: nextCompose,
        services: buildServiceViews(nextCompose, envText),
      },
    };
  }

  private nextStackName(base: string): string {
    const clean = slugify(base);
    const existing = new Set(this.getStacks().map((s) => s.name));
    if (!existing.has(clean)) return clean;
    let i = 2;
    while (existing.has(`${clean}-${i}`)) i++;
    return `${clean}-${i}`;
  }

  private checkFreePorts(raw: string): Record<string, { heldBy: string; free: number }> {
    const held = new Map<number, string>([[8080, 'container reverse-proxy']]);
    for (const s of this.getStacks()) {
      for (const c of s.status?.containers || []) {
        for (const p of c.ports || []) {
          if (p.hostPort) held.set(Number(p.hostPort), s.name);
        }
      }
    }
    const out: Record<string, { heldBy: string; free: number }> = {};
    for (const token of raw.split(',').map((t) => t.trim()).filter(Boolean)) {
      const port = parseInt(token.split('/')[0], 10);
      if (!port || !held.has(port)) continue;
      let free = port + 1;
      while (held.has(free)) free++;
      out[token] = { heldBy: held.get(port)!, free };
    }
    return out;
  }

  private browseVirtual(reqPath: string): any {
    const appDataRoot = this.defaultAppDataRoot();
    const clean = ('/' + reqPath).replace(/\/+/g, '/').replace(/\/$/, '') || '/';
    const dirs = new Set<string>(['/', appDataRoot, '/tank', '/var', '/var/db', '/var/db/fjord', ...this.state.extraDirs]);
    const storage = this.state.get['/api/settings/storage'];
    for (const loc of storage?.appData || []) dirs.add(String(loc));
    const sets: any[] = this.state.get['/api/folder-sets']?.sets || this.state.get['/api/folder-sets'] || [];
    if (Array.isArray(sets)) {
      for (const fs of sets) {
        for (const f of fs.folders || []) dirs.add(String(f));
      }
    }
    for (const s of this.getStacks()) {
      dirs.add(`${appDataRoot}/${s.name}`);
      dirs.add(`${appDataRoot}/${s.name}/config`);
    }
    for (const d of Array.from(dirs)) {
      const parts = d.split('/').filter(Boolean);
      let cur = '';
      for (const part of parts) {
        cur += '/' + part;
        dirs.add(cur);
      }
    }

    let target = clean;
    while (target !== '/' && !dirs.has(target)) {
      const idx = target.lastIndexOf('/');
      target = idx <= 0 ? '/' : target.slice(0, idx);
    }

    const prefix = target === '/' ? '/' : target + '/';
    const children = new Set<string>();
    for (const d of dirs) {
      if (d !== target && d.startsWith(prefix)) {
        const rest = d.slice(prefix.length).split('/')[0];
        if (rest) children.add(rest);
      }
    }
    const parent = target === '/' ? '' : target.slice(0, target.lastIndexOf('/')) || '/';
    return {
      path: target,
      parent,
      requested: clean,
      entries: Array.from(children)
        .sort()
        .map((name) => ({ name, isDir: true })),
    };
  }

  private registryVersions(image: string): Record<string, { version: string; tag: string }[]> {
    const cat = this.state.get['/catalog/catalog.json'];
    const baseImage = image.split('@')[0].replace(/:[^/]+$/, '');
    const app = (cat?.apps || []).find(
      (a: any) => a.image === baseImage || a.image === image || (Array.isArray(a.variants) && a.variants.some((v: any) => String(v.image || '').startsWith(baseImage + ':'))),
    );
    const defaultVer = String(app?.version || '1.0.0').replace(/^v/, '');
    const out: Record<string, { version: string; tag: string }[]> = {};
    if (Array.isArray(app?.variants) && app.variants.length > 0) {
      for (const v of app.variants) {
        const id = String(v.id || 'latest');
        const ver = String(v.version || defaultVer).replace(/^v/, '');
        const prev = stepBackVersion(ver);
        out[id] = [
          { version: ver, tag: `${ver}-${id}` },
          ...(prev !== ver ? [{ version: prev, tag: `${prev}-${id}` }] : []),
        ];
      }
    } else {
      out.latest = [
        { version: defaultVer, tag: `${defaultVer}-latest` },
        { version: stepBackVersion(defaultVer), tag: `${stepBackVersion(defaultVer)}-latest` },
      ];
    }
    return out;
  }

  private estimateSize(body: any): { images: any[]; download: number } {
    let parsed: any = null;
    try {
      parsed = body?.manifest ? yaml.load(body.manifest) : null;
    } catch {}
    const svcs: Record<string, any> = clone(parsed?.services || {});
    for (const ch of parsed?.['x-fjord']?.choices || []) {
      const picked = body?.choices?.[ch.id] ?? ch.default;
      const opt = (ch.options || []).find((o: any) => o.id === picked);
      if (typeof opt?.services === 'string') {
        try {
          Object.assign(svcs, yaml.load(opt.services) || {});
        } catch {}
      } else if (opt?.compose?.services) {
        Object.assign(svcs, opt.compose.services);
      }
      for (const d of opt?.drop || []) delete svcs[d];
    }
    const list = Object.values(svcs);
    const images = (list.length ? list : [{ image: body?.app_id || 'app:latest' }]).map((s, idx) => ({
      image: String(s?.image || 'app:latest').replace(/\$\{[^}]+\}/g, body?.tag || 'latest'),
      bytes: 138412032 + idx * 46137344,
      local: false,
    }));
    const download = images.reduce((acc, im) => acc + im.bytes, 0);
    return { images, download };
  }

  private makeTextStream(
    steps: { delay: number; text: string; run?: () => void }[],
    onDone?: () => void,
  ): ReadableStream<Uint8Array> {
    const encoder = new TextEncoder();
    return new ReadableStream<Uint8Array>({
      start(controller) {
        let i = 0;
        const next = () => {
          if (i >= steps.length) {
            onDone?.();
            controller.close();
            return;
          }
          const step = steps[i++];
          setTimeout(() => {
            try {
              step.run?.();
              if (step.text) controller.enqueue(encoder.encode(step.text));
              next();
            } catch {
              controller.close();
            }
          }, step.delay);
        };
        next();
      },
    });
  }

  private allocateLanIp(): string {
    const { lanPrefix } = this.getSampleHostsInfo();
    const used = new Set<string>();
    for (const s of this.getStacks()) {
      if (s.networkIp) used.add(s.networkIp);
      for (const c of s.status?.containers || []) {
        for (const ip of Object.values(c.addresses || {})) used.add(String(ip));
      }
    }
    for (let host = 46; host < 90; host++) {
      const cand = `${lanPrefix}${host}`;
      if (!used.has(cand)) return cand;
    }
    return `${lanPrefix}89`;
  }

  private installApp(req: any): SandboxResult {
    const cat = this.state.get['/catalog/catalog.json'];
    const reqAppId = String(req.app_id || req.name || 'app');
    const catApp = (cat?.apps || []).find((a: any) => a.id === reqAppId);
    const rawName = String(req.name || catApp?.name || reqAppId).trim();
    const slug = this.nextStackName(rawName);
    const appId = String(req.app_id || slug);
    const displayName = rawName === appId && catApp?.name ? String(catApp.name) : rawName;
    const eng = String(req.engine || 'podman');
    const appDataBase = String(req.appData || this.defaultAppDataRoot());
    const dsRoot = this.defaultDatasetRoot();

    let parsed: any = {};
    try {
      parsed = req.manifest ? yaml.load(req.manifest) : {};
    } catch {}

    const rawLogin = parsed?.['x-fjord']?.login;
    const loginPassVar =
      rawLogin?.password && /^\$\{[A-Za-z_][A-Za-z0-9_]*\}$/.test(String(rawLogin.password))
        ? String(rawLogin.password).slice(2, -1)
        : '';

    const values: Record<string, string> = { ...(req.values || {}) };
    for (const v of parsed?.['x-fjord']?.variables || []) {
      if (!v?.name) continue;
      if (v.type === 'zfs_dataset') {
        const cur = values[v.name];
        if (!cur || !cur.startsWith('/')) {
          const sub = cur || v.default || v.name.toLowerCase();
          values[v.name] = `${appDataBase}/${slug}/${sub}`;
        }
      } else if (v.type === 'secret' && !values[v.name] && !v.optional) {
        values[v.name] = v.name === loginPassVar ? `demo-${slug}-pass9` : `d3m053cr3t${slug.replace(/[^a-z0-9]/g, '')}0123456789abcdef`;
      } else if ((values[v.name] === undefined || values[v.name] === '') && v.default !== undefined) {
        values[v.name] = String(v.default);
      }
    }

    const rawServices: Record<string, any> = clone(parsed?.services || { [appId]: { image: `${appId}:latest` } });
    let extraDirectorServices = '';

    for (const ch of parsed?.['x-fjord']?.choices || []) {
      const picked = req.choices?.[ch.id] ?? ch.default;
      const opt = (ch.options || []).find((o: any) => o.id === picked);
      if (!opt) continue;
      for (const [k, defVal] of Object.entries(opt.defaults || {})) {
        if (!values[k]) {
          values[k] = String(defVal)
            .replace(/\{\{base\}\}/g, appDataBase)
            .replace(/\{\{stack\}\}/g, slug);
        }
      }
      for (const [k, envVal] of Object.entries(opt.env || {})) {
        values[k] = String(envVal);
      }
      for (const sec of opt.secrets || []) {
        if (!values[sec]) values[sec] = 'demo-generated-secret';
      }
      if (typeof opt.services === 'string') {
        try {
          Object.assign(rawServices, (yaml.load(opt.services) as Record<string, any>) || {});
        } catch {}
      } else if (opt.compose?.services) {
        Object.assign(rawServices, clone(opt.compose.services));
      }
      for (const dropSvc of opt.drop || []) {
        delete rawServices[dropSvc];
      }
      if (opt.depends_on && typeof opt.depends_on === 'object') {
        for (const [targetSvc, deps] of Object.entries(opt.depends_on)) {
          if (rawServices[targetSvc] && Array.isArray(deps)) {
            const curDeps = Array.isArray(rawServices[targetSvc].depends_on) ? rawServices[targetSvc].depends_on : [];
            rawServices[targetSvc].depends_on = Array.from(new Set([...curDeps, ...deps]));
          }
        }
      }
      if (opt.appjail?.director) {
        extraDirectorServices += '\n' + String(opt.appjail.director);
      }
    }

    const svcNames = Object.keys(rawServices);
    const webPortHint = expandEnv(String(parsed?.['x-fjord']?.info?.web_port || '${WEB_PORT}'), values);
    const webPort = parseInt(webPortHint.replace(/\D/g, ''), 10) || parseInt(String(values.WEB_PORT || '8080'), 10) || 8080;

    // Resolve per-service networking from req.networks / req.networkModes / req.network
    const reqAttachments: any[] = Array.isArray(req.networks) ? req.networks : [];
    const reqModes: Record<string, string> = req.networkModes || {};
    const hasExplicitNetPlan = reqAttachments.length > 0 || Object.keys(reqModes).length > 0 || !!req.network;
    const fallbackNet = hasExplicitNetPlan ? String(req.network || '') : 'lan';
    const privNet = svcNames.length > 1 ? `fjord-${slug}` : '';

    const usedTopNets = new Set<string>();
    const composeDoc: any = { name: slug, services: {} };
    const svcLiveAddresses: Record<string, Record<string, string>> = {};
    let primaryLanIp = '';

    svcNames.forEach((svc, idx) => {
      const s = clone(rawServices[svc] || {});
      s.image = expandEnv(String(s.image || `${appId}:latest`), { ...values, [appId.toUpperCase() + '_TAG']: req.tag || 'latest' });
      if (Array.isArray(s.volumes)) {
        s.volumes = s.volumes.map((v: any) => (typeof v === 'string' ? expandEnv(v, values) : v));
      }
      delete s.network_mode;

      const svcMode = reqModes[svc] || (idx === 0 && ['host', 'none', 'bridge'].includes(fallbackNet) ? fallbackNet : '');
      const svcAtts = reqAttachments.filter((a) => !a.service || a.service === svc);

      if (svcMode === 'host' || svcMode === 'none') {
        s.network_mode = svcMode;
        delete s.ports;
      } else if (svcMode === 'bridge') {
        // Keep published ports on NAT bridge
      } else if (svcAtts.length > 0) {
        delete s.ports;
        s.networks = {};
        svcLiveAddresses[svc] = {};
        for (const att of svcAtts) {
          if (att.network === 'bridge') continue;
          usedTopNets.add(att.network);
          const assignedIp =
            att.ip ||
            (att.network === 'lan' ? this.allocateLanIp() : `10.89.9.${idx + 2}`);
          s.networks[att.network] = att.ip ? { ipv4_address: att.ip } : att.network === 'lan' ? { ipv4_address: assignedIp } : {};
          svcLiveAddresses[svc][att.network] = assignedIp;
          if (att.network === 'lan' && !primaryLanIp) primaryLanIp = assignedIp;
        }
      } else if (fallbackNet === 'lan') {
        delete s.ports;
        svcLiveAddresses[svc] = {};
        if (idx === 0) {
          const ip = String(req.ip || this.allocateLanIp());
          primaryLanIp = ip;
          s.networks = { lan: { ipv4_address: ip }, ...(privNet ? { [privNet]: {} } : {}) };
          usedTopNets.add('lan');
          svcLiveAddresses[svc].lan = ip;
          if (privNet) {
            usedTopNets.add(privNet);
            svcLiveAddresses[svc][privNet] = `10.89.9.${idx + 2}`;
          }
        } else {
          const targetNet = privNet || 'lan';
          s.networks = { [targetNet]: {} };
          usedTopNets.add(targetNet);
          svcLiveAddresses[svc][targetNet] = `10.89.9.${idx + 2}`;
        }
      }

      composeDoc.services[svc] = s;
    });

    if (usedTopNets.size > 0) {
      composeDoc.networks = {};
      for (const n of usedTopNets) composeDoc.networks[n] = { external: true };
    }
    composeDoc['x-fjord'] = rawLogin ? { web_port: String(webPort), login: clone(rawLogin) } : { web_port: String(webPort) };
    const composeText = yaml.dump(composeDoc, { lineWidth: 120 });

    const envLines = Object.entries(values).map(([k, v]) => `${k}=${v}`);
    const envText = envLines.join('\n') + (envLines.length ? '\n' : '');

    let directorText = '';
    let makejailText = '';
    if (eng === 'appjail') {
      const rawDir = String(parsed?.['x-fjord']?.appjail?.director || '');
      directorText = rawDir
        ? expandEnv(rawDir, values) + (extraDirectorServices ? expandEnv(extraDirectorServices, values) : '')
        : `services:\n  ${svcNames[0]}:\n    name: ${slug}\n`;
      makejailText = String(
        parsed?.['x-fjord']?.appjail?.makejail ||
          `ARG tag=${req.tag || 'latest'}\nOPTION container=boot\nOPTION overwrite=force\nOPTION from=${composeDoc.services[svcNames[0]].image}\n`,
      );
    }

    const version = String(catApp?.version || 'latest');
    const ownAddr = !!primaryLanIp;

    const containers = svcNames.map((svc, idx) => {
      const addrs = svcLiveAddresses[svc];
      const hasAddrs = addrs && Object.keys(addrs).length > 0;
      return {
        name: eng === 'appjail' ? `${slug}_${svc}` : `${slug}_${svc}_1`,
        service: svc,
        state: 'running',
        exposed: idx === 0 ? [webPort] : [],
        ports: !hasAddrs && idx === 0 ? [{ hostPort: webPort, containerPort: webPort, protocol: 'tcp' }] : undefined,
        addresses: hasAddrs ? addrs : undefined,
      };
    });

    const statusObj = { state: 'running', containers };
    const services = buildServiceViews(composeText, envText, directorText, slug, statusObj);

    const now = new Date().toISOString();
    const chosenRestart = req.restart?.policy || 'unless-stopped';
    const restartServices: Record<string, string> = {};
    for (const svc of svcNames) restartServices[svc] = chosenRestart;

    const stackDetail: any = {
      name: slug,
      displayName,
      compose: composeText,
      env: envText,
      director: directorText,
      makejail: makejailText,
      composeHash: `demo-${Date.now()}`,
      state: {
        schema_version: 1,
        origin: { type: 'catalog', app_id: appId, catalog: req.catalog || 'daemonless' },
        desired_state: 'running',
        engine: eng,
        display_name: displayName,
        order: this.getStacks().length + 1,
        app_version: version,
        installed_at: now,
        updated_at: now,
        dataset: `${dsRoot}/${slug}`,
        restore_point_policy: 'updates',
        choices: req.choices && Object.keys(req.choices).length ? req.choices : undefined,
        pending_hints: rawLogin ? ['login'] : undefined,
      },
      status: statusObj,
      services,
      linkHost: primaryLanIp || '',
      network: ownAddr ? 'lan' : reqModes[svcNames[0]] || 'bridge',
      networkIp: primaryLanIp || undefined,
      networkMode: ['host', 'none'].includes(reqModes[svcNames[0]]) ? reqModes[svcNames[0]] : undefined,
      ownAddress: ownAddr,
      networks: ownAddr ? [{ network: 'lan', service: svcNames[0], ip: primaryLanIp }] : [],
      restart: {
        policy: chosenRestart,
        retries: req.restart?.retries,
        services: restartServices,
        policies: eng === 'appjail' ? ['no', 'always', 'unless-stopped'] : ['no', 'on-failure', 'always', 'unless-stopped'],
        onExit: eng !== 'appjail',
        default: chosenRestart === 'unless-stopped',
      },
    };

    const namesDoc = this.state.get['/api/names'];
    const domain = namesDoc?.domain || 'home.arpa';
    const given = String(req.givenName || '').trim();
    const assignedUrl = given && namesDoc?.ready ? `https://${given}.${domain}` : '';

    // Check kept leftover data for reattachment & preserve its restore points
    const preservedSnapshots: any[] = [];
    const leftovers = this.state.get['/api/maintenance/leftovers'];
    if (leftovers && Array.isArray(leftovers.folders)) {
      const matched = leftovers.folders.find((f: any) => f.name === slug || f.appId === appId);
      if (matched && !req.freshData && matched.restorePoints > 0) {
        preservedSnapshots.push({
          name: `${dsRoot}/${slug}@fjord-update-kept`,
          kind: 'update',
          note: `From previous install (${matched.version || 'kept'})`,
          hostPath: `${appDataBase}/${slug}/.zfs/snapshot/fjord-update-kept`,
          createdAt: matched.deletedAt || now,
          usedBytes: 1048576,
        });
      }
      leftovers.folders = leftovers.folders.filter((f: any) => f !== matched);
    }

    const initialDetail = { ...clone(stackDetail), busy: 'installing', status: { state: 'stopped', containers: [] } };
    this.state.get[`/api/stacks/${slug}`] = initialDetail;
    this.syncStackSummary(initialDetail);
    this.state.get[`/api/stacks/${slug}/history`] = [];
    this.state.get[`/api/stacks/${slug}/restore-points`] = {
      dataset: `${dsRoot}/${slug}`,
      hasZfs: true,
      currentVersion: version,
      policy: 'updates',
      retentionDays: 30,
      dailyTime: '02:00',
      restoredFolders: [`${appDataBase}/${slug}`],
      notRestoredFolders: [],
      notCovered: [],
      snapshots: preservedSnapshots,
      keptCopies: [],
    };
    this.state.get[`/api/stacks/${slug}/update-check`] = {
      state: 'current',
      tag: req.tag || 'latest',
      perService: eng !== 'appjail',
      pinServices: eng !== 'appjail',
    };
    this.state.get[`/api/stacks/${slug}/delete-preview`] = {
      containers: containers.map((c) => c.name),
      stackDir: `/var/db/fjord/stacks/${slug}`,
      appData: [{ path: `${appDataBase}/${slug}`, dataset: `${dsRoot}/${slug}`, bytes: 16777216 }],
      keeps: [],
    };
    this.setUpdateStatus(slug, { state: 'current', tag: req.tag || 'latest' });

    const outRec: ActionOutputRecord = { action: 'installing', started: now, done: false, text: '' };
    this.state.outputs[slug] = outRec;
    stackDetail.busy = 'installing';
    this.state.get[`/api/stacks/${slug}`] = stackDetail;
    this.syncStackSummary(stackDetail);
    this.emitEvent({ type: 'stack-busy', name: slug, busy: 'installing' });

    const append = (line: string) => {
      outRec.text += line;
    };

    const steps = [
      {
        delay: 40,
        text: `[fjord] preparing dataset ${dsRoot}/${slug}\n`,
        run: () => append(`[fjord] preparing dataset ${dsRoot}/${slug}\n`),
      },
      ...svcNames.map((svc) => ({
        delay: 80,
        text: `Pulling ${composeDoc.services[svc].image}...\n`,
        run: () => append(`Pulling ${composeDoc.services[svc].image}...\n`),
      })),
      {
        delay: 100,
        text: `Starting ${slug} on ${eng}${ownAddr ? ` (${primaryLanIp})` : ''}...\n`,
        run: () => append(`Starting ${slug} on ${eng}${ownAddr ? ` (${primaryLanIp})` : ''}...\n`),
      },
      {
        delay: 80,
        text: `[fjord] checking ${slug} stays up for 15s...\n`,
        run: () => {
          append(`[fjord] checking ${slug} stays up for 15s...\n`);
          this.state.get[`/api/stacks/${slug}`] = stackDetail;
          this.syncStackSummary(stackDetail);
          if (assignedUrl && namesDoc) {
            namesDoc.names = namesDoc.names || {};
            namesDoc.names[slug] = { id: `n-${slug}`, name: given, url: assignedUrl, access: 'lan' };
            this.emitEvent({ type: 'names' });
          }
          this.emitEvent({
            type: 'stack',
            name: slug,
            state: 'running',
            status: stackDetail.status,
            linkHost: stackDetail.linkHost,
          });
        },
      },
      {
        delay: 110,
        text: assignedUrl
          ? `[fjord] named ${assignedUrl}\n[fjord] ${slug} stayed up\n`
          : `[fjord] ${slug} stayed up\n`,
        run: () => {
          append(
            assignedUrl
              ? `[fjord] named ${assignedUrl}\n[fjord] ${slug} stayed up\n`
              : `[fjord] ${slug} stayed up\n`,
          );
          outRec.done = true;
          stackDetail.busy = '';
          this.syncStackSummary(stackDetail);
          this.appendHistory({
            stack: slug,
            action: 'install',
            message: ownAddr ? `Installed on lan (${primaryLanIp})` : `Installed on ${stackDetail.network}`,
          });
          this.save();
          this.emitEvent({ type: 'stack-busy', name: slug, busy: '' });
          this.emitEvent({ type: 'fleet-updates' });
        },
      },
    ];

    return {
      status: 200,
      headers: {
        'Content-Type': 'text/plain; charset=utf-8',
        'X-Fjord-Stack-Id': slug,
      },
      stream: this.makeTextStream(steps),
    };
  }

  private adoptContainer(req: any): SandboxResult {
    const candidates: any[] = Array.isArray(this.state.get['/api/adopt']) ? this.state.get['/api/adopt'] : [];
    const key = String(req.container || req.name || req.id || '');
    const cand = candidates.find(
      (c) => (c.id === key || c.name === key) && (!req.engine || c.engine === req.engine),
    ) || candidates.find((c) => c.id === key || c.name === key);
    if (!cand) {
      return { status: 404, text: `container ${key || '(none)'} not found` };
    }

    const replace = !!req.replace;
    if (replace) {
      this.state.get['/api/adopt'] = candidates.filter((c) => c !== cand);
      const namesList: string[] = Array.isArray(this.state.get['/api/adopt/names'])
        ? this.state.get['/api/adopt/names']
        : [];
      this.state.get['/api/adopt/names'] = namesList.filter((n) => n !== cand.name);
    }

    const slug = this.nextStackName(cand.project || cand.name || 'adopted');
    const eng = String(cand.engine || req.engine || 'podman');
    const started = replace && cand.state === 'running';
    const stateStr = started ? 'running' : 'stopped';
    const composeText =
      cand.compose ||
      `name: ${slug}\nservices:\n  ${cand.service || slug}:\n    image: ${cand.image}\n`;
    const envText = cand.env || 'TZ=UTC\n';
    const directorText = cand.director || '';
    const makejailText = cand.makejail || '';

    const portMatch = /"(\d+):(\d+)"/.exec(composeText) || /web_port:\s*"?(\d+)"?/.exec(composeText);
    const port = portMatch ? parseInt(portMatch[1], 10) : 0;
    const svcName = cand.service || slug;
    const ctrName = eng === 'appjail' ? slug : `${slug}_${svcName}_1`;
    const statusObj = {
      state: stateStr,
      containers: [
        {
          name: ctrName,
          service: svcName,
          state: stateStr,
          ports: port ? [{ hostPort: port, containerPort: port, protocol: 'tcp' }] : undefined,
        },
      ],
    };
    const services = buildServiceViews(composeText, envText, directorText, slug, statusObj);
    const now = new Date().toISOString();
    const dsRoot = this.defaultDatasetRoot();
    const appDataBase = this.defaultAppDataRoot();

    const detail: any = {
      name: slug,
      displayName: cand.name || slug,
      compose: composeText,
      env: envText,
      director: directorText,
      makejail: makejailText,
      composeHash: `demo-${Date.now()}`,
      state: {
        schema_version: 1,
        origin: { type: 'adopted', app_id: svcName },
        desired_state: stateStr,
        engine: eng,
        display_name: cand.name || slug,
        order: this.getStacks().length + 1,
        installed_at: now,
        updated_at: now,
      },
      status: statusObj,
      services,
      network: 'bridge',
      restart: {
        policy: 'unless-stopped',
        services: { [svcName]: 'unless-stopped' },
        policies: eng === 'appjail' ? ['no', 'always', 'unless-stopped'] : ['no', 'on-failure', 'always', 'unless-stopped'],
        onExit: eng !== 'appjail',
        default: true,
      },
    };

    this.state.get[`/api/stacks/${slug}`] = detail;
    this.syncStackSummary(detail);
    this.state.get[`/api/stacks/${slug}/history`] = [];
    this.state.get[`/api/stacks/${slug}/restore-points`] = {
      dataset: '',
      hasZfs: true,
      policy: 'updates',
      retentionDays: 30,
      dailyTime: '02:00',
      restoredFolders: [],
      notRestoredFolders: [`${appDataBase}/${slug}`],
      notCovered: [],
      snapshots: [],
      keptCopies: [],
    };
    this.state.get[`/api/stacks/${slug}/update-check`] = {
      state: 'current',
      tag: 'latest',
      perService: eng !== 'appjail',
      pinServices: eng !== 'appjail',
    };
    this.state.get[`/api/stacks/${slug}/delete-preview`] = {
      containers: [ctrName],
      stackDir: `/var/db/fjord/stacks/${slug}`,
      appData: [{ path: `${appDataBase}/${slug}`, dataset: `${dsRoot}/${slug}`, bytes: 8388608 }],
      keeps: [],
    };
    this.setUpdateStatus(slug, { state: 'current', tag: 'latest' });
    this.appendHistory({ stack: slug, action: 'adopt', message: `Adopted ${cand.name} (${eng})` });
    this.save();
    this.emitEvent({ type: 'stack', name: slug, state: stateStr, status: statusObj });

    return { status: 200, json: { id: slug, started } };
  }

  private resolveStackLogin(name: string): SandboxResult {
    const detail = this.getStack(name);
    if (!detail) return { status: 404, text: `Stack not found: ${name}` };
    let doc: any = {};
    try {
      doc = yaml.load(String(detail.compose || '')) || {};
    } catch {}
    const lg = doc?.['x-fjord']?.login || detail.state?.login;
    if (!lg || typeof lg !== 'object') {
      return { status: 204 };
    }
    const envMap = parseEnvMap(String(detail.env || ''));
    const fill = (raw: unknown): [string, boolean] => {
      const s = typeof raw === 'string' ? raw : '';
      if (s.startsWith('${') && s.endsWith('}')) {
        return [envMap[s.slice(2, -1)] || '', true];
      }
      return [s, false];
    };
    const [user] = fill(lg.user);
    const [password, fromEnv] = fill(lg.password);
    if (fromEnv && !password) {
      return { status: 204 };
    }
    const note = typeof lg.note === 'string' ? lg.note : '';
    if (!user && !password && !note) {
      return { status: 204 };
    }
    const pendingLogin = Array.isArray(detail.state?.pending_hints) && detail.state.pending_hints.includes('login');
    return {
      status: 200,
      json: {
        ...(user ? { user } : {}),
        ...(password ? { password } : {}),
        ...(password && !fromEnv ? { default: true } : {}),
        ...(note ? { note } : {}),
        ...(!pendingLogin ? { dismissed: true } : {}),
      },
    };
  }

  private updateAllFleet(req: any): SandboxResult {
    const updDoc = this.state.get['/api/updates'] || {};
    const map = updDoc.stacks || updDoc.results || {};
    const requested: string[] = Array.isArray(req?.stacks) ? req.stacks.map(String) : [];
    const candidates = requested.length > 0 ? requested : Object.keys(map);
    const updating: string[] = [];
    const skipped: string[] = [];

    for (const name of candidates) {
      const st = map[name] || this.state.get[`/api/stacks/${name}/update-check`];
      if (!st || (st.state !== 'available' && st.state !== 'upgrade')) continue;
      const detail = this.getStack(name);
      if (!detail) continue;
      if (detail.busy) {
        skipped.push(name);
        continue;
      }
      updating.push(name);
      const res = this.streamLifecycle(name, 'update', {});
      if (res.stream) {
        const reader = res.stream.getReader();
        const pump = (): void => {
          reader
            .read()
            .then(({ done }) => {
              if (!done) pump();
            })
            .catch(() => {});
        };
        pump();
      }
    }

    return {
      status: 200,
      json: skipped.length > 0 ? { updating, skipped } : { updating },
    };
  }

  private streamLifecycle(name: string, action: string, _body: any): SandboxResult {
    const detail = this.getStack(name);
    if (!detail) return { status: 404, text: `stack ${name} not found` };

    const now = new Date().toISOString();
    const outRec: ActionOutputRecord = { action, started: now, done: false, text: '' };
    this.state.outputs[name] = outRec;
    detail.busy = action;
    this.syncStackSummary(detail);
    this.emitEvent({ type: 'stack-busy', name, busy: action });

    const append = (s: string) => {
      outRec.text += s;
    };

    const eng = detail.state?.engine || 'podman';
    const dsRoot = this.defaultDatasetRoot();
    const appDataBase = this.defaultAppDataRoot();
    const steps: { delay: number; text: string; run?: () => void }[] = [];

    if (action === 'down') {
      steps.push(
        { delay: 60, text: `Stopping ${name} (${eng})...\n`, run: () => append(`Stopping ${name} (${eng})...\n`) },
        {
          delay: 100,
          text: `[fjord] ${name} stopped\n`,
          run: () => {
            append(`[fjord] ${name} stopped\n`);
            detail.busy = '';
            detail.state.desired_state = 'stopped';
            detail.status = {
              state: 'stopped',
              containers: (detail.status?.containers || []).map((c: any) => ({ ...c, state: 'stopped' })),
            };
            for (const sv of detail.services || []) sv.state = 'stopped';
            outRec.done = true;
            this.syncStackSummary(detail);
            this.appendHistory({ stack: name, action: 'stop' });
            this.save();
            this.emitEvent({ type: 'stack', name, state: 'stopped', status: detail.status, linkHost: detail.linkHost });
            this.emitEvent({ type: 'stack-busy', name, busy: '' });
          },
        },
      );
    } else if (action === 'update') {
      const upd = this.state.get[`/api/stacks/${name}/update-check`] || {};
      const nextVer = upd.toVersion || detail.state?.app_version || 'latest';
      const snapTs = Math.floor(Date.now() / 1000);
      const snapName = `${dsRoot}/${name}@fjord-update-${snapTs}`;
      steps.push(
        {
          delay: 50,
          text: `[fjord] saving ZFS restore point ${snapName}\n`,
          run: () => append(`[fjord] saving ZFS restore point ${snapName}\n`),
        },
        {
          delay: 100,
          text: `Pulling updated image for ${name} (${nextVer})...\n`,
          run: () => append(`Pulling updated image for ${name} (${nextVer})...\n`),
        },
        {
          delay: 100,
          text: `Recreating ${name} containers...\n`,
          run: () => append(`Recreating ${name} containers...\n`),
        },
        {
          delay: 80,
          text: `[fjord] checking ${name} stays up for 15s...\n`,
          run: () => {
            append(`[fjord] checking ${name} stays up for 15s...\n`);
            detail.state.app_version = nextVer;
            detail.state.updated_at = now;
            detail.state.desired_state = 'running';
            delete detail.state.pending_services;
            detail.status = {
              state: 'running',
              containers: (detail.status?.containers || []).map((c: any) => ({ ...c, state: 'running' })),
            };
            for (const sv of detail.services || []) sv.state = 'running';
            const rp = this.state.get[`/api/stacks/${name}/restore-points`];
            if (rp && Array.isArray(rp.snapshots)) {
              rp.currentVersion = nextVer;
              rp.snapshots.unshift({
                name: snapName,
                kind: 'update',
                hostPath: `${appDataBase}/${name}/.zfs/snapshot/fjord-update-${snapTs}`,
                createdAt: now,
                usedBytes: 4194304,
              });
            }
            this.state.get[`/api/stacks/${name}/update-check`] = {
              ...upd,
              state: 'current',
              fromVersion: '',
              toVersion: '',
              services: (upd.services || []).map((s: any) => ({ ...s, state: 'current', fromVersion: '', toVersion: '' })),
            };
            this.setUpdateStatus(name, { state: 'current', tag: upd.tag || 'latest' });
            this.syncStackSummary(detail);
            this.emitEvent({ type: 'stack', name, state: 'running', status: detail.status, linkHost: detail.linkHost });
          },
        },
        {
          delay: 110,
          text: `[fjord] updated ${name} to ${nextVer}\n`,
          run: () => {
            append(`[fjord] updated ${name} to ${nextVer}\n`);
            detail.busy = '';
            outRec.done = true;
            this.syncStackSummary(detail);
            this.appendHistory({ stack: name, action: 'update', message: `Updated to ${nextVer}` });
            this.save();
            this.emitEvent({ type: 'stack-busy', name, busy: '' });
            this.emitEvent({ type: 'fleet-updates' });
          },
        },
      );
    } else {
      const verb =
        action === 'restart'
          ? 'Restarting'
          : action === 'rollback'
            ? 'Rolling back'
            : action === 'recreate' || action === 'apply'
              ? 'Applying changes to'
              : 'Starting';
      steps.push(
        { delay: 60, text: `${verb} ${name} (${eng})...\n`, run: () => append(`${verb} ${name} (${eng})...\n`) },
        {
          delay: 90,
          text: `[fjord] checking ${name} stays up for 15s...\n`,
          run: () => {
            append(`[fjord] checking ${name} stays up for 15s...\n`);
            detail.state.desired_state = 'running';
            delete detail.state.pending_services;
            detail.status = {
              state: 'running',
              containers: (detail.status?.containers || []).map((c: any) => ({ ...c, state: 'running' })),
            };
            for (const sv of detail.services || []) sv.state = 'running';
            this.syncStackSummary(detail);
            this.emitEvent({ type: 'stack', name, state: 'running', status: detail.status, linkHost: detail.linkHost });
          },
        },
        {
          delay: 100,
          text: `[fjord] ${name} stayed up\n`,
          run: () => {
            append(`[fjord] ${name} stayed up\n`);
            detail.busy = '';
            outRec.done = true;
            this.syncStackSummary(detail);
            this.appendHistory({
              stack: name,
              action:
                action === 'restart'
                  ? 'restart'
                  : action === 'rollback'
                    ? 'rollback'
                    : action === 'recreate' || action === 'apply'
                      ? 'apply'
                      : 'start',
            });
            this.save();
            this.emitEvent({ type: 'stack-busy', name, busy: '' });
          },
        },
      );
    }

    return {
      status: 200,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
      stream: this.makeTextStream(steps),
    };
  }

  private streamLogs(name: string, url: URL, signal?: AbortSignal | null): SandboxResult {
    const detail = this.getStack(name);
    const wantedCtrs = url.searchParams.getAll('container').filter(Boolean);
    const wantedSvc = url.searchParams.get('service') || '';
    const allSvcs: any[] = detail?.services || [];
    const chosen =
      allSvcs.find(
        (s) =>
          (wantedSvc && s.name === wantedSvc) ||
          (wantedCtrs.length > 0 && (wantedCtrs.includes(s.container) || wantedCtrs.includes(s.name))),
      ) || allSvcs[0];
    const primary = chosen?.name || wantedCtrs[0] || name;
    const ts = new Date().toISOString();
    const initial = [
      `[init] Starting container initialization...\n`,
      `[init] Running: /daemonless/init.d/10-usermod\n`,
      `[init] Initialization complete\n`,
      `[init] Executing as bsd: /usr/local/bin/${primary}\n`,
      `${ts} [${primary}] Listening on ${detail?.linkHost || '0.0.0.0'} (ready)\n`,
    ].join('');

    const encoder = new TextEncoder();
    let timer: ReturnType<typeof setInterval> | null = null;
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(encoder.encode(initial));
        timer = setInterval(() => {
          try {
            const now = new Date().toISOString();
            controller.enqueue(encoder.encode(`${now} [${primary}] healthcheck: status=200 ok\n`));
          } catch {
            if (timer) clearInterval(timer);
          }
        }, 5000);
        signal?.addEventListener('abort', () => {
          if (timer) clearInterval(timer);
          try {
            controller.close();
          } catch {}
        });
      },
      cancel() {
        if (timer) clearInterval(timer);
      },
    });

    return {
      status: 200,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
      stream,
    };
  }

  private saveStack(name: string, body: any): SandboxResult {
    const detail = this.getStack(name);
    if (!detail) return { status: 404, json: { error: 'stack not found' } };
    if (typeof body.compose === 'string') detail.compose = body.compose;
    if (typeof body.env === 'string') detail.env = body.env;
    if (typeof body.director === 'string') detail.director = body.director;
    if (typeof body.makejail === 'string') detail.makejail = body.makejail;
    detail.composeHash = `demo-${Date.now()}`;
    detail.services = buildServiceViews(detail.compose, detail.env, detail.director, name, detail.status);
    const svcs = (detail.services || []).map((s: any) => s.name);
    if (detail.status?.state === 'running' && svcs.length) {
      detail.state.pending_services = svcs;
    }
    this.syncStackSummary(detail);
    this.save();
    return {
      status: 200,
      json: {
        ok: true,
        composeHash: detail.composeHash,
        services: detail.services,
        pendingServices: detail.state.pending_services || [],
      },
    };
  }

  private mutateStackMeta(name: string, sub: string, body: any): SandboxResult {
    const detail = this.getStack(name);
    if (!detail) return { status: 404, json: { error: 'stack not found' } };
    if (sub === 'group') {
      detail.state.group = String(body.group || '');
    } else if (sub === 'rename') {
      const nextName = String(body.newName || body.displayName || '').trim();
      if (nextName) {
        detail.displayName = nextName;
        detail.state.display_name = nextName;
      }
    } else if (sub === 'policy') {
      if ('policy' in body) detail.state.update_policy = body.policy;
      if (body.servicePolicy) detail.state.service_policy = body.servicePolicy;
    } else if (sub === 'restart-policy' && body.policy) {
      detail.restart = { ...(detail.restart || {}), policy: body.policy, retries: body.retries };
      detail.state.restart = body.policy;
    } else if (sub === 'recovery-policy') {
      detail.state.recovery = body;
    } else if (sub === 'set-tag') {
      const tag = String(body.tag || 'latest');
      let doc: any = {};
      try {
        doc = yaml.load(detail.compose) || {};
      } catch {}
      const svcName = body.service || Object.keys(doc.services || {})[0];
      if (doc.services?.[svcName]?.image) {
        const oldRef = String(doc.services[svcName].image);
        const repo = oldRef.split('@')[0].replace(/:[^/]+$/, '');
        detail.state.rollback = detail.state.rollback || {};
        detail.state.rollback[svcName] = { ref: oldRef, at: new Date().toISOString() };
        doc.services[svcName].image = `${repo}:${tag}`;
        detail.compose = yaml.dump(doc, { lineWidth: 120 });
        detail.services = buildServiceViews(detail.compose, detail.env, detail.director, name, detail.status);
      }
      const updCheck = this.state.get[`/api/stacks/${name}/update-check`];
      if (updCheck) {
        updCheck.tag = tag;
        updCheck.state = body.pin ? 'pinned' : 'current';
      }
      this.setUpdateStatus(name, { state: body.pin ? 'pinned' : 'current', tag });
      this.syncStackSummary(detail);
      this.save();
      this.emitEvent({ type: 'fleet-updates' });
      return { status: 200, json: body.update ? { status: 'ok', updating: true } : { status: 'ok' } };
    } else if (sub === 'unpin') {
      const svcName = String(body.service || detail.services?.[0]?.name || name);
      if (detail.state?.rollback?.[svcName]) delete detail.state.rollback[svcName];
      if (detail.state?.auto_hold?.[svcName]) delete detail.state.auto_hold[svcName];
      let doc: any = {};
      try {
        doc = yaml.load(detail.compose) || {};
      } catch {}
      if (doc.services?.[svcName]?.image) {
        const repo = String(doc.services[svcName].image).split('@')[0].replace(/:[^/]+$/, '');
        doc.services[svcName].image = `${repo}:latest`;
        detail.compose = yaml.dump(doc, { lineWidth: 120 });
        detail.services = buildServiceViews(detail.compose, detail.env, detail.director, name, detail.status);
      }
      const updCheck = this.state.get[`/api/stacks/${name}/update-check`];
      if (updCheck) updCheck.state = 'current';
      this.setUpdateStatus(name, { state: 'current', tag: 'latest' });
      this.syncStackSummary(detail);
      this.save();
      this.emitEvent({ type: 'fleet-updates' });
      return { status: 204, text: '' };
    } else if (sub === 'auto-rollback') {
      if (detail.state) delete detail.state.auto_rollback;
      this.syncStackSummary(detail);
      this.save();
      return { status: body.answer === 'retry' ? 202 : 204, text: '' };
    }
    this.syncStackSummary(detail);
    this.save();
    return { status: 200, json: clone(detail) };
  }

  private mutateSnapshots(name: string, method: string, url: URL, body: any): SandboxResult {
    const rp = this.state.get[`/api/stacks/${name}/restore-points`];
    if (!rp) return { status: 404, json: { error: 'no dataset' } };
    rp.snapshots = Array.isArray(rp.snapshots) ? rp.snapshots : [];
    const appDataBase = this.defaultAppDataRoot();

    if (method === 'POST') {
      const ts = Math.floor(Date.now() / 1000);
      const snap = {
        name: `${rp.dataset}@fjord-manual-${ts}`,
        kind: 'manual',
        note: String(body.note || '').trim() || undefined,
        hostPath: `${appDataBase}/${name}/.zfs/snapshot/fjord-manual-${ts}`,
        createdAt: new Date().toISOString(),
        usedBytes: 1048576,
        keepForever: true,
      };
      rp.snapshots.unshift(snap);
      this.appendHistory({ stack: name, action: 'snapshot', message: snap.note || 'Saved manual restore point' });
      this.save();
      return { status: 200, json: snap };
    }
    if (method === 'PATCH') {
      const snapKey = url.searchParams.get('snapshot') || body.snapshot || body.name;
      const target = rp.snapshots.find((s: any) => s.name === snapKey);
      if (target) {
        if ('forever' in body) target.keepForever = !!body.forever;
        else if ('keepForever' in body) target.keepForever = !!body.keepForever;
        if ('note' in body) target.note = body.note;
      }
      this.save();
      return { status: 200, json: rp };
    }
    if (method === 'DELETE') {
      const snapName = url.searchParams.get('snapshot') || body.snapshot || body.name;
      rp.snapshots = rp.snapshots.filter((s: any) => s.name !== snapName);
      this.save();
      return { status: 200, json: { ok: true } };
    }
    return { status: 200, json: rp };
  }

  private restoreSnapshot(name: string, body: any): SandboxResult {
    const snap = String(body.snapshot || 'restore point');
    const now = new Date().toISOString();
    this.state.outputs[name] = {
      action: 'restore',
      started: now,
      done: true,
      text: `[fjord] stopping ${name} for ZFS rollback\n[fjord] rolled back to ${snap}\n[fjord] ${name} stayed up\n`,
    };
    this.appendHistory({
      stack: name,
      action: 'rollback',
      message: `Restored ${snap}`,
    });
    this.save();
    return { status: 200, json: { ok: true } };
  }

  private deleteStack(name: string, removeData: boolean): SandboxResult {
    const detail = this.getStack(name);
    const appDataBase = this.defaultAppDataRoot();
    const dsRoot = this.defaultDatasetRoot();
    const rp = this.state.get[`/api/stacks/${name}/restore-points`];
    const snapCount = Array.isArray(rp?.snapshots) ? rp.snapshots.length : 1;

    this.setStacks(this.getStacks().filter((s) => s.name !== name));
    delete this.state.get[`/api/stacks/${name}`];
    delete this.state.get[`/api/stacks/${name}/restore-points`];
    delete this.state.get[`/api/stacks/${name}/update-check`];
    delete this.state.get[`/api/stacks/${name}/delete-preview`];
    this.setUpdateStatus(name, null);
    if (this.state.get['/api/names']?.names) delete this.state.get['/api/names'].names[name];

    if (!removeData && detail) {
      const leftovers = this.state.get['/api/maintenance/leftovers'] || { folders: [] };
      leftovers.folders = Array.isArray(leftovers.folders) ? leftovers.folders : [];
      leftovers.folders.unshift({
        path: `${appDataBase}/${name}`,
        dataset: `${dsRoot}/${name}`,
        bytes: 33554432,
        name,
        appId: detail.state?.origin?.app_id || name,
        catalog: detail.state?.origin?.catalog || 'daemonless',
        deletedAt: new Date().toISOString(),
        version: detail.state?.app_version || 'latest',
        installable: true,
        restorePoints: snapCount,
      });
      this.state.get['/api/maintenance/leftovers'] = leftovers;
    }

    this.appendHistory({
      stack: name,
      action: 'delete',
      message: removeData
        ? 'Deleted stack and removed app data'
        : `Deleted stack; app data kept at ${appDataBase}/${name}`,
    });
    this.save();
    this.emitEvent({ type: 'stack-removed', name });
    this.emitEvent({ type: 'names' });
    return { status: 200, json: { ok: true } };
  }

  private async mutateCatalogs(
    method: string,
    path: string,
    body: any,
    realFetch: typeof fetch,
  ): Promise<SandboxResult> {
    const list = clone(this.getCatalogSourcesList());

    if (method === 'POST' && path === '/api/catalogs') {
      const name = String(body.name || 'custom').trim();
      const url = String(body.url || '').trim().replace(/\/+$/, '').replace(/\/catalog\.json$/i, '').replace(/\/+$/, '');
      if (!url) return { status: 400, text: 'catalog URL is required' };
      const dup = list.find((c) => String(c.url || '').trim().replace(/\/+$/, '').replace(/\/catalog\.json$/i, '').replace(/\/+$/, '') === url);
      if (dup) return { status: 409, text: `that catalog URL is already configured as ${dup.name}` };
      let id = slugify(name || 'catalog');
      if (list.some((c) => c.id === id)) id = `${id}-${list.length + 1}`;
      const entry = {
        id,
        name: name || id,
        url,
        apps: 0,
        enabled: true,
        fetchedAt: new Date().toISOString(),
      };
      list.push(entry);
      this.setCatalogSourcesList(list);
      await this.hydrateRemoteCatalogs(realFetch, true);
      const refreshed = this.getCatalogSourcesList().find((c) => c.id === id) || entry;
      this.save();
      return { status: 200, json: clone(refreshed) };
    }

    if (method === 'POST' && path === '/api/catalogs/reorder') {
      const order: string[] = Array.isArray(body.order) ? body.order : [];
      const byId = new Map(list.map((c) => [c.id, c]));
      const next = order.map((id) => byId.get(id)).filter(Boolean);
      for (const c of list) {
        if (!order.includes(c.id)) next.push(c);
      }
      this.setCatalogSourcesList(next);
      await this.hydrateRemoteCatalogs(realFetch, true);
      this.save();
      return { status: 200, json: { status: 'reordered' } };
    }

    const subMatch = /^\/api\/catalogs\/([^/]+)(?:\/(refresh|toggle))?$/.exec(path);
    if (subMatch) {
      const id = decodeURIComponent(subMatch[1]);
      const action = subMatch[2];
      const item = list.find((c) => c.id === id);
      if (!item) return { status: 404, text: 'catalog not found' };

      if (method === 'POST' && action === 'refresh') {
        this.setCatalogSourcesList(list);
        await this.hydrateRemoteCatalogs(realFetch, true);
        const updated = this.getCatalogSourcesList().find((c) => c.id === id) || item;
        this.save();
        return { status: 200, json: clone(updated) };
      }
      if (method === 'POST' && action === 'toggle') {
        item.enabled = 'enabled' in body ? !!body.enabled : !item.enabled;
        this.setCatalogSourcesList(list);
        await this.hydrateRemoteCatalogs(realFetch, true);
        this.save();
        return { status: 200, json: clone(item) };
      }
      if ((method === 'POST' || method === 'PUT') && !action) {
        if (body.name) item.name = String(body.name).trim();
        this.setCatalogSourcesList(list);
        this.save();
        return { status: 200, json: { status: 'renamed', name: item.name } };
      }
      if (method === 'DELETE' && !action) {
        const filtered = list.filter((c) => c.id !== id);
        this.setCatalogSourcesList(filtered);
        await this.hydrateRemoteCatalogs(realFetch, true);
        this.save();
        return { status: 200, json: { status: 'deleted' } };
      }
    }

    return { status: 404, text: 'unknown catalog route' };
  }

  private mutateEngine(path: string, body: any): SandboxResult {
    const doc = this.state.get['/api/engine'];
    if (!doc) return { status: 200, json: { ok: true } };
    if (path === '/api/engine' && body.default) {
      doc.default = body.default;
      for (const e of doc.engines || []) e.default = e.name === body.default;
      const about = this.state.get['/api/about'];
      if (about) about.engine = body.default;
    } else if (path === '/api/engine/toggle' && body.engine) {
      const e = (doc.engines || []).find((x: any) => x.name === body.engine);
      if (e) e.enabled = 'enabled' in body ? !!body.enabled : !e.enabled;
    }
    this.save();
    return { status: 200, json: clone(doc) };
  }

  private mutateVolumes(method: string, path: string, body: any): SandboxResult {
    const vols: any[] = Array.isArray(this.state.get['/api/volumes']) ? this.state.get['/api/volumes'] : [];
    if (method === 'POST' && path === '/api/volumes/smb-credentials') {
      return { status: 200, json: { ok: true } };
    }
    if (method === 'POST' && (path === '/api/volumes' || path === '/api/volumes/ensure')) {
      const v = {
        name: String(body.name || 'volume'),
        driver: 'local',
        kind: body.kind || '',
        mountpoint: `/var/db/containers/storage/volumes/${body.name || 'volume'}/_data`,
        createdAt: new Date().toISOString(),
      };
      this.state.get['/api/volumes'] = [...vols.filter((x) => x.name !== v.name), v];
      this.save();
      return { status: 200, json: v };
    }
    if (method === 'DELETE') {
      const target = decodeURIComponent(path.replace(/^\/api\/volumes\/?/, '')) || body.name;
      this.state.get['/api/volumes'] = vols.filter((x) => x.name !== target);
      this.save();
      return { status: 200, json: { ok: true } };
    }
    return { status: 200, json: { ok: true } };
  }

  private mutateNetworks(method: string, url: URL, body: any): SandboxResult {
    const path = url.pathname;
    if (method === 'POST' && path === '/api/networks/probe') {
      return { status: 200, json: { found: false } };
    }
    const eng = url.searchParams.get('engine') || body.engine || 'podman';
    const nets: any[] = Array.isArray(this.state.get['/api/networks']) ? this.state.get['/api/networks'] : [];
    if ((method === 'POST' || method === 'PUT') && (path === '/api/networks' || /^\/api\/networks\/[^/]+$/.test(path))) {
      const targetName = path === '/api/networks' ? String(body.name || 'net') : decodeURIComponent(path.slice('/api/networks/'.length));
      const shared = body.kind === 'epair' || body.shared;
      const n = {
        name: targetName,
        driver: body.kind || body.driver || (eng === 'appjail' ? 'virtualnet' : 'bridge'),
        bridge: body.parent || body.bridge || undefined,
        subnet: body.subnet || '10.89.20.0/24',
        gateway: body.gateway || '10.89.20.1',
        rangeStart: body.rangeStart || undefined,
        rangeEnd: body.rangeEnd || undefined,
        addressSource: body.dhcp ? 'dhcp' : eng === 'appjail' ? 'engine' : 'pool',
        editable: 'full',
        engines: shared ? ['podman', 'appjail'] : [eng],
      };
      const updated = [...nets.filter((x) => x.name !== n.name), n];
      this.state.get['/api/networks'] = updated;
      this.state.get[`/api/networks?engine=${eng}`] = updated.filter((x) => !x.engines || x.engines.includes(eng));
      if (shared) {
        const other = eng === 'podman' ? 'appjail' : 'podman';
        const otherList: any[] = Array.isArray(this.state.get[`/api/networks?engine=${other}`])
          ? this.state.get[`/api/networks?engine=${other}`]
          : [];
        this.state.get[`/api/networks?engine=${other}`] = [...otherList.filter((x) => x.name !== n.name), n];
      }
      this.save();
      this.emitEvent({ type: 'networks' });
      return { status: 200, json: n };
    }
    if (method === 'DELETE') {
      const target = decodeURIComponent(path.replace(/^\/api\/networks\/?/, ''));
      for (const k of ['/api/networks', '/api/networks?engine=podman', '/api/networks?engine=appjail']) {
        if (Array.isArray(this.state.get[k])) {
          this.state.get[k] = this.state.get[k].filter((x: any) => x.name !== target);
        }
      }
      this.save();
      this.emitEvent({ type: 'networks' });
      return { status: 200, json: { ok: true } };
    }
    if (method === 'POST' && /\/remake$/.test(path)) {
      return { status: 200, json: { ok: true } };
    }
    return { status: 501, json: { error: `Not simulated (${method} ${path})` } };
  }

  private mutateNames(method: string, path: string, body: any): SandboxResult {
    const doc = this.state.get['/api/names'] || { ready: true, domain: 'home.arpa', names: {} };
    doc.names = doc.names || {};
    if (path === '/api/names/self' && method === 'PUT') {
      doc.self = { ...(doc.self || { id: 'demo' }), name: String(body.name || doc.self?.name || 'demo') };
      this.state.get['/api/names'] = doc;
      this.save();
      return { status: 200, json: clone(doc.self) };
    }
    if (path === '/api/names/link') {
      if (method === 'DELETE') doc.linked = false;
      else if (method === 'POST') doc.linked = true;
      this.state.get['/api/names'] = doc;
      this.save();
      this.emitEvent({ type: 'names' });
      return { status: 200, json: clone(doc) };
    }
    const keyMatch = /^\/api\/names\/(.+)$/.exec(path);
    const key = keyMatch ? decodeURIComponent(keyMatch[1]) : String(body.key || body.stack || '');
    if ((method === 'POST' || method === 'PUT') && key) {
      const sub = String(body.name || key).trim();
      doc.names[key] = {
        id: `n-${key}`,
        name: sub,
        url: `https://${sub}.${doc.domain || 'home.arpa'}`,
        access: body.access || 'lan',
      };
    } else if (method === 'DELETE' && key) {
      delete doc.names[key];
    }
    this.state.get['/api/names'] = doc;
    this.save();
    this.emitEvent({ type: 'names' });
    return { status: 200, json: clone(doc) };
  }

  private mutateSettings(_method: string, path: string, body: any): SandboxResult {
    if (path === '/api/folder-sets') {
      const existing = this.state.get['/api/folder-sets'] || {};
      const sets = Array.isArray(body) ? body : Array.isArray(body?.sets) ? body.sets : [];
      const normalized = sets.map((s: any, idx: number) => ({
        id: s.id || slugify(s.name || `set-${idx + 1}`),
        name: s.name || `Set ${idx + 1}`,
        folders: Array.isArray(s.folders) ? s.folders : [],
        ...(s.match ? { match: s.match } : {}),
      }));
      this.state.get['/api/folder-sets'] = {
        sets: normalized,
        presets: Array.isArray(existing.presets) ? existing.presets : [],
      };
      this.save();
      return { status: 200, json: { sets: clone(normalized) } };
    }
    if (path === '/api/settings/restore-points/run' || path.startsWith('/api/autoupdate/')) {
      if (path === '/api/autoupdate/offer') {
        const cur = this.state.get['/api/autoupdate'] || {};
        this.state.get['/api/autoupdate'] = { ...cur, offered: true };
        this.save();
      }
      return { status: 200, json: { ok: true } };
    }
    if (path === '/api/settings/timezone') {
      const tz = String(body.timezone || 'UTC');
      this.state.get['/api/settings/timezone'] = { ...(this.state.get['/api/settings/timezone'] || {}), timezone: tz };
      if (this.state.get['/api/about']) this.state.get['/api/about'].timezone = tz;
      this.save();
      return { status: 200, json: clone(this.state.get['/api/settings/timezone']) };
    }
    if (path in this.state.get && typeof body === 'object' && body !== null) {
      const cur = this.state.get[path];
      this.state.get[path] = Array.isArray(cur) ? body : { ...cur, ...body };
      this.save();
      return { status: 200, json: clone(this.state.get[path]) };
    }
    this.save();
    return { status: 200, json: { ok: true } };
  }
}

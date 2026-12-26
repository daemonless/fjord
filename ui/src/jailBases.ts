export type CachedJailRelease = {
  version: string;
  arch?: string;
  name?: string;
  fetched?: boolean;
};

export type CachedBaseEntry = {
  id: string;
  name: string;
  group?: string;
  repo: string;
  description?: string;
  recommended?: boolean;
  default_tag?: string;
  tags?: string[];
  os?: string[];
  keep_alive?: boolean;
};

export type JailBasesSnapshot = {
  engine: string;
  bases: CachedBaseEntry[];
  releases: CachedJailRelease[];
  linuxDisabled: boolean;
  at: number;
};

const CACHE_TTL_MS = 60_000;
const byKey = new Map<string, JailBasesSnapshot>();
const inflight = new Map<string, Promise<JailBasesSnapshot | null>>();

export function peekJailBases(engine = ''): JailBasesSnapshot | null {
  const hit = byKey.get(engine || '__default__');
  if (!hit || (!hit.engine && hit.bases.length === 0 && hit.releases.length === 0)) return null;
  return hit;
}

export function invalidateJailBases() {
  byKey.clear();
}

export function preloadJailBases(engine = '', force = false): Promise<JailBasesSnapshot | null> {
  const key = engine || '__default__';
  const hit = byKey.get(key);
  if (!force && hit && Date.now() - hit.at < CACHE_TTL_MS) {
    return Promise.resolve(hit);
  }
  const active = inflight.get(key);
  if (!force && active) return active;

  const url = engine ? `/api/jails/bases?engine=${encodeURIComponent(engine)}` : '/api/jails/bases';
  const p = fetch(url)
    .then(async (r) => {
      if (!r.ok) return null;
      const d = await r.json();
      const snap: JailBasesSnapshot = {
        engine: d.engine || engine || '',
        bases: Array.isArray(d.bases) ? d.bases : [],
        releases: Array.isArray(d.releases) ? d.releases : [],
        linuxDisabled: !!d.linuxDisabled,
        at: Date.now(),
      };
      // Do not cache an empty snapshot taken before any engine was installed/enabled.
      if (snap.engine || snap.bases.length > 0 || snap.releases.length > 0) {
        byKey.set(key, snap);
        if (snap.engine) byKey.set(snap.engine, snap);
        if (!engine) byKey.set('__default__', snap);
      }
      return snap;
    })
    .catch(() => null)
    .finally(() => {
      if (inflight.get(key) === p) inflight.delete(key);
    });
  inflight.set(key, p);
  return p;
}

// What the setup page asks of the operator, from the doctor's checks for the
// engines they picked: what fjord installs, what they must do by hand, and
// what is already fine.
import { configuredTimezone } from './timezone';

export type Check = {
  id: string;
  name: string;
  engine?: string;
  group?: string; // "" = the engine itself, "networking", "firewall", "extras"
  optional?: boolean;
  action?: string; // what Install does, in plain words
  commands?: string[]; // exactly what fjord runs for it
  status: 'ok' | 'warn' | 'fail' | 'unknown';
  detail?: string;
  why?: string;
  fix?: string;
  installable?: boolean;
};

export type Plan = {
  auto: Check[]; // fjord installs these with one button, in this order
  manual: Check[]; // need a person (a firewall edit); not optional
  extras: Check[]; // optional and not ok: offered, never a problem
  ok: Check[];
  all: Check[]; // every check for the chosen engines, in setup order
  ready: boolean; // nothing required is left
};

// A check whose id is an engine's name is that engine being installed
// ("podman" CLI, "appjail"): it belongs to that engine's plan only.
// Optional "extras" checks (such as linuxulator) stay out of auto unless
// explicitly opted into via includeExtras.
export function plan(
  checks: Check[],
  engine: string | string[],
  engineNames: string[],
  includeExtras: string[] = [],
): Plan {
  const chosen = Array.isArray(engine) ? engine : [engine];
  const optedExtras = new Set(includeExtras);
  const inAuto = (c: Check) => Boolean(c.installable && (c.group !== 'extras' || optedExtras.has(c.id)));
  const mine = checks.filter((c) => (engineNames.includes(c.id) ? chosen.includes(c.id) : !c.engine || chosen.includes(c.engine)));
  const notOk = mine.filter((c) => c.status !== 'ok');
  const auto = notOk.filter(inAuto).sort((a, b) => stepOrder(a, engineNames) - stepOrder(b, engineNames));
  const manual = notOk.filter((c) => !c.installable && !c.optional);
  const extras = notOk.filter((c) => Boolean(c.optional && !inAuto(c)));
  const ok = mine.filter((c) => c.status === 'ok');
  const ready = !notOk.some((c) => !c.optional);
  const all = [...mine].sort((a, b) => stepOrder(a, engineNames) - stepOrder(b, engineNames));
  return { auto, manual, extras, ok, all, ready };
}

// stepOrder sorts the setup steps the way a person would do them: one engine
// at a time, and within it the engine, its other packages, downloads, then
// starting its services (which need everything installed); optional last.
export function stepOrder(c: Check, engineNames: string[]): number {
  const owner = engineNames.includes(c.id) ? c.id : c.engine || '';
  const e = owner ? engineNames.indexOf(owner) : engineNames.length;
  const cmds = c.commands || [];
  const kind = engineNames.includes(c.id)
    ? 0
    : cmds.some((x) => x.startsWith('service '))
      ? 3
      : cmds.some((x) => x.startsWith('pkg install'))
        ? 1
        : 2;
  return e * 100 + (c.optional ? 10 : 0) + kind;
}

// The zone the setup check offers for the host: the operator's configured
// timezone if set, else the browser's zone. "" when neither is available.
export function browserZone(): string {
  const configured = configuredTimezone();
  if (configured) return configured;
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || '';
  } catch {
    return '';
  }
}

export async function fetchChecks(engine: string | string[]): Promise<{ checks: Check[]; host: boolean }> {
  const q = (Array.isArray(engine) ? engine : [engine]).join(',');
  const r = await fetch(`/api/setup?engine=${encodeURIComponent(q)}&tz=${encodeURIComponent(browserZone())}`);
  if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
  const rep = await r.json();
  return { checks: rep.checks || [], host: rep.mode === 'host' };
}

// purpose is what a check is for, in a few words: the first sentence of its why.
export function purpose(c: Check): string {
  const first = (c.why || '').split(/(?<=\.)\s/)[0] || '';
  return first.replace(/\.$/, '');
}

// installStream runs one check's installer, handing its terminal output to
// out as it arrives. The daemon ends the stream with "[done]" or
// "[error] <why>" -- the HTTP status is sent before the outcome is known.
export async function installStream(id: string, out: (text: string) => void): Promise<string | null> {
  // A dropped connection is a failed step; thrown, it left the screen stuck.
  let all = '';
  try {
    const { fetchWithStepUp, isStepUpCancelled } = await import('./auth');
    const r = await fetchWithStepUp(
      '/api/setup/install?stream=1',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id, timezone: browserZone() }),
      },
      'Confirm your password to run this host setup step.',
    );
    if (!r.ok) {
      const msg = (await r.text()).trim() || `HTTP ${r.status}`;
      if (isStepUpCancelled(r.status, msg)) return null;
      out(`[error] ${msg}\n`);
      return msg;
    }
    const reader = r.body?.getReader();
    const decoder = new TextDecoder('utf-8');
    if (reader) {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        const text = decoder.decode(value, { stream: true });
        all += text;
        out(text);
      }
    }
  } catch (e: any) {
    const msg = `lost the connection to fjordd (${e?.message || e}) -- the install may still be running; check again in a moment`;
    out(`\n[error] ${msg}\n`);
    return msg;
  }
  return outcome(all);
}

// outcome reads the end of an install stream: null when it finished, else why not.
export function outcome(all: string): string | null {
  const last = all.trimEnd().split('\n').pop() || '';
  if (last === '[done]') return null;
  if (last.startsWith('[error]')) return last.slice('[error]'.length).trim();
  return 'the connection ended before the install finished';
}

export type SetupFolderSet = { id?: string; name: string; folders: string[]; match?: string };
export type SetupPreset = { name: string; match: string };

export type StorageSettingsPayload = {
  locations?: string[];
  base?: string;
  default?: string;
  configured?: boolean;
  defaultHasData?: boolean;
  hasZfs?: boolean;
  canCreateDataset?: boolean;
  suggestedLocation?: string;
  suggestedDataset?: string;
  suggestedExists?: boolean;
};

export function initialSetupStorage(d: StorageSettingsPayload): {
  appData: string;
  appDataDefault: string;
  existingLocations: string[];
  createDataset: boolean;
} {
  const existingLocations = Array.isArray(d.locations) ? d.locations : d.base ? [d.base] : [];
  const useSuggestedZfs = Boolean(
    !d.configured && !d.defaultHasData && d.canCreateDataset && d.suggestedLocation,
  );
  const appData = useSuggestedZfs ? d.suggestedLocation! : existingLocations[0] || d.base || '';
  const appDataDefault = useSuggestedZfs ? d.suggestedLocation! : d.default || '';
  const createDataset = Boolean(useSuggestedZfs && !d.suggestedExists);
  return { appData, appDataDefault, existingLocations, createDataset };
}

export function mergeAppDataLocations(primary: string, existing: string[] = []): string[] {
  const loc = (primary || '').trim();
  const rest = (existing || [])
    .slice(1)
    .map((x) => (x || '').trim())
    .filter(Boolean);
  if (!loc) return rest;
  return [loc, ...rest.filter((x) => x !== loc)];
}

export function splitFolderSetsForSetup(
  sets: SetupFolderSet[],
  presets: SetupPreset[],
): {
  presetFolders: Record<string, string[]>;
  presetIds: Record<string, string>;
  customSets: SetupFolderSet[];
} {
  const byName = new Map<string, SetupPreset>();
  for (const pr of presets || []) {
    byName.set(pr.name.trim().toLowerCase(), pr);
  }
  const presetFolders: Record<string, string[]> = {};
  const presetIds: Record<string, string> = {};
  const customSets: SetupFolderSet[] = [];
  for (const s of sets || []) {
    const key = (s.name || '').trim().toLowerCase();
    const pr = byName.get(key);
    if (pr && !presetFolders[pr.name]) {
      presetFolders[pr.name] = [...(s.folders || [])];
      if (s.id) presetIds[pr.name] = s.id;
    } else {
      customSets.push(s);
    }
  }
  for (const pr of presets || []) {
    if (!presetFolders[pr.name]) presetFolders[pr.name] = [];
  }
  return { presetFolders, presetIds, customSets };
}

export function buildSavedFolderSets(
  presets: SetupPreset[],
  presetFolders: Record<string, string[]>,
  presetIds: Record<string, string>,
  customSets: SetupFolderSet[],
): SetupFolderSet[] {
  const rows: SetupFolderSet[] = [];
  for (const pr of presets || []) {
    const folders = (presetFolders[pr.name] || []).map((f) => f.trim()).filter(Boolean);
    if (!folders.length) continue;
    rows.push({ id: presetIds[pr.name], name: pr.name, match: pr.match, folders });
  }
  return [...(customSets || []), ...rows];
}

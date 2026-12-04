// What each ${VAR} in a compose (or director file) resolves to from the
// stack's .env, for the editor's inline values and the .env tab's "not set"
// list. Resolution follows expand.ts (and pkg/compose.ExpandEnv).

/**
 * parseEnv reads a .env the way the container sees it: KEY=VALUE lines,
 * comments and blanks skipped, one pair of surrounding quotes stripped --
 * podman-compose strips them, so KEY="a b" reaches the app as a b.
 */
export function parseEnv(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const raw of text.split('\n')) {
    const line = raw.trim();
    if (!line || line.startsWith('#')) continue;
    const eq = line.indexOf('=');
    if (eq <= 0) continue;
    let v = line.slice(eq + 1).trim();
    if (v.length >= 2 && v[0] === '"' && v[v.length - 1] === '"') {
      v = v.slice(1, -1).replace(/\\(["\\])/g, '$1');
    } else if (v.length >= 2 && v[0] === "'" && v[v.length - 1] === "'") {
      v = v.slice(1, -1);
    }
    out[line.slice(0, eq).trim()] = v;
  }
  return out;
}

export type VarRef = {
  from: number; // offset of "$"
  to: number; // offset just past "}"
  name: string;
  /** set: from .env; default: the ${X:-d} / ${X-d} fallback is in use;
   *  empty: set to ""; unset: nothing, and no default. */
  state: 'set' | 'default' | 'empty' | 'unset';
  value: string;
};

const REF = /\$\{([^}]+)\}/g;

/** refs finds every ${...} in text and resolves it against env. */
export function refs(text: string, env: Record<string, string>): VarRef[] {
  const out: VarRef[] = [];
  for (const m of text.matchAll(REF)) {
    const ref = m[1];
    const from = m.index ?? 0;
    const to = from + m[0].length;
    // The name, then an operator: compose's :- - :? ? :+ +, or a director
    // file's ${VAR:default} (pyaml-env), which read as one long name and put
    // DB_HOSTNAME:127.0.0.1 on the missing list beside a set DB_HOSTNAME.
    const m2 = /^([A-Za-z_][A-Za-z0-9_]*)(:?[-?+]|:)?([\s\S]*)$/.exec(ref);
    const name = m2 ? m2[1] : ref;
    const op = m2?.[2] ?? '';
    const arg = m2?.[3] ?? '';
    const has = name in env;
    const v = env[name] ?? '';
    const emptyUsesDefault = op.startsWith(':') && op !== ':';
    let r: Pick<VarRef, 'state' | 'value'>;
    if (op === '+' || op === ':+') {
      // The alternate: its text when the variable is set, else nothing.
      r = has && (v !== '' || op === '+') ? { state: 'set', value: arg } : { state: 'default', value: '' };
    } else if (has && (v !== '' || !emptyUsesDefault)) r = v === '' ? { state: 'empty', value: '' } : { state: 'set', value: v };
    else if (op === '-' || op === ':-' || op === ':') r = { state: 'default', value: arg };
    else r = { state: 'unset', value: '' };
    out.push({ from, to, name, ...r });
  }
  return out;
}

/** missingVars: names the text uses with no default that env never sets. */
export function missingVars(text: string, env: Record<string, string>): string[] {
  const seen = new Set<string>();
  for (const r of refs(text, env)) if (r.state === 'unset') seen.add(r.name);
  return [...seen];
}

/** isSecret: a value not to show on screen (screenshots, shoulders). */
export const isSecret = (name: string) => /pass|secret|token|key|credential|auth/i.test(name);

/**
 * setEnvVar sets one variable in a .env's text: the first KEY= line is
 * replaced, else a line is added. Every other line -- comments, order,
 * blank lines -- stays as written. A value with spaces or # is quoted, which
 * podman-compose strips again.
 */
export function setEnvVar(text: string, name: string, value: string): string {
  const v = /[\s#"']/.test(value) ? `"${value.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"` : value;
  const lines = text.split('\n');
  const i = lines.findIndex((l) => {
    const t = l.trim();
    return !t.startsWith('#') && t.slice(0, t.indexOf('=')).trim() === name && t.includes('=');
  });
  if (i >= 0) {
    lines[i] = `${name}=${v}`;
    return lines.join('\n');
  }
  const body = text.replace(/\s*$/, '');
  return (body ? body + '\n' : '') + `${name}=${v}\n`;
}

/** usedVars: each variable the text refers to, once, unset ones first. */
export function usedVars(text: string, env: Record<string, string>): VarRef[] {
  const byName = new Map<string, VarRef>();
  for (const r of refs(text, env)) if (!byName.has(r.name)) byName.set(r.name, r);
  const all = [...byName.values()];
  return [...all.filter((r) => r.state === 'unset'), ...all.filter((r) => r.state !== 'unset')];
}

/**
 * unusedVars: .env variables nothing the engine runs refers to -- WEB_PORT
 * on a stack with its own LAN address, where no port is published. fjord's
 * own x-fjord keys are notes, not config, so a mention there does not count.
 * A compose with env_file hands the whole .env to a container: all used.
 */
export function unusedVars(text: string, env: Record<string, string>): string[] {
  if (/^\s*env_file:/m.test(text)) return [];
  const kept: string[] = [];
  let skip = -1;
  for (const line of text.split('\n')) {
    const indent = line.search(/\S/);
    if (skip >= 0 && (indent < 0 || indent > skip)) continue;
    skip = -1;
    if (/^\s*x-fjord[\w-]*:/.test(line)) {
      skip = indent;
      continue;
    }
    kept.push(line);
  }
  const used = new Set(refs(kept.join('\n'), env).map((r) => r.name));
  // Read by the tools themselves, not through ${...}.
  for (const n of ['DIRECTOR_PROJECT', 'COMPOSE_PROJECT_NAME', 'COMPOSE_PROFILES']) used.add(n);
  return Object.keys(env).filter((n) => !used.has(n));
}

// One answer to "where does this app live", shared by the dashboard tiles and
// the stack detail. It was two: the dashboard read only ipv4_address out of
// the compose, so a DHCP address -- which exists nowhere but at runtime --
// was invisible to it and every such stack got a host URL that times out.

import { writable } from 'svelte/store';
import { expandVars } from './expand';

// Reachable host IP reported by /api/about when fjord itself was opened
// through a reverse proxy on another machine (where location.hostname points
// to the proxy rather than this host's published ports).
let activeDirectHost = '';
export const directHostStore = writable<string>('');

export function setDirectHost(host?: string) {
  const clean = (host || '').trim();
  activeDirectHost = clean;
  directHostStore.set(clean);
}

export function directHost(): string {
  return activeDirectHost || (typeof location !== 'undefined' ? location.hostname : '');
}

export type AppUrlStack = {
  compose?: string;
  /** The address to open this stack at, decided by the daemon: only it knows
   *  each service's address ON EACH network and which of those a browser can
   *  reach. Guessing from the stack's first network picked the private
   *  segment for a stack whose app is on the LAN. */
  linkHost?: string;
  env?: string;
  network?: string;
  /** The first network puts the container on a real segment (daemon says so). */
  ownAddress?: boolean;
  status?: {
    containers?: {
      address?: string;
      ports?: { hostPort: number; containerPort: number; protocol?: string }[];
      /** TCP ports the image exposes and nothing publishes. */
      exposed?: number[];
    }[];
  };
  state?: { origin?: { type?: string }; persistent_jail?: boolean };
};

/**
 * A catalog app that has no web UI: clamd, a database. Its install writes
 * x-fjord web_port whenever the catalog knows of one, so a catalog stack
 * without it has nothing to open -- and guessing from the first published
 * port gave clamav "Open http://host:3310", a TCP socket. Persistent jails
 * and containers have no web UI unless a web port was explicitly configured.
 */
export function noWebUI(stack: AppUrlStack | null): boolean {
  if (!stack) return false;
  if (stack.state?.persistent_jail || stack.state?.origin?.type === 'jail') {
    return (
      !/^\s*web_port:/m.test(stack.compose || '') &&
      !/^\s*-\s*["']?[\w${}.]+:\d{2,5}(?:\/tcp)?["']?\s*$/m.test(stack.compose || '')
    );
  }
  return stack.state?.origin?.type === 'catalog' && !/^\s*web_port:/m.test(stack.compose || '');
}

/** Allow only http: and https: URLs before rendering an external link or opening a window. */
export function safeHttpUrl(u: string | undefined | null): string {
  if (!u || typeof u !== 'string') return '';
  const trimmed = u.trim();
  if (!trimmed) return '';
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:' ? trimmed : '';
  } catch {
    return '';
  }
}

export function appUrl(stack: AppUrlStack | null, hostOverride = ''): string {
  if (!stack || noWebUI(stack)) return '';
  const c = stack.compose || '';
  // An address is only somewhere the BROWSER can go when the network puts the
  // container on a real segment. Every container has an address -- podman's
  // own bridge hands out 10.88/10.89, and so does a private network someone
  // made on purpose -- but those are NAT behind the host: reachable from the
  // host, not from here. Such stacks publish ports, so the host is the right
  // answer and the container's address is the wrong one. The daemon decides,
  // from the network's own definition; "is it attached" gets private
  // networks wrong.
  const attached = !!stack.ownAddress;
  // The daemon's answer, then a pinned address. Never the engine's own pick
  // (status.address): on a stack that is also on the bridge or a private
  // segment that is a 10.x address no browser reaches, and Open went there
  // twice (zensical, syncthing) whenever linkHost was momentarily empty.
  const ip = stack.linkHost || (attached ? (c.match(/ipv4_address:\s*([0-9.]+)/) || [])[1] : undefined);
  // Attached but address-less: the network gave it none, so there is no link
  // to offer -- the host would just time out. Say why instead (see noAddress).
  if (!ip && attached) return '';
  const host = ip || hostOverride.trim() || directHost();

  const env: Record<string, string> = {};
  for (const line of (stack.env || '').split('\n')) {
    const eq = line.indexOf('=');
    if (eq > 0) env[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
  }
  const resolve = (v: string) => expandVars(v, env);

  // x-fjord web hint -- derived from the image's cit config (the same
  // port + https flag dbuild tests against), so nothing is guessed. May be
  // a "${VAR}" reference resolved via .env. The only source for host-net
  // stacks, which publish nothing.
  const hinted = resolve((c.match(/web_port:\s*["']?([^\s"']+)/) || [])[1] || '');
  if (/^\d{2,5}$/.test(hinted)) {
    const scheme = /web_https:\s*true/.test(c) ? 'https' : 'http';
    // The hint is the HOST side ("${WEB_PORT}"). At the service's own address
    // only the container side listens: WEB_PORT=9000 with "9000:8181" linked
    // to :9000 while the app answered on 8181.
    // Host networking publishes nothing either: the mapping is parked, and
    // the app answers at this host on its own port.
    const own = ip ? containerSide(c, hinted, resolve) : parkedSide(c, hinted, resolve);
    return `${scheme}://${host}:${own}`;
  }

  // No hint: prefer the RUNNING container's actual published ports (from the
  // status API) -- the saved compose can be ahead of reality, since edits
  // only apply on a recreate. Scheme http: https is only ever hint-declared.
  // On a macvlan IP nothing is published (hostPort 0): the app answers on
  // its container port at that IP. Otherwise only real published ports count.
  let ports: string[] = (stack.status?.containers ?? [])
    .flatMap((ct) => ct.ports ?? [])
    .filter((p) => !p.protocol || p.protocol === 'tcp')
    .map((p) => String(ip ? p.containerPort || p.hostPort : p.hostPort))
    .filter((p) => p !== '0');

  // Fallback (stack stopped, or on its own address and publishing nothing):
  // the compose's ports list items, resolving ${VAR} from .env. Anchored to
  // "- host:container" lines so a MAC address (00:00) or an IP never reads
  // as a port. At the container's own address only the container side is
  // listening: notes' web on the LAN linked to :8001, its old host port.
  if (!ports.length) {
    ports = [...c.matchAll(/^\s*-\s*["']?([\w${}.]+):(\d{2,5})(?:\/(tcp|udp))?["']?\s*$/gm)]
      .filter((m) => !m[3] || m[3] === 'tcp')
      .map((m) => (ip ? m[2] : resolve(m[1])))
      .filter((h) => /^\d{2,5}$/.test(h));
  }
  // On its own address with no port anywhere (whoami: listens on 80, maps
  // nothing, declares no web port): the image's EXPOSE, else plain http.
  // Without this the header blamed the address the app is answering on.
  if (!ports.length && ip) {
    ports = (stack.status?.containers ?? []).flatMap((ct) => ct.exposed ?? []).map(String);
    if (!ports.length) return `http://${ip}`;
  }
  return ports.length ? `http://${host}:${ports[0]}` : '';
}

/**
 * Why Open shows the port it does, for an app on its own address: there the
 * app answers on its container port, while x-fjord web_port (what the
 * compose shows) is the port it would be published on at this host. Read
 * side by side, "Open 192.168.86.14:80" under "web_port: 8094" looked like a
 * contradiction. "" for an app behind the host, where the two agree.
 */
export function openHow(stack: AppUrlStack | null): string {
  if (!stack || noWebUI(stack)) return '';
  const c = stack.compose || '';
  const ip = stack.linkHost || (stack.ownAddress ? (c.match(/ipv4_address:\s*([0-9.]+)/) || [])[1] : undefined);
  if (!ip) return '';
  const env: Record<string, string> = {};
  for (const line of (stack.env || '').split('\n')) {
    const eq = line.indexOf('=');
    if (eq > 0) env[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
  }
  const resolve = (v: string) => expandVars(v, env);
  const hinted = resolve((c.match(/web_port:\s*["']?([^\s"']+)/) || [])[1] || '');
  if (!/^\d{2,5}$/.test(hinted)) return 'on its own address';
  const inside = containerSide(c, hinted, resolve);
  if (inside === hinted) return 'on its own address';
  return `on its own address: port ${inside} is the app's own; ${hinted} would be this host's`;
}

// containerSide maps a published host port to the container port it
// forwards to, from the compose's "HOST:CONTAINER" lines (ports: or the
// x-fjord-published ones parked there on a LAN address). Unmapped, the port
// is taken to be the app's own -- a host-network stack's hint.
// parkedSide is containerSide for the mappings set aside under
// x-fjord-published only: a port still under ports: is really published.
function parkedSide(compose: string, host: string, resolve: (v: string) => string): string {
  for (const block of compose.matchAll(/^\s*x-fjord-published:\s*\n((?:\s*-\s.*(?:\n|$))+)/gm)) {
    const side = containerSide(block[1], host, resolve);
    if (side !== host) return side;
  }
  return host;
}

function containerSide(compose: string, host: string, resolve: (v: string) => string): string {
  for (const m of compose.matchAll(/^\s*-\s*["']?([\w${}.]+):(\d{2,5})(?:\/tcp)?["']?\s*$/gm)) {
    if (resolve(m[1]) === host) return m[2];
  }
  return host;
}

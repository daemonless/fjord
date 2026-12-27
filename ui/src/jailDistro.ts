import { expandVars } from './expand';
import type { DistroID } from './distroPaths';

export type JailDistro = {
  id: DistroID;
  label: string;
  /** Official brand tint (also used as foreground in light theme). */
  color: string;
  /** Lifted brand foreground for dark theme readability. */
  darkFg: string;
  tag: string;
  subtitle: string;
};

type DistroMeta = { label: string; color: string; darkFg: string };

function metaFor(id: DistroID): DistroMeta {
  switch (id) {
    case 'freebsd':
      return { label: 'FreeBSD', color: '#ab2b28', darkFg: '#e24b47' };
    case 'fedora':
      return { label: 'Fedora', color: '#2962a4', darkFg: '#58a6e8' };
    case 'debian':
      return { label: 'Debian', color: '#a81d33', darkFg: '#eb4768' };
    case 'ubuntu':
      return { label: 'Ubuntu', color: '#b53a0f', darkFg: '#f26a3b' };
    case 'alpine':
      return { label: 'Alpine', color: '#0d597f', darkFg: '#42ace3' };
    case 'arch':
      return { label: 'Arch', color: '#0e6491', darkFg: '#3bb2ee' };
    case 'rocky':
      return { label: 'Rocky', color: '#08704d', darkFg: '#2dd49a' };
    case 'alma':
      return { label: 'AlmaLinux', color: '#0f4266', darkFg: '#4aa8e8' };
    case 'void':
      return { label: 'Void', color: '#35664b', darkFg: '#63b889' };
    case 'opensuse':
      return { label: 'openSUSE', color: '#3f6d10', darkFg: '#83cf2e' };
    case 'nixos':
      return { label: 'NixOS', color: '#3a5ca6', darkFg: '#779ce8' };
    case 'linux':
      return { label: 'Linux', color: '#7d5b00', darkFg: '#eab308' };
  }
}

const nativeFreeBSDReleaseRe = /^\d+\.\d+-(?:RELEASE|STABLE|CURRENT|RC\d+|BETA\d+)(?:-p\d+)?$/i;

function splitImageRef(image: string): { repo: string; tag: string; isNativeFreeBSD: boolean } {
  const trimmed = (image || '').trim();
  if (!trimmed) return { repo: '', tag: '', isNativeFreeBSD: false };
  const withoutDigest = trimmed.includes('@') ? trimmed.slice(0, trimmed.indexOf('@')) : trimmed;
  if (nativeFreeBSDReleaseRe.test(withoutDigest)) {
    return { repo: withoutDigest, tag: withoutDigest, isNativeFreeBSD: true };
  }
  const slash = withoutDigest.lastIndexOf('/');
  const colon = withoutDigest.lastIndexOf(':');
  if (colon > slash) {
    return {
      repo: withoutDigest.slice(0, colon),
      tag: withoutDigest.slice(colon + 1),
      isNativeFreeBSD: false,
    };
  }
  return { repo: withoutDigest, tag: 'latest', isNativeFreeBSD: false };
}

export function detectJailDistro(
  image: string,
  opts?: { hostOS?: string; linuxCompat?: boolean },
): JailDistro {
  const { repo, tag, isNativeFreeBSD } = splitImageRef(image);
  const low = repo.toLowerCase();
  const tagLow = tag.toLowerCase();
  const leaf = (low.split('/').pop() || low).trim();
  const tagSegs = new Set(tagLow.split(/[._-]+/).filter(Boolean));
  const repoSegs = new Set(low.split(/[/:._-]+/).filter(Boolean));

  let id: DistroID;
  if (
    isNativeFreeBSD ||
    low.includes('/freebsd/') ||
    leaf.startsWith('freebsd') ||
    leaf === 'base-core' ||
    leaf === 'base-rcd' ||
    leaf === 'base-exec' ||
    leaf === 'nginx-base' ||
    leaf === 'arr-base' ||
    leaf === 'arr-base-exec'
  ) {
    id = 'freebsd';
  } else if (low.includes('fedora') || low.includes('fedoraproject') || tagSegs.has('fedora')) {
    id = 'fedora';
  } else if (low.includes('debian') || tagSegs.has('debian')) {
    id = 'debian';
  } else if (low.includes('ubuntu') || tagSegs.has('ubuntu')) {
    id = 'ubuntu';
  } else if (low.includes('alpine') || tagSegs.has('alpine')) {
    id = 'alpine';
  } else if (leaf === 'arch' || low.includes('archlinux') || low.split('/').includes('arch') || tagSegs.has('archlinux')) {
    id = 'arch';
  } else if (low.includes('rocky') || tagSegs.has('rocky')) {
    id = 'rocky';
  } else if (low.includes('alma') || tagSegs.has('alma') || tagSegs.has('almalinux')) {
    id = 'alma';
  } else if (leaf === 'void' || low.includes('voidlinux') || low.includes('void-linux') || tagSegs.has('voidlinux')) {
    id = 'void';
  } else if (
    low.includes('opensuse') ||
    low.includes('tumbleweed') ||
    leaf === 'leap' ||
    tagSegs.has('opensuse') ||
    tagSegs.has('tumbleweed')
  ) {
    id = 'opensuse';
  } else if (low.includes('nixos') || leaf === 'nix' || repoSegs.has('nixos') || tagSegs.has('nixos')) {
    id = 'nixos';
  } else if (leaf === 'base' && !opts?.linuxCompat && opts?.hostOS !== 'linux') {
    id = 'freebsd';
  } else if (opts?.linuxCompat || opts?.hostOS === 'linux') {
    id = 'linux';
  } else {
    id = 'freebsd';
  }

  const meta = metaFor(id);
  const subtitle = tag ? `${meta.label} · ${tag}` : meta.label;
  return {
    id,
    label: meta.label,
    color: meta.color,
    darkFg: meta.darkFg,
    tag,
    subtitle,
  };
}

function firstComposeImage(compose: string): string {
  const m = (compose || '').match(/^\s*image:\s*["']?([^\s"'#]+)/m);
  return m ? m[1] : '';
}

function parseEnvMap(env: string): Record<string, string> {
  const vars: Record<string, string> = {};
  for (const line of (env || '').split('\n')) {
    const eq = line.indexOf('=');
    if (eq > 0) vars[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
  }
  return vars;
}

export function stackJailDistro(
  s: { compose?: string; env?: string; linuxCompat?: boolean },
  hostOS?: string,
): JailDistro {
  const img = expandVars(firstComposeImage(s.compose || ''), parseEnvMap(s.env || ''));
  return detectJailDistro(img, { hostOS, linuxCompat: s.linuxCompat });
}

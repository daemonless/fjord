export type JailNetItem = { name: string; driver?: string; private?: boolean };

export const BUILT_IN_JAIL_NETS = new Set(['bridge', 'host', 'none']);

export function filterAttachableNetworks(list: JailNetItem[]): JailNetItem[] {
  return list.filter((n) => !n.private && !BUILT_IN_JAIL_NETS.has(n.name) && n.name !== 'podman');
}

export function resolveNetworkAfterSwitch(opts: {
  engine: string;
  currentNetwork: string;
  availableNetworks: JailNetItem[];
  defaultFor: Record<string, string>;
  userPickedNet: boolean;
  isDirectorEngine: boolean;
}): { network: string; userPickedNet: boolean } {
  const { engine, currentNetwork, availableNetworks, defaultFor, isDirectorEngine } = opts;
  let { userPickedNet } = opts;

  const isAllowed = (net: string): boolean => {
    if (!net) return false;
    if (BUILT_IN_JAIL_NETS.has(net)) {
      if (isDirectorEngine && (net === 'host' || net === 'none')) return false;
      return true;
    }
    return availableNetworks.some((n) => n.name === net);
  };

  if (userPickedNet) {
    if (isAllowed(currentNetwork)) {
      return { network: currentNetwork, userPickedNet: true };
    }
    userPickedNet = false;
  }

  const want = defaultFor[engine] || '';
  if (want && isAllowed(want)) {
    return { network: want, userPickedNet };
  }
  return { network: 'bridge', userPickedNet };
}

export type EngineNetworkSyncState = {
  loadedNetsFor: string;
  lastSyncedHostNets: JailNetItem[] | null;
  networks: JailNetItem[];
  network: string;
  userPickedNet: boolean;
};

/**
 * Decides how to refresh the engine's attachable networks when effectiveEngine,
 * activeDefaultEngine, or hostNetworks changes. Tracks loadedNetsFor for BOTH
 * default and non-default engines so switching podman -> appjail -> podman
 * always reloads the right engine's networks and resets network selection.
 */
export function planEngineNetworkSync(
  state: Pick<EngineNetworkSyncState, 'loadedNetsFor' | 'lastSyncedHostNets'>,
  engine: string,
  defaultEngine: string,
  hostNetworks: JailNetItem[],
):
  | { action: 'noop' }
  | { action: 'use-host'; networks: JailNetItem[] }
  | { action: 'fetch'; engine: string } {
  if (!engine) return { action: 'noop' };
  const isDefault = engine === defaultEngine;
  const hostNetsChanged = isDefault && hostNetworks !== state.lastSyncedHostNets && hostNetworks.length > 0;
  if (state.loadedNetsFor === engine && !hostNetsChanged) {
    return { action: 'noop' };
  }
  if (isDefault && hostNetworks.length > 0) {
    return { action: 'use-host', networks: filterAttachableNetworks(hostNetworks) };
  }
  return { action: 'fetch', engine };
}

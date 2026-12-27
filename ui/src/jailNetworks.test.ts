import { describe, it, expect } from 'vitest';
import {
  filterAttachableNetworks,
  planEngineNetworkSync,
  resolveNetworkAfterSwitch,
  type EngineNetworkSyncState,
  type JailNetItem,
} from './jailNetworks';

describe('jailNetworks engine switching (B3-5)', () => {
  const podmanHostNets: JailNetItem[] = [
    { name: 'podman', driver: 'bridge' },
    { name: 'lan0', driver: 'macvlan' },
    { name: 'fjord_priv', private: true },
  ];
  const appjailNets: JailNetItem[] = [
    { name: 'ajnet', driver: 'virtualnet' },
  ];
  const defaults = { podman: 'lan0', appjail: 'ajnet' };

  function stepSwitch(
    state: EngineNetworkSyncState,
    engine: string,
    defaultEngine: string,
    hostNets: JailNetItem[],
    fetchedByEngine: Record<string, JailNetItem[]>,
    isDirectorEngine: boolean,
  ): EngineNetworkSyncState {
    const plan = planEngineNetworkSync(state, engine, defaultEngine, hostNets);
    if (plan.action === 'noop') return state;

    const nextNets =
      plan.action === 'use-host'
        ? plan.networks
        : filterAttachableNetworks(fetchedByEngine[plan.engine] ?? []);
    const nextHostRef = plan.action === 'use-host' ? hostNets : state.lastSyncedHostNets;
    const resolved = resolveNetworkAfterSwitch({
      engine,
      currentNetwork: state.network,
      availableNetworks: nextNets,
      defaultFor: defaults,
      userPickedNet: state.userPickedNet,
      isDirectorEngine,
    });
    return {
      loadedNetsFor: engine,
      lastSyncedHostNets: nextHostRef,
      networks: nextNets,
      network: resolved.network,
      userPickedNet: resolved.userPickedNet,
    };
  }

  it('switches podman -> appjail -> podman -> appjail cleanly and updates networks each time', () => {
    let state: EngineNetworkSyncState = {
      loadedNetsFor: '',
      lastSyncedHostNets: null,
      networks: [],
      network: 'bridge',
      userPickedNet: false,
    };

    // 1. Initial load on default engine (podman) uses hostNetworks and tracks loadedNetsFor.
    state = stepSwitch(state, 'podman', 'podman', podmanHostNets, { appjail: appjailNets }, false);
    expect(state.loadedNetsFor).toBe('podman');
    expect(state.networks.map((n) => n.name)).toEqual(['lan0']);
    expect(state.network).toBe('lan0');

    // 2. Selecting native FreeBSD release switches effectiveEngine to appjail.
    state = stepSwitch(state, 'appjail', 'podman', podmanHostNets, { appjail: appjailNets }, true);
    expect(state.loadedNetsFor).toBe('appjail');
    expect(state.networks.map((n) => n.name)).toEqual(['ajnet']);
    expect(state.network).toBe('ajnet');

    // 3. Selecting an OCI base switches back to podman (default engine): MUST reload podman nets, not keep ajnet.
    state = stepSwitch(state, 'podman', 'podman', podmanHostNets, { appjail: appjailNets }, false);
    expect(state.loadedNetsFor).toBe('podman');
    expect(state.networks.map((n) => n.name)).toEqual(['lan0']);
    expect(state.network).toBe('lan0');

    // 4. Switching back to appjail a second time still works (loadedNetsFor was updated to podman).
    state = stepSwitch(state, 'appjail', 'podman', podmanHostNets, { appjail: appjailNets }, true);
    expect(state.loadedNetsFor).toBe('appjail');
    expect(state.networks.map((n) => n.name)).toEqual(['ajnet']);
    expect(state.network).toBe('ajnet');
  });

  it('resets userPickedNet when the previously chosen network does not exist on the new engine', () => {
    let state: EngineNetworkSyncState = {
      loadedNetsFor: 'podman',
      lastSyncedHostNets: podmanHostNets,
      networks: filterAttachableNetworks(podmanHostNets),
      network: 'lan0',
      userPickedNet: true,
    };

    state = stepSwitch(state, 'appjail', 'podman', podmanHostNets, { appjail: appjailNets }, true);
    expect(state.network).toBe('ajnet');
    expect(state.userPickedNet).toBe(false);
  });

  it('resets host/none choice when switching to a director engine and keeps valid bridge choice', () => {
    const resHost = resolveNetworkAfterSwitch({
      engine: 'appjail',
      currentNetwork: 'host',
      availableNetworks: appjailNets,
      defaultFor: { appjail: 'ajnet' },
      userPickedNet: true,
      isDirectorEngine: true,
    });
    expect(resHost).toEqual({ network: 'ajnet', userPickedNet: false });

    const resBridge = resolveNetworkAfterSwitch({
      engine: 'appjail',
      currentNetwork: 'bridge',
      availableNetworks: appjailNets,
      defaultFor: { appjail: 'ajnet' },
      userPickedNet: true,
      isDirectorEngine: true,
    });
    expect(resBridge).toEqual({ network: 'bridge', userPickedNet: true });
  });

  it('re-syncs default engine once async hostNetworks arrive', () => {
    let state: EngineNetworkSyncState = {
      loadedNetsFor: '',
      lastSyncedHostNets: null,
      networks: [],
      network: 'bridge',
      userPickedNet: false,
    };

    // Initially hostNetworks is empty -> fetches podman networks (returns empty).
    state = stepSwitch(state, 'podman', 'podman', [], { podman: [] }, false);
    expect(state.loadedNetsFor).toBe('podman');
    expect(state.networks).toEqual([]);
    expect(state.network).toBe('bridge');

    // Parent passes populated hostNetworks -> plan switches from noop to use-host.
    state = stepSwitch(state, 'podman', 'podman', podmanHostNets, { podman: [] }, false);
    expect(state.networks.map((n) => n.name)).toEqual(['lan0']);
    expect(state.network).toBe('lan0');
  });
});

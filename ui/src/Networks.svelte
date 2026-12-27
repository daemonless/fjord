<script lang="ts">
  import { joinable } from './planSeed';
  import { createEventDispatcher, onMount } from 'svelte';
  import Icon from './Icon.svelte';
  import Spinner from './Spinner.svelte';
  import EmptyState from './EmptyState.svelte';
  import { toast } from './toast';
  import FixSnippet from './FixSnippet.svelte';
  import PublishedPorts, { type PortRow } from './PublishedPorts.svelte';

  const dispatch = createEventDispatcher<{ selectStack: string; openChecks: string }>();

  let activeTab: 'networks' | 'ports' = 'networks';
  let ports: PortRow[] = [];
  let portsLoading = false;

  async function loadPorts() {
    portsLoading = true;
    try {
      const r = await fetch('/api/ports');
      if (r.ok) ports = await r.json();
    } catch {
      // keep last known rows on transient error
    } finally {
      portsLoading = false;
    }
  }

  function selectTab(tab: 'networks' | 'ports') {
    activeTab = tab;
    if (tab === 'ports') loadPorts();
  }

  type NetworkUser = {
    stack?: string;
    displayName?: string;
    container?: string;
    ip?: string;
    ip6?: string;
    pinned?: boolean;
    running?: boolean;
  };
  type Network = {
    name: string;
    driver: string;
    subnet?: string;
    gateway?: string;
    subnet6?: string;
    gateway6?: string;
    rangeStart?: string;
    rangeEnd?: string;
    mtu?: number;
    editable?: 'full' | 'safe' | 'locked' | '';
    usedBy?: string[];
    users?: NetworkUser[];
    problem?: string;
    remake?: boolean;
    engines?: string[];
    addressSource?: string;
    bridge?: string;
    private?: boolean;
    ownedBy?: string;
    leftover?: boolean;
    wireWarning?: string;
  };
  // A kind is the engine's own declaration of what it can create and which
  // fields that shape uses -- the form is built from this rather than from
  // anything the UI knows about a specific runtime.
  type Kind = {
    id: string;
    label: string;
    help?: string;
    parentLabel?: string;
    noStatic?: boolean;
    parentSetups?: Setup[];
    parentInterfaces?: { name: string; detail?: string; uplink?: boolean }[];
    needsGateway?: boolean;
    engine?: string;   // which backend makes this kind
    engines?: string[]; // every backend that can
    shared?: boolean;   // result belongs to the host, so any engine can attach
    supportsDhcp?: boolean;
    addressNote?: string;   // where addresses come from when DHCP is not offered
    addressNoteCheck?: string; // optional doctor check ID linking to System > Checks
    supportsMtu?: boolean;
    supportsRange?: boolean;
    supportsDescription?: boolean;
  };
  type Setup = {
    id: string;
    label: string;
    snippet: string;
    note?: string;
    inputs?: string[];   // "interface", "vlan" -- what the user may change
    interface?: string;
    vlan?: string;
  };
  type Parent = {
    name: string;
    inUse?: boolean;
    subnet?: string;   // what the host already knows about this segment
    gateway?: string;
    hostIp?: string;
  };

  let networks: Network[] = [];
  let kinds: Kind[] = [];
  // Why creating is unavailable, when it is -- an absent button with no
  // explanation is its own kind of confusing.
  let kindsNote = '';
  // Whether this engine can delete a network at all.
  let canRemove = true;
  let parents: Parent[] = [];
  let loading = true;
  let error = '';

  // Four independent requests that were made one after another, with the page
  // showing a spinner until the last one landed -- so the wait was their sum
  // rather than the slowest of them. They are started together now, and the
  // list stops waiting on the three it does not need: kinds and parents only
  // decide whether creating is offered, and the default only decorates a row.
  async function load() {
    loading = true;
    error = '';
    const host = refreshHost();
    const dflt = fetch('/api/settings/network')
      .then((r) => (r.ok ? r.json() : null))
      .catch(() => null);
    const portsReq = loadPorts();
    try {
      const res = await fetch('/api/networks');
      if (!res.ok) throw new Error(await res.text());
      networks = await res.json();
    } catch (e: any) {
      error = e.message || 'Failed to load networks';
    } finally {
      loading = false;
    }
    // Advisory: a failure here disables creating but must not hide, or delay,
    // the networks that already exist.
    await host;
    await portsReq;
    const d = await dflt;
    defaultFor = d?.forEngine ?? {};
  }

  // What the host looks like right now: which bridges exist, and what the
  // setup snippets should suggest next. Re-read whenever the create dialog
  // opens -- it tells the user to go make a bridge and come back, so the
  // answer is expected to have changed since the page loaded.
  async function refreshHost() {
    const [k, p] = await Promise.all([
      fetch('/api/networks/kinds').then((r) => (r.ok ? r.json() : null)).catch(() => null),
      // Unscoped on purpose: a bridge is the HOST's, and both engines answer
      // from the same place. Naming podman here meant the list came back empty
      // the moment podman was turned off in Plugins -- so a host with a bridge
      // sitting right there was told it had none, while the setup snippet
      // below it offered to create "lanbridge2" because it could see the one
      // that already existed.
      fetch('/api/networks/parents').then((r) => (r.ok ? r.json() : [])).catch(() => []),
    ]);
    kinds = k?.kinds ?? [];
    kindsNote = k?.note ?? '';
    canRemove = k?.canRemove ?? true;
    parents = p;
  }

  onMount(load);

  // Deleting goes to the engine that owns the network: a LAN network belongs
  // to podman (it is a conflist), a private one to appjail.
  function engineOf(name: string): string {
    const n = networks.find((x) => x.name === name);
    return n?.engines?.[0] ?? '';
  }

  // ---- create ----
  let creating = false;
  let submitting = false;
  let createError = '';
  let modalPrevFocus: HTMLElement | null = null;

  function captureModalFocus() {
    if (typeof document !== 'undefined') {
      modalPrevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    }
  }

  function restoreModalFocus() {
    const target = modalPrevFocus;
    modalPrevFocus = null;
    if (target?.isConnected) target.focus();
  }

  function closeCreate() {
    creating = false;
    restoreModalFocus();
  }

  function closeEdit() {
    editingNet = null;
    restoreModalFocus();
  }

  function onNetworksKeydown(e: KeyboardEvent) {
    if (e.key !== 'Escape' || e.defaultPrevented) return;
    if (editingNet && !editSaving) {
      e.preventDefault();
      closeEdit();
    } else if (creating && !submitting) {
      e.preventDefault();
      closeCreate();
    }
  }
  let kindID = '';
  let form = { name: '', parent: '', subnet: '', gateway: '', subnet6: '', gateway6: '', mtu: '', rangeStart: '', rangeEnd: '', description: '' };
  // "dhcp" = the segment's own DHCP server allocates; "pool" = a range set
  // aside in the conflist, which podman's host-local IPAM allocates from and
  // appjail cannot draw from at all. Not fjord: it writes the range and never
  // touches it again.
  let addressSource: 'dhcp' | 'pool' | 'static' = 'dhcp';
  // Which engine this network is for. One control, one meaning, in one place
  // on both tabs -- it used to be "Created by" near the top of one tab and
  // "For" near the bottom of the other, so the same question looked like two
  // unrelated settings and the fields moved when you switched tabs.
  //
  // What it MEANS differs by kind, and that is the kind's business, not the
  // control's: a private network really is one engine's own object, so only
  // one engine can be chosen; an epair network is a host bridge both engines
  // can attach to, so "both" is offered and is the default.
  let forEngine = '';
  // Both address sources are offered for every engine. A range once looked
  // like podman's alone -- appjail cannot ask host-local to allocate from it
  // -- but that only means a jail needs its address typed in, which is said
  // under the choice. Hiding it took DHCP with it, since both buttons live in
  // one control, and left the appjail tab with no address choice at all.
  let advanced = false;
  // The bridge-setup help, available whether or not a bridge already exists.
  let showSetup = false;
  // A working copy of the kind's setups: the host guesses the NIC and the VLAN
  // id, the user corrects them, and the backend re-renders that one snippet.
  let setups: Setup[] = [];
  let setupBusy = '';
  let rechecking = false;
  // What new installs start on, per engine. There is no shared value: a
  // network can belong to one engine, so a single default could name one the
  // other cannot attach to -- and the page then had to decide, per row,
  // which of the two a "Default" button meant.
  let defaultFor: Record<string, string> = {};
  // The three states a stack can be in with no network of its own, in podman's
  // words: "bridge" is its NAT bridge, "host" is this host's own stack, "none"
  // is no network at all. Listed here because they are as real a choice as any
  // network the host defines -- and as valid a default for new installs.
  const BUILT_IN: { name: string; detail: string; not?: string[] }[] = [
    {
      name: 'bridge',
      // Not podman's: every engine has one. podman's is the network it calls
      // "podman", appjail's is its NAT virtualnet -- the same deal either way,
      // and naming one engine made it read as unavailable on the other.
      detail: "The engine's own bridge: a private address behind NAT, reached on the ports it publishes on this host.",
    },
    {
      name: 'host',
      // podman's --network=host; appjail's alias + ip4_inherit + ip6_inherit.
      detail: "This host's own stack: no address and no port mapping of its own, so it binds host ports directly.",
    },
    {
      name: 'none',
      detail: 'No network at all: nothing in and nothing out.',
    },
  ];
  // Every engine that can create networks here, from the kinds they offered.
  $: allEngines = [...new Set(kinds.flatMap((k) => k.engines ?? (k.engine ? [k.engine] : [])))];
  // Reactive, not a const: visibleBuiltIn below is computed from this, and a
  // const closure hid that it reads allEngines. So the row list was decided at
  // first render -- before /api/networks/kinds had answered and allEngines was
  // still empty -- and never recomputed, because the only reactive thing it
  // referenced settled on the value it already had. host and none vanished
  // from the page and only bridge survived, on the strength of being default.
  $: enginesFor = (b: { not?: string[] }) => allEngines.filter((e) => !(b.not ?? []).includes(e));
  // With one engine every row would say the same word, which is noise rather
  // than information. The column earns its place only when there is a choice.
  $: showEngines = allEngines.length > 1;
  // And a built-in no engine here can use is not a row worth showing: it is
  // not "unavailable", it is simply not a thing you can pick.
  $: visibleBuiltIn = BUILT_IN.filter((b) => enginesFor(b).length > 0);

  // Networks nothing on the LAN can reach. They go behind a disclosure rather
  // than pushing the real ones down -- one per multi-service stack adds up
  // fast -- but they are not all the same thing, and saying "made by a stack"
  // over all of them was wrong about appjail's own ajnet, which no stack made
  // and which every jail can use.
  //
  //   ownedBy   fjord made this FOR one stack, to hold its database
  //   leftover  fjord made it for a stack that is gone; nothing needs it
  //   engine    the engine's own default NAT, shared by everything on it
  const stackOwned = (n: Network) => !!n.ownedBy;
  const leftover = (n: Network) => !stackOwned(n) && !!n.leftover;
  const engineOwned = (n: Network) => !stackOwned(n) && !leftover(n) && n.addressSource === 'engine';
  const isPrivateNet = (n: Network) => stackOwned(n) || leftover(n) || engineOwned(n);
  $: lanNets = networks.filter((n) => !isPrivateNet(n));
  $: privateNets = networks.filter(isPrivateNet);
  // What the disclosure says it is hiding, without claiming a stack made any
  // of it unless one did.
  $: privateSummary = (() => {
    const owned = privateNets.filter(stackOwned).length;
    const left = privateNets.filter(leftover).length;
    const engine = privateNets.length - owned - left;
    const bits: string[] = [];
    if (owned) bits.push(`${owned} made by a stack`);
    if (left) bits.push(`${left} left over from a deleted stack`);
    if (engine) bits.push(`${engine} the engine's own`);
    return bits.join(', ');
  })();
  // Whose it is, per row.
  const privateWhose = (n: Network) =>
    stackOwned(n)
      ? `made by ${n.ownedBy}`
      : leftover(n)
        ? 'left over from a deleted stack; nothing needs it, safe to delete'
        : "the engine's own default network";
  let showPrivate = false;

  // How a network hands out addresses, in the words the form uses. Read from
  // what the daemon reports -- "no subnet means DHCP" was the old tell and
  // stopped being true when DHCP networks began recording their segment.
  /** The v6 segment, said next to the v4 one rather than instead of it. */
  const segment6 = (n: { subnet6?: string }) => n.subnet6 || '';
  const allocLabel = (n: { addressSource?: string; subnet?: string }) =>
    n.addressSource === 'dhcp'
      ? n.subnet ? `DHCP · ${n.subnet}` : 'DHCP'
      : n.addressSource === 'static'
        ? n.subnet ? `static · ${n.subnet}` : 'static'
        : n.subnet || '';

  // What one engine may be defaulted to: the built-ins it can take, then the
  // networks that list it. A default it cannot attach to is not an option,
  // which is the whole reason these are per engine.
  $: isDefaultMissing = (e: string) => {
    const cur = defaultFor[e];
    if (!cur) return false;
    const validBuiltIn = visibleBuiltIn.filter((b) => enginesFor(b).includes(e)).some((b) => b.name === cur);
    const validNet = joinable(networks).some((n) => !n.problem && (n.engines ?? []).includes(e) && n.name === cur);
    return !validBuiltIn && !validNet;
  };

  $: defaultChoices = (e: string) => {
    const out = [
      ...visibleBuiltIn.filter((b) => enginesFor(b).includes(e)).map((b) => b.name),
      // What the install picker offers: a stack's own private segment holds
      // its parts and is not somewhere to put an app.
      ...joinable(networks)
        .filter((n) => !n.problem && (n.engines ?? []).includes(e))
        .map((n) => n.name),
    ];
    // Whatever is stored stays listed even when it no longer qualifies -- a
    // select whose value matches no option renders the first one instead, and
    // then the page is showing a default that is not the one in the file.
    const cur = defaultFor[e];
    if (cur && !out.includes(cur)) out.push(cur);
    return out;
  };

  // One engine, one value. No cross-row state to reconcile and no way to
  // express two defaults for the same engine, which a per-row toggle could.
  async function setDefault(engine: string, name: string) {
    const was = defaultFor[engine] ?? '';
    defaultFor = { ...defaultFor, [engine]: name };
    const r = await fetch('/api/settings/network', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ network: name, engine }),
    });
    if (!r.ok) {
      defaultFor = { ...defaultFor, [engine]: was };
      toast((await r.text()).trim(), { kind: 'error' });
      return;
    }
    toast(`New installs on ${engine} will use ${name}`, { kind: 'success' });
  }

  // The user runs the commands in another window; nothing tells fjord when
  // they are done, so give them a way to say so without losing the dialog.
  // The host knows every network already defined and every address on every
  // interface; the operator inventing a range is being asked to remember all
  // of it. So ask the host.
  let suggesting = false;
  async function suggestSubnet() {
    suggesting = true;
    try {
      const q = kind?.engine ? '?engine=' + encodeURIComponent(forEngine || kind.engine) : '';
      const r = await fetch(`/api/networks/suggest${q}`);
      if (!r.ok) throw new Error((await r.text()).trim());
      form.subnet = (await r.json()).subnet ?? '';
      if (kind?.needsGateway) guessGateway();
    } catch (e) {
      toast(`${e}`, { kind: 'error' });
    } finally {
      suggesting = false;
    }
  }

  async function recheck() {
    rechecking = true;
    try {
      await refreshHost();
      if (parents.length) {
        showSetup = false;
        toast(`Found ${parents.length} ${parents.length === 1 ? 'bridge' : 'bridges'}`, { kind: 'success' });
      } else {
        toast('Still no bridge on this host', { kind: 'error' });
      }
    } finally {
      rechecking = false;
    }
  }
  $: if (kind) setups = (kind.parentSetups || []).map((x) => ({ ...x }));

  async function rerenderSetup(i: number, patch: Partial<Setup>) {
    const cur = { ...setups[i], ...patch };
    setups[i] = cur;
    setupBusy = cur.id;
    try {
      const q = new URLSearchParams({ kind: kind.id, nic: cur.interface || '', vlan: cur.vlan || '' });
      if (kind.engine) q.set('engine', kind.engine);
      const r = await fetch(`/api/networks/setup?${q}`);
      if (!r.ok) throw new Error((await r.text()).trim());
      setups[i] = await r.json();
      setups = setups;
    } catch (e) {
      toast(`${e}`, { kind: 'error' });
    } finally {
      setupBusy = '';
    }
  }

  // What this host can actually do, said once at the foot of the dialog. Built
  // from the same payload the form is built from, so it cannot drift from it
  // -- no engine is claimed "ready" on the strength of anything but the kinds
  // that engine just offered.
  $: engineSummary = [
    ...kinds
      .reduce((by, k) => {
        for (const e of k.engines?.length ? k.engines : k.engine ? [k.engine] : []) {
          by.set(e, [...(by.get(e) ?? []), k.label]);
        }
        return by;
      }, new Map<string, string[]>())
      .entries(),
  ].map(([engine, labels]) => `${engine} can create ${labels.join(' and ')} networks here`);

  $: kind = kinds.find((k) => k.id === kindID) || kinds[0];

  // Which engine will own the network. Only asked for a kind whose result
  // belongs to the engine rather than to the host: podman's private network is
  // a CNI bridge and appjail's is a virtualnet, and neither can attach to the
  // other's -- so the answer cannot be inferred from the default engine, which
  // is what it used to fall out of.
  // Shared kinds may be for either engine ("" = both); an engine-owned kind
  // must name one.
  $: engineOptions = kind?.shared ? [...allEngines, ''] : (kind?.engines ?? []);
  $: if (kind) {
    forEngine = engineOptions.includes(forEngine) ? forEngine : kind.shared ? '' : (kind.engine ?? '');
  }
  // Keep it meaningful for whatever kind is selected. It is seeded from
  // kinds[0] before the user has chosen anything, so a kind with no DHCP was
  // inheriting "dhcp" from the LAN kind next to it -- which then decided both
  // what the form said and what the request carried.
  $: if (kind && !kind.supportsDhcp && addressSource === 'dhcp') addressSource = 'pool';
  $: needsParent = !!kind?.parentLabel;
  const article = (w?: string) => (/^[aeiou]/i.test(w ?? '') ? 'an' : 'a');
  $: isPrivate = kind?.id === 'nat';
  // A LAN network has nowhere to attach without a bridge; say so rather than
  // letting someone fill in a form that cannot succeed.
  $: blocked = needsParent && parents.length === 0;
  // How many networks already hang off a bridge. A bridge is a wire, and a
  // wire carries as many networks as you like -- one taking DHCP leases and
  // one for addresses you assign by hand is an ordinary pair. So this is a
  // count to show, not a reason to stop.
  $: netsOn = (bridge: string) => networks.filter((n) => n.bridge === bridge).length;

  async function openCreate() {
    captureModalFocus();
    form = { name: '', parent: '', subnet: '', gateway: '', subnet6: '', gateway6: '', mtu: '', rangeStart: '', rangeEnd: '', description: '' };
    filled = { subnet: '', gateway: '' };
    forEngine = '';
    advanced = false;
    createError = '';
    // One allocator beats two on the same wire, so DHCP leads where the
    // plugin can do it. A pool is the fallback, not the default.
    const seed = () => {
      kindID = kinds[0]?.id || '';
      addressSource = kinds[0]?.supportsDhcp ? 'dhcp' : 'pool';
    };
    // Seeded BEFORE the refresh: the dialog is live while it runs, and seeding
    // after it threw away a Range or Static picked in the meantime.
    seed();
    creating = true;
    await refreshHost();
    if (!kinds.some((k) => k.id === kindID)) seed();
    // Offered when there is no bridge at all. It used to open whenever every
    // bridge already had a network, which told an operator to build a second
    // wire when all they wanted was a second network on the first one.
    showSetup = parents.length === 0;
  }

  // Offer the usual .1 for a /24 so the common case is one less field to fill.
  function guessGateway() {
    const m = form.subnet.match(/^(\d+\.\d+\.\d+)\.\d+\/\d+$/);
    if (m && !form.gateway) form.gateway = m[1] + '.1';
  }

  $: chosenParent = parents.find((p) => p.name === form.parent);

  // What applyParent last put in these fields. A segment is a fact about the
  // PARENT, so it has to follow the parent -- but only the value we filled in
  // may be replaced, never one the operator typed.
  let filled = { subnet: '', gateway: '' };

  // Picking a parent fills in what the host already knows: the segment's
  // subnet and gateway, a name following the bridge, and a default range.
  // A sentinel option in the dropdown: choosing it opens the setup help
  // rather than selecting a parent. The dropdown is where someone looks when
  // it does not list what they need, so the way out belongs there.
  const NEW_PARENT = '__new__';

  function onParentChange() {
    if (form.parent === NEW_PARENT) {
      form.parent = '';
      showSetup = true;
      return;
    }
    applyParent();
    // Looked up here: chosenParent is reactive and has not caught up with the
    // selection yet inside this handler.
    const p = parents.find((x) => x.name === form.parent);
    if (p && !p.subnet) askWire(p.name);
  }

  // What a bridge's wire said when asked, for bridges the host holds no address
  // on. Without it the form showed an example subnet, the operator typed one,
  // and a network claiming 192.168.86.0/24 went onto a VLAN 4 wire.
  let wire: Record<string, { subnet?: string; gateway?: string; asking?: boolean; reason?: string }> = {};
  async function askWire(bridge: string) {
    if (!bridge || wire[bridge]) return;
    wire = { ...wire, [bridge]: { asking: true } };
    try {
      const r = await fetch('/api/networks/probe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ parent: bridge }),
      });
      const j = r.ok ? await r.json() : { found: false, reason: (await r.text()).trim() };
      wire = { ...wire, [bridge]: j.found ? { subnet: j.subnet, gateway: j.gateway } : { reason: j.reason || 'no answer' } };
    } catch (e: any) {
      wire = { ...wire, [bridge]: { reason: e?.message || 'no answer' } };
    }
    if (form.parent === bridge) applyParent();
  }
  // The segment the chosen bridge is on, and who said so.
  $: knownWire = chosenParent?.subnet
    ? { subnet: chosenParent.subnet, from: 'this host' }
    : wire[form.parent]?.subnet
      ? { subnet: wire[form.parent].subnet as string, from: `${form.parent}'s DHCP server` }
      : null;
  // Whether subnet's base address is outside the wire's segment.
  function offWire(sub: string, onWire: string): boolean {
    const parse = (c: string) => {
      const m = c.trim().match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)\/(\d+)$/);
      if (!m) return null;
      const ip = ((+m[1] << 24) >>> 0) + (+m[2] << 16) + (+m[3] << 8) + +m[4];
      const bits = +m[5];
      return { ip, mask: bits === 0 ? 0 : (~0 << (32 - bits)) >>> 0 };
    };
    const a = parse(sub);
    const w = parse(onWire);
    if (!a || !w) return false;
    return ((a.ip & w.mask) >>> 0) !== ((w.ip & w.mask) >>> 0);
  }

  function applyParent() {
    // Not chosenParent: called from the bridge's change handler, where the
    // reactive value still names the previous bridge.
    const p = parents.find((x) => x.name === form.parent);
    if (!p) return;
    if (!form.name.trim()) {
      const base = p.name.replace(/bridge$/, '') || p.name;
      let n = base;
      for (let i = 2; networks.some((x) => x.name === n); i++) n = base + i;
      form.name = n;
    }
    // The segment is filled in whichever way addresses are allocated. On a
    // range it is the pool; on DHCP it is only a record of what the wire is --
    // and that record is what lets a stack be pinned to a fixed address there
    // later, so leaving it blank is not "not needed", it is a capability
    // quietly dropped. defaultRange stays pool-only: a range is a pool.
    // Replaced, not just filled: picking a second bridge used to leave the
    // first one's segment sitting there. On DHCP that field lives under
    // Advanced, so the stale value was invisible -- and it went into the
    // conflist as the segment of a bridge it had nothing to do with. A parent
    // the host cannot see a segment for clears it back to empty, which is the
    // honest answer and the one the form then asks about.
    if (form.subnet.trim() === filled.subnet) {
      form.subnet = p.subnet || wire[p.name]?.subnet || '';
      filled.subnet = form.subnet;
    }
    if (form.gateway.trim() === filled.gateway) {
      form.gateway = p.gateway || wire[p.name]?.gateway || '';
      filled.gateway = form.gateway;
    }
    defaultRange();
  }

  // A blank range means host-local may hand out the WHOLE subnet, on a segment
  // where a DHCP server is usually leasing from the same pool -- a duplicate
  // address that surfaces days later. Default to a slice near the top instead,
  // so the safe choice is the one you get by doing nothing.
  function defaultRange() {
    if (addressSource !== 'pool' || !kind?.supportsRange) return;
    if (form.rangeStart.trim() || form.rangeEnd.trim()) return;
    const m = form.subnet.trim().match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)\/(\d+)$/);
    if (!m) return;
    const prefix = +m[5];
    const size = 2 ** (32 - prefix);
    if (size < 64) return; // too small to carve a range out of
    const base = ((+m[1] << 24) >>> 0) + (+m[2] << 16) + (+m[3] << 8) + +m[4];
    const end = base + size - 1 - 5; // stay clear of the broadcast address
    const start = end - 50;
    const fmt = (n: number) => [24, 16, 8, 0].map((sh) => (n >>> sh) & 255).join('.');
    form.rangeStart = fmt(start);
    form.rangeEnd = fmt(end);
  }

  $: nameTaken = !!form.name.trim() && networks.some((n) => n.name === form.name.trim());
  // DHCP is the one source that needs no segment from us -- the server on the
  // wire supplies it. Everything else allocates, and cannot without one.
  $: needsSubnet = isPrivate || addressSource !== 'dhcp';
  $: canSubmit = form.name.trim() && !nameTaken && (!needsParent || form.parent) &&
    (!needsSubnet || !!form.subnet.trim()) &&
    !(knownWire && form.subnet.trim() && offWire(form.subnet, knownWire.subnet));
  // A required field cannot hide: Subnet is in the form itself, not in
  // Advanced (which holds only optional fields and starts closed).
  // Said on the button too, for the moment before Advanced is noticed.
  $: createBlockedBy = !form.name.trim()
    ? 'Name this network'
    : nameTaken
      ? `A network named ${form.name.trim()} already exists`
      : needsParent && !form.parent
        ? kind.parentLabel?.toLowerCase() === 'interface'
          ? 'Pick an interface'
          : 'Pick a bridge'
        : needsSubnet && !form.subnet.trim()
          ? 'This network allocates its own addresses -- give it a subnet'
          : knownWire && form.subnet.trim() && offWire(form.subnet, knownWire.subnet)
            ? `${form.parent} is on ${knownWire.subnet} (${knownWire.from} says so) -- ${form.subnet.trim()} is not on that wire`
            : '';

  async function submitCreate() {
    if (!canSubmit) return;
    submitting = true;
    createError = '';
    const body: any = { name: form.name.trim(), kind: kind?.id, addressSource };
    if (forEngine) body.for = forEngine;
    // "both" (empty) has no owner to name: either engine writes the same
    // conflist, so the request goes to whichever offered the kind.
    const owner = forEngine || kind?.engine || '';
    const eng = owner ? '?engine=' + encodeURIComponent(owner) : '';
    if (needsParent) body.parent = form.parent;
    if (isPrivate || addressSource === 'pool' || addressSource === 'static') {
      body.subnet = form.subnet.trim();
      if (kind?.needsGateway) body.gateway = form.gateway.trim();
    } else if (addressSource === 'dhcp') {
      // Record the segment even though DHCP allocates on it. Nothing here
      // allocates from it -- it is what lets a stack be given a fixed address
      // later, since appjail configures the interface itself and needs the
      // prefix length. Declining to write it down is what made a fixed
      // address work on a range network and not on this one, on the same
      // wire, by the same mechanism.
      if (form.subnet.trim()) body.subnet = form.subnet.trim();
      if (form.gateway.trim()) body.gateway = form.gateway.trim();
    }
    // The v6 half is independent of the v4 one and belongs only to a network
    // that allocates: a DHCP network's addresses come from the CNI dhcp
    // plugin, which is IPv4-only, so its v6 would have to be SLAAC and the
    // epair plugin does not do that. The daemon refuses it; the form does not
    // offer it.
    if ((addressSource === 'pool' || addressSource === 'static') && !isPrivate) {
      if (form.subnet6.trim()) body.subnet6 = form.subnet6.trim();
      if (kind?.needsGateway && form.gateway6.trim()) body.gateway6 = form.gateway6.trim();
    }
    if (kind?.supportsMtu && form.mtu.trim()) body.mtu = parseInt(form.mtu, 10);
    if (kind?.supportsRange && addressSource === 'pool' && !isPrivate) {
      if (form.rangeStart.trim()) body.rangeStart = form.rangeStart.trim();
      if (form.rangeEnd.trim()) body.rangeEnd = form.rangeEnd.trim();
    }
    if (kind?.supportsDescription && form.description.trim()) body.description = form.description.trim();
    try {
      const res = await fetch('/api/networks' + eng, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!res.ok) throw new Error(await res.text());
      closeCreate();
      toast(`Network ${body.name} created`, { kind: 'success' });
      await load();
    } catch (e: any) {
      createError = e.message || 'Create failed';
    } finally {
      submitting = false;
    }
  }

  // ---- delete (two-click confirm) ----
  // A network with attachments is never deletable from here, and a 409 is NOT
  // escalated into a force button: that would put a destructive action under
  // the cursor exactly where the user just clicked to confirm. Deleting a
  // network out from under running containers strands them on an address
  // nothing can route or clean up. Force remains on the API for stale state.
  let confirmDelete = '';
  let expandedUsers: Record<string, boolean> = {};
  function toggleUsers(name: string) {
    expandedUsers = { ...expandedUsers, [name]: !expandedUsers[name] };
  }
  function resolvedUsers(n: Network): NetworkUser[] {
    if (n.users?.length) return n.users;
    return (n.usedBy ?? []).map((u) => ({ container: u, running: true }));
  }
  function userCountLabel(n: Network): string {
    const list = resolvedUsers(n);
    const apps = list.filter((u) => u.stack).length;
    const ext = list.length - apps;
    if (apps > 0 && ext > 0) {
      return apps === 1 ? `1 app, ${ext} other` : `${apps} apps, ${ext} other`;
    }
    if (apps > 0) {
      return apps === 1 ? '1 app' : `${apps} apps`;
    }
    return ext === 1 ? '1 container' : `${ext} containers`;
  }

  // ---- edit modal ----
  let editingNet: Network | null = null;
  let editSaving = false;
  let editError = '';
  let editForm = {
    parent: '',
    addressSource: 'pool' as 'dhcp' | 'pool' | 'static',
    subnet: '',
    gateway: '',
    rangeStart: '',
    rangeEnd: '',
    subnet6: '',
    gateway6: '',
    mtu: '',
  };

  async function openEdit(n: Network) {
    captureModalFocus();
    editingNet = n;
    editError = '';
    editForm = {
      parent: n.bridge ?? '',
      addressSource: n.addressSource === 'dhcp' || n.addressSource === 'static' ? n.addressSource : 'pool',
      subnet: n.subnet ?? '',
      gateway: n.gateway ?? '',
      rangeStart: n.rangeStart ?? '',
      rangeEnd: n.rangeEnd ?? '',
      subnet6: n.subnet6 ?? '',
      gateway6: n.gateway6 ?? '',
      mtu: n.mtu ? String(n.mtu) : '',
    };
    if (n.editable === 'full') await refreshHost();
  }

  $: editIsNAT = editingNet?.driver === 'bridge';
  $: editLockedAll = editingNet?.editable === 'locked';
  $: editLockedBreaking = editingNet?.editable === 'safe' || editLockedAll;
  $: editAllowsV6 = editForm.addressSource === 'pool' || editForm.addressSource === 'static';
  $: editNeedsSubnet = editForm.addressSource !== 'dhcp';
  $: editCanSave =
    !!editingNet &&
    !editLockedAll &&
    !editSaving &&
    (!editNeedsSubnet || !!editForm.subnet.trim()) &&
    (editForm.addressSource !== 'pool' || !!editForm.gateway.trim());

  async function submitEdit() {
    if (!editingNet || !editCanSave) return;
    editSaving = true;
    editError = '';
    const n = editingNet;
    const body: Record<string, any> = {};
    if (!editLockedBreaking && !editIsNAT) {
      if (editForm.parent.trim() !== (n.bridge ?? '')) body.parent = editForm.parent.trim();
      if (editForm.addressSource !== (n.addressSource || 'pool')) body.addressSource = editForm.addressSource;
    }
    if (!editLockedBreaking || editForm.addressSource === 'dhcp') {
      if (editForm.subnet.trim() !== (n.subnet ?? '')) body.subnet = editForm.subnet.trim();
    }
    if (editForm.gateway.trim() !== (n.gateway ?? '')) body.gateway = editForm.gateway.trim();
    if (editForm.addressSource === 'pool') {
      if (editForm.rangeStart.trim() !== (n.rangeStart ?? '')) body.rangeStart = editForm.rangeStart.trim();
      if (editForm.rangeEnd.trim() !== (n.rangeEnd ?? '')) body.rangeEnd = editForm.rangeEnd.trim();
    }
    if (editAllowsV6) {
      if (editForm.subnet6.trim() !== (n.subnet6 ?? '')) body.subnet6 = editForm.subnet6.trim();
      if (editForm.gateway6.trim() !== (n.gateway6 ?? '')) body.gateway6 = editForm.gateway6.trim();
    }
    const nextMTU = editForm.mtu.trim() ? parseInt(editForm.mtu.trim(), 10) : 0;
    if (Number.isNaN(nextMTU)) {
      editError = 'MTU must be a number (576 to 9000, or blank for default).';
      editSaving = false;
      return;
    }
    if (nextMTU !== (n.mtu ?? 0)) body.mtu = nextMTU;

    if (Object.keys(body).length === 0) {
      closeEdit();
      editSaving = false;
      return;
    }
    const owner = engineOf(n.name);
    const eng = owner ? '?engine=' + encodeURIComponent(owner) : '';
    try {
      const res = await fetch('/api/networks/' + encodeURIComponent(n.name) + eng, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (!res.ok) throw new Error((await res.text()).trim() || `HTTP ${res.status}`);
      closeEdit();
      const attached = resolvedUsers(n).length;
      toast(
        attached > 0
          ? `Network ${n.name} saved. Running apps keep their current settings until restarted.`
          : `Network ${n.name} saved`,
        { kind: 'success' },
      );
      await load();
    } catch (e: any) {
      editError = e.message || 'Could not save network changes';
    } finally {
      editSaving = false;
    }
  }
  // A network podman no longer loads after its network backend changed:
  // the daemon makes it again under the same name.
  let remaking = '';
  async function remake(name: string) {
    remaking = name;
    try {
      const res = await fetch(`/api/networks/${encodeURIComponent(name)}/remake?engine=${encodeURIComponent(engineOf(name))}`, { method: 'POST' });
      if (!res.ok) throw new Error(await res.text());
      toast(`${name} is made again; start its stacks`, { kind: 'success' });
      await load();
    } catch (e: any) {
      toast(e.message || 'Could not make the network again', { kind: 'error' });
    } finally {
      remaking = '';
    }
  }
  async function del(name: string) {
    try {
      const res = await fetch(`/api/networks/${encodeURIComponent(name)}?engine=${encodeURIComponent(engineOf(name))}`, { method: 'DELETE' });
      if (!res.ok) throw new Error(await res.text());
      confirmDelete = '';
      await load();
    } catch (e: any) {
      toast(e.message || 'Delete failed', { kind: 'error' });
    }
  }

  const inputCls =
    'bg-fjord-inset border border-fjord-border rounded-md px-3 py-2 text-fjord-fg-body font-mono text-sm focus:outline-none focus:border-fjord-accent disabled:opacity-50';
</script>

<svelte:window on:keydown={onNetworksKeydown} />

<div class="h-full flex flex-col">
  <div class="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3 sm:gap-6 mb-4 shrink-0">
    <div class="min-w-0 max-w-prose">
      <h2 class="text-2xl font-bold text-fjord-fg">Networks</h2>
      <p class="text-sm text-fjord-fg-dim">
        {#if activeTab === 'ports'}
          Host ports currently published or reserved by containers on this host.
        {:else}
          Give a stack its own address instead of publishing ports on the host. Attach one when
          installing, or from a stack's <b class="text-fjord-fg-muted">Services</b> tab.
        {/if}
      </p>
    </div>
    <div class="flex items-center gap-2 shrink-0 self-start sm:self-center">
    {#if kinds.length > 0 && activeTab === 'networks'}
      <button
        on:click={openCreate}
        class="whitespace-nowrap flex items-center gap-2 bg-fjord-accent hover:bg-fjord-accent-hover text-white font-medium py-2 px-4 rounded-lg text-sm"
        ><Icon name="plus" size={14} /> New network</button
      >
    {/if}
    </div>
  </div>

  <div class="flex gap-1 mb-4 border-b border-fjord-border shrink-0">
    <button
      type="button"
      on:click={() => selectTab('networks')}
      class="px-4 py-2 text-sm font-medium -mb-px border-b-2 transition-colors {activeTab === 'networks'
        ? 'border-fjord-accent text-fjord-fg'
        : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}"
    >Networks</button>
    <button
      type="button"
      on:click={() => selectTab('ports')}
      class="px-4 py-2 text-sm font-medium -mb-px border-b-2 transition-colors {activeTab === 'ports'
        ? 'border-fjord-accent text-fjord-fg'
        : 'border-transparent text-fjord-fg-muted hover:text-fjord-fg-body'}"
    >Published ports</button>
  </div>

  <div class="flex-1 overflow-y-auto">
    {#if activeTab === 'ports'}
      {#if portsLoading && ports.length === 0}
        <div class="flex items-center gap-3 text-fjord-fg-dim text-sm"><Spinner size={18} /> Loading…</div>
      {:else}
        <PublishedPorts
          rows={ports}
          {showEngines}
          on:selectStack={(e) => dispatch('selectStack', e.detail)}
        />
      {/if}
    {:else if loading}
      <div class="flex items-center gap-3 text-fjord-fg-dim text-sm"><Spinner size={18} /> Loading…</div>
    {:else if error}
      <EmptyState icon="alert" title="Networks Unavailable" description={error} />
    {:else}
      <!-- One dropdown per engine, above the list rather than a toggle on each
           row. A row-level control cannot say "one per engine" -- nothing
           stops two rows claiming the same engine -- and it made the reader
           scan every row to answer what an install will actually pick. -->
      {#if allEngines.length}
        <div class="border border-fjord-border rounded-xl px-4 py-3 mb-4">
          <div class="text-xs text-fjord-fg-dim mb-2">New installs use</div>
          <div class="flex flex-wrap gap-x-6 gap-y-2">
            {#each allEngines as e}
              <label class="flex items-center gap-2">
                {#if allEngines.length > 1}
                  <span class="text-xs font-mono text-fjord-fg-secondary w-16 shrink-0">{e}</span>
                {/if}
                <select
                  value={defaultFor[e] ?? 'bridge'}
                  on:change={(ev) => setDefault(e, (ev.currentTarget as HTMLSelectElement).value)}
                  class="bg-fjord-inset border border-fjord-border rounded px-2 py-1 text-sm font-mono text-fjord-fg-body focus:border-fjord-accent outline-none"
                >
                  {#each defaultChoices(e) as name}
                    <option value={name}>{name}{name === defaultFor[e] && isDefaultMissing(e) ? ' (missing)' : ''}</option>
                  {/each}
                </select>
                {#if isDefaultMissing(e)}
                  <span class="text-xs text-fjord-warning">{defaultFor[e]} no longer exists on {e}</span>
                {/if}
              </label>
            {/each}
          </div>
        </div>
      {/if}
      <div class="border border-fjord-border rounded-xl overflow-hidden divide-y divide-fjord-border">
        <!-- The built-ins. Neither is a network anyone creates, shares or
             deletes: they are the states a stack is in without one, named as
             podman names them so the page and `podman inspect` agree. -->
        {#snippet engines(list: string[])}
          <!-- One column, one treatment, one place. The engine used to be an
               amber badge on the left for a built-in and plain text on the
               right for a network -- the same fact in two places, looking like
               two different kinds of thing. -->
          <div
            class="shrink-0 whitespace-nowrap text-right text-xs text-fjord-fg-dim font-mono"
            title="Usable by: {list.join(', ')}"
          >{list.join(' · ')}</div>
        {/snippet}
        {#each visibleBuiltIn as b}
          <div class="flex flex-col sm:flex-row sm:items-center gap-2 sm:gap-3 px-4 py-3">
            <div class="flex items-start sm:items-center gap-3 min-w-0 flex-1">
              <div class="shrink-0 text-fjord-fg-faint mt-0.5 sm:mt-0"><Icon name="globe" size={18} /></div>
              <div class="min-w-0 flex-1">
                <div class="flex items-center gap-2">
                  <span class="font-mono text-sm text-fjord-fg-secondary truncate">{b.name}</span>
                  <span class="shrink-0 whitespace-nowrap text-[11px] font-medium bg-fjord-border text-fjord-fg-muted px-1.5 py-0.5 rounded">built in</span>
                </div>
                <div class="text-xs text-fjord-fg-dim sm:truncate">{b.detail}</div>
              </div>
            </div>
            {#if showEngines}
              <div class="pl-7 sm:pl-0 flex items-center justify-end">{@render engines(enginesFor(b))}</div>
            {/if}
          </div>
        {/each}
        {#if lanNets.length === 0 && privateNets.length === 0}
          <!-- The built-ins stay above: they are always real states a stack can be
               in, and always a value the default can take. Replacing the whole
               list with an empty state took it away exactly when someone had
               deleted everything and most needed to see where things stand. -->
          <div class="px-4 py-3 text-sm text-fjord-fg-dim">
            {kinds.length === 0
              ? kindsNote || 'This engine cannot create networks on this host.'
              : 'No custom networks yet; create one to give stacks an address of their own.'}
          </div>
        {/if}
        {#snippet netRow(n: Network)}
          {@const users = resolvedUsers(n)}
          <div>
          <div class="flex items-center gap-3 px-4 py-3">
            <div class="shrink-0 text-fjord-fg-muted"><Icon name="globe" size={18} /></div>
            <div class="min-w-0 flex-1">
              <div class="flex items-center gap-2 flex-wrap">
                <span class="font-mono text-sm text-fjord-fg truncate">{n.name}</span>
                <span class="text-[11px] font-medium bg-fjord-accent/20 text-fjord-accent px-1.5 py-0.5 rounded">{n.driver}</span>
                {#if n.bridge && !isPrivateNet(n)}
                  <span class="text-[11px] font-mono text-fjord-fg-faint">{n.bridge}</span>
                {/if}
              </div>
              <div class="text-xs text-fjord-fg-dim font-mono truncate">
                {allocLabel(n)}{n.gateway && n.addressSource !== 'dhcp' ? ` · gw ${n.gateway}` : ''}{n.rangeStart && n.rangeEnd
                  ? ` · ${n.rangeStart}-${n.rangeEnd}`
                  : ''}{segment6(n)
                  ? ` · ${segment6(n)}${n.gateway6 ? ` gw ${n.gateway6}` : ''}`
                  : ''}{n.mtu ? ` · mtu ${n.mtu}` : ''}
              </div>
              {#if isPrivateNet(n)}
                <!-- Whose it is, on the row itself: the disclosure above can
                     only give a count, and "made by a stack" over all of them
                     was a lie about the engine's own default. -->
                <div class="text-xs text-fjord-fg-faint">{privateWhose(n)}</div>
              {/if}
              {#if n.problem}
                <div class="text-xs text-fjord-warning mt-0.5">{n.problem}</div>
              {/if}
              {#if n.wireWarning}
                <div class="text-xs text-fjord-warning mt-0.5">{n.wireWarning}</div>
              {/if}
            </div>
            {#if showEngines}{@render engines(n.engines ?? [])}{/if}
            {#if users.length}
              <button
                type="button"
                data-network-users-toggle={n.name}
                aria-expanded={!!expandedUsers[n.name]}
                on:click={() => toggleUsers(n.name)}
                class="shrink-0 flex items-center gap-1.5 px-2.5 py-1 rounded-full text-xs font-medium border border-fjord-border bg-fjord-inset/60 text-fjord-fg-secondary hover:text-fjord-fg hover:border-fjord-accent/50 transition-colors"
                title="Show attached apps and containers"
              >
                <span>{userCountLabel(n)}</span>
                <Icon name={expandedUsers[n.name] ? 'chevron-up' : 'chevron-down'} size={12} />
              </button>
            {/if}
            {#if n.remake}
              <button
                on:click={() => remake(n.name)}
                disabled={remaking === n.name}
                class="text-xs px-2 py-1 rounded bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-60 shrink-0"
                >{remaking === n.name ? 'Making…' : 'Make it again'}</button
              >
            {/if}
            {#if n.editable}
              <button
                type="button"
                data-network-edit={n.name}
                on:click={() => openEdit(n)}
                class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-border transition-colors shrink-0"
                >Edit</button
              >
            {/if}
            {#if !canRemove}
              <!-- nothing: this engine does not own these networks -->
            {:else if engineOwned(n)}
              <!-- The engine's own default (appjail's ajnet, podman's podman).
                   It is not fjord's to delete: the engine recreates it, and
                   "bridge" -- which is how a stack asks for exactly this
                   network -- is broken until it does. Nothing attached right
                   now made it look like a safe thing to tidy away. -->
              <span
                class="text-xs px-2 py-1 text-fjord-fg-faint cursor-not-allowed"
                title="The engine's own default network: it makes this one itself, and the bridge mode needs it"
                >Delete</span
              >
            {:else if n.usedBy?.length}
              <span
                class="text-xs px-2 py-1 text-fjord-fg-faint cursor-not-allowed"
                title="In use by {n.usedBy.join(', ')}; detach those first">Delete</span
              >
            {:else if confirmDelete === n.name}
              <button on:click={() => del(n.name)} class="text-xs px-2 py-1 rounded bg-fjord-danger hover:bg-fjord-danger-hover text-white">Delete</button>
              <button on:click={() => (confirmDelete = '')} class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-fg">Cancel</button>
            {:else}
              <button
                on:click={() => (confirmDelete = n.name)}
                class="text-xs px-2 py-1 rounded text-fjord-fg-muted hover:text-fjord-danger hover:bg-fjord-border transition-colors"
                >Delete</button
              >
            {/if}
          </div>
          {#if users.length && expandedUsers[n.name]}
            <div data-network-users={n.name} class="bg-fjord-inset/40 border-t border-fjord-border/60 px-4 py-2.5 pl-11">
              <ul class="divide-y divide-fjord-border/40 text-xs">
                {#each users as u (u.stack || u.container)}
                  <li class="py-1.5 flex items-center justify-between gap-3">
                    <div class="flex items-center gap-2 min-w-0">
                      <span
                        class="w-1.5 h-1.5 rounded-full shrink-0 {u.running ? 'bg-fjord-success' : 'bg-fjord-fg-faint'}"
                        title={u.running ? 'Running' : 'Stopped'}
                      ></span>
                      {#if u.stack}
                        <a
                          href="#/stacks/{encodeURIComponent(u.stack)}"
                          class="font-medium text-fjord-fg hover:text-fjord-accent hover:underline truncate"
                        >{u.displayName || u.stack}</a>
                        {#if !u.running}
                          <span class="text-[11px] text-fjord-fg-faint">stopped</span>
                        {/if}
                      {:else}
                        <span class="font-mono text-fjord-fg-muted truncate">{u.container}</span>
                        <span class="text-[10px] px-1.5 py-0.25 rounded border border-fjord-border text-fjord-fg-faint">external</span>
                      {/if}
                    </div>
                    <div class="flex items-center gap-2 shrink-0 font-mono text-fjord-fg-muted">
                      {#if u.ip}<span>{u.ip}</span>{/if}
                      {#if u.ip6}<span>{u.ip6}</span>{/if}
                      {#if u.pinned}
                        <span class="font-sans text-[10px] px-1.5 py-0.25 rounded border border-fjord-border text-fjord-fg-dim">pinned</span>
                      {/if}
                    </div>
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
          </div>
        {/snippet}
        {#each lanNets as n}{@render netRow(n)}{/each}
        {#if privateNets.length}
          <button
            on:click={() => (showPrivate = !showPrivate)}
            class="w-full flex items-center gap-2 px-4 py-2.5 text-left text-xs text-fjord-fg-muted hover:text-fjord-fg hover:bg-fjord-inset/40 transition-colors"
          >
            <span class="w-3">{showPrivate ? '▼' : '▶'}</span>
            <span>
              {#if privateNets.length === 1}
                1 network not reachable from your LAN
              {:else}
                {privateNets.length} networks not reachable from your LAN
              {/if}
            </span>
            <span class="text-fjord-fg-faint">({privateSummary})</span>
          </button>
          {#if showPrivate}
            {#each privateNets as n}{@render netRow(n)}{/each}
          {/if}
        {/if}
      </div>
    {/if}
  </div>
</div>

{#if creating}
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div
    class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
    on:click|self={() => !submitting && closeCreate()}
    role="dialog"
    aria-modal="true"
    aria-labelledby="net-create-title"
    tabindex="-1"
  >
    <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-lg p-6">
      <h3 id="net-create-title" class="text-lg font-bold text-fjord-fg mb-4">New Network</h3>

      <div class="flex flex-col gap-4">
        {#if kinds.length > 1}
          <div class="flex gap-2">
            {#each kinds as k}
              <button
                on:click={() => (kindID = k.id)}
                class="flex-1 flex items-center justify-center gap-2 px-3 py-2 rounded-md text-sm font-medium border transition-colors {kind?.id ===
                k.id
                  ? 'bg-fjord-accent/20 text-fjord-accent border-fjord-accent/50'
                  : 'border-fjord-border text-fjord-fg-secondary hover:bg-fjord-border'}">{k.label}</button
              >
            {/each}
          </div>
        {/if}
        <!-- Only when there is a real choice. With one engine enabled, a shared
             kind still offered "podman" and "both", which are the same thing
             said twice; and a kind only one engine can make offered that one
             engine. Either way the answer is already decided, so asking is
             noise. Left unset, which keeps the network usable by whatever gets
             enabled later rather than stamping it for whoever happens to be on
             right now. -->
        {#if allEngines.length > 1 && engineOptions.length > 1}
          <div class="flex flex-col gap-1">
            <span class="text-sm font-semibold text-fjord-fg-secondary">For</span>
            <div class="flex gap-2">
              {#each engineOptions as e}
                <button
                  type="button"
                  on:click={() => (forEngine = e)}
                  class="flex-1 px-3 py-2 rounded-md text-sm font-medium border transition-colors {forEngine === e
                    ? 'bg-fjord-accent/20 text-fjord-accent border-fjord-accent/50'
                    : 'border-fjord-border text-fjord-fg-secondary hover:bg-fjord-border'}">{e || 'both'}</button
                >
              {/each}
            </div>
            <p class="text-xs text-fjord-fg-faint">
              {#if !kind?.shared}
                Only <span class="font-mono">{forEngine}</span> stacks can attach to it: each engine makes its own
                kind of private network, and neither can join the other's.
              {:else if forEngine === 'appjail'}
                One bridge, one segment; this only narrows the form to what appjail can do.
              {:else if forEngine}
                One bridge, one segment; this only narrows the form to what {forEngine} can do.
              {:else}
                Either engine can attach to it.
              {/if}
            </p>
          </div>
        {/if}
        {#if kindsNote}
          <!-- Why a kind you might expect is not on this host. Shown whenever
               there is one: the kinds that ARE available do not make it any
               less true that another is missing. -->
          <p class="text-xs text-fjord-warning bg-fjord-warning/10 border border-fjord-warning/20 rounded-md px-3 py-2">
            {kindsNote}
          </p>
        {/if}
        {#if kind?.help}
          <p class="text-xs text-fjord-fg-dim -mt-2">{kind.help}</p>
        {/if}
        <!-- Where the addresses come from is half the decision, and it is the
             half people get wrong. The payload carried it and the form never
             said it. -->

        {#snippet setupCard(ps: Setup, i: number)}
          <div class="flex flex-col gap-2">
            <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
              {#if ps.inputs?.includes('interface') && kind.parentInterfaces?.length}
                <label class="flex items-center gap-1.5 text-xs text-fjord-fg-dim">
                  Interface
                  <select
                    value={ps.interface}
                    on:change={(e) => rerenderSetup(i, { interface: e.currentTarget.value })}
                    class="text-xs bg-fjord-bg border border-fjord-border rounded px-1.5 py-0.5 text-fjord-fg">
                    {#each kind.parentInterfaces as n}
                      <option value={n.name}>{n.name}{n.detail ? ` (${n.detail})` : ''}</option>
                    {/each}
                  </select>
                </label>
              {/if}
              {#if ps.inputs?.includes('vlan')}
                <!-- Tagged or not is the only difference between the two ways
                     to do this, so it is a toggle rather than a second card. -->
                <label class="flex items-center gap-1.5 text-xs text-fjord-fg-dim">
                  <input
                    type="checkbox" checked={!!ps.vlan}
                    on:change={(e) => rerenderSetup(i, { vlan: e.currentTarget.checked ? 'auto' : '' })}
                    class="accent-fjord-accent" />
                  Tagged VLAN
                </label>
                {#if ps.vlan}
                  <label class="flex items-center gap-1.5 text-xs text-fjord-fg-dim">
                    id
                    <input
                      type="number" min="1" max="4094" value={ps.vlan}
                      on:change={(e) => rerenderSetup(i, { vlan: e.currentTarget.value })}
                      class="w-16 text-xs bg-fjord-bg border border-fjord-border rounded px-1.5 py-0.5 text-fjord-fg" />
                  </label>
                {/if}
              {/if}
              {#if setupBusy === ps.id}<Spinner size={12} />{/if}
            </div>
            {#if ps.snippet}<FixSnippet fix={ps.snippet} />{/if}
            {#if ps.note}<span class="text-xs text-fjord-fg-dim">{ps.note}</span>{/if}
          </div>
        {/snippet}

        {#if blocked}
          <div class="flex flex-col gap-2">
            {#if kind.parentSetups?.length}
              <p class="text-sm text-fjord-fg-secondary">
                No {kind.parentLabel?.toLowerCase()} on this host yet. A {kind.parentLabel?.toLowerCase()} is
                persistent host configuration, so fjord does not create one. Here is what to add:
              </p>
              {#each setups as ps, i}{@render setupCard(ps, i)}{/each}
              <div class="flex items-center gap-2">
                <button
                  type="button"
                  on:click={recheck}
                  disabled={rechecking}
                  class="flex items-center gap-1.5 text-sm px-3 py-1.5 rounded-lg bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50">
                  {#if rechecking}<Spinner size={12} />{/if}
                  Check again
                </button>
                <span class="text-xs text-fjord-fg-dim">once you have run it on the host</span>
              </div>
            {:else}
              <p class="text-sm text-fjord-fg-secondary">
                No {kind.parentLabel?.toLowerCase()} on this host yet. A {kind.parentLabel?.toLowerCase()} is
                persistent host configuration, so fjord does not create one; make one on the host, then
                reopen this dialog.
              </p>
            {/if}
          </div>
        {:else}
          <div class="flex flex-col gap-1">
            <label class="text-sm font-semibold text-fjord-fg-secondary" for="n-name">Name</label>
            <input id="n-name" bind:value={form.name} placeholder="vlan4, lan, …" class={inputCls} />
          </div>

          {#if isPrivate}
            <div class="flex flex-col gap-1">
              <label class="text-sm font-semibold text-fjord-fg-secondary" for="n-priv">Subnet</label>
              <div class="flex gap-2">
                <input id="n-priv" bind:value={form.subnet} placeholder="10.100.0.0/24" class="{inputCls} flex-1" />
                <!-- Fills a blank field only, the same rule the MAC field
                     follows: overwriting a range someone typed has to be
                     deliberate, so clear it first. -->
                <button
                  type="button"
                  on:click={suggestSubnet}
                  disabled={suggesting || !!form.subnet.trim()}
                  title={form.subnet.trim()
                    ? 'Clear the field first'
                    : 'Pick a private range nothing on this host uses'}
                  class="shrink-0 flex items-center gap-1.5 px-3 rounded-md border border-fjord-border text-sm text-fjord-fg-secondary hover:bg-fjord-border disabled:opacity-30 disabled:hover:bg-transparent"
                >
                  {#if suggesting}<Spinner size={12} />{/if}
                  Generate
                </button>
              </div>
              <span class="text-xs text-fjord-fg-dim">
                A range nothing else uses; appjail creates the bridge and takes the first address as
                the gateway.
              </span>
            </div>
          {/if}

          {#if needsParent}
            <div class="flex flex-col gap-1">
              <div class="flex items-baseline justify-between gap-3">
                <label class="text-sm font-semibold text-fjord-fg-secondary" for="n-parent">{kind.parentLabel}</label>
                {#if kind.parentSetups?.length && !showSetup}
                  <!-- The dropdown's sentinel is only found by someone who opens
                       the dropdown, which nobody does when it already lists
                       something. This stays visible. -->
                  <button
                    type="button"
                    on:click={() => (showSetup = true)}
                    class="shrink-0 text-xs text-fjord-accent hover:underline"
                    >Set up another {kind.parentLabel?.toLowerCase()}</button
                  >
                {/if}
              </div>
              <select id="n-parent" bind:value={form.parent} on:change={onParentChange} class={inputCls}>
                <option value="">Select {article(kind.parentLabel)} {kind.parentLabel?.toLowerCase()}…</option>
                {#each parents as p}
                  <option value={p.name}
                    >{p.name}{netsOn(p.name)
                      ? ` (${netsOn(p.name)} network${netsOn(p.name) > 1 ? 's' : ''})`
                      : ''}</option
                  >
                {/each}
                {#if kind.parentSetups?.length}
                  <option value={NEW_PARENT}>+ Set up a new {kind.parentLabel?.toLowerCase()}…</option>
                {/if}
              </select>
              <!-- What the host already knows about the segment behind this
                   bridge. It was being read into the form's subnet/gateway
                   fields and then hidden under Advanced, so the one moment it
                   answers a question -- "is this the right bridge?" -- it was
                   nowhere on screen. -->
              {#if chosenParent}
                <p class="text-xs text-fjord-fg-dim mt-1.5 flex flex-wrap gap-x-3 gap-y-0.5 font-mono">
                  {#if chosenParent.subnet}<span>{chosenParent.subnet}</span>{/if}
                  {#if chosenParent.gateway}<span>gateway {chosenParent.gateway}</span>{/if}
                  {#if chosenParent.hostIp}<span>host {chosenParent.hostIp}</span>{/if}
                  {#if !chosenParent.subnet && !chosenParent.gateway && !chosenParent.hostIp}
                    {#if wire[chosenParent.name]?.asking}
                      <span class="font-sans">asking {chosenParent.name}'s DHCP server what this network is…</span>
                    {:else if wire[chosenParent.name]?.subnet}
                      <span>{wire[chosenParent.name].subnet}</span>
                      {#if wire[chosenParent.name].gateway}<span>gateway {wire[chosenParent.name].gateway}</span>{/if}
                      <span class="font-sans">from {chosenParent.name}'s DHCP server</span>
                    {:else if wire[chosenParent.name]?.reason}
                      <span class="font-sans" title={wire[chosenParent.name].reason}
                        >nothing answered DHCP on {chosenParent.name}; type the subnet because fjord could not check it</span
                      >
                    {:else}
                      <span>no address on this host yet</span>
                    {/if}
                  {/if}
                </p>
              {/if}
              {#if showSetup && kind.parentSetups?.length}
                <div class="mt-2 flex flex-col gap-3 border-l-2 border-fjord-border pl-3">
                  <div class="flex items-start justify-between gap-3">
                    <!-- Only when there is something to run: a setup can be a
                         note alone ("re0 is already in lanbridge"), and "run
                         this" above an empty box read as a missing command. -->
                    <p class="text-xs text-fjord-fg-dim">
                      A {kind.parentLabel?.toLowerCase()} is host configuration, so fjord does not create
                      one.{#if setups.some((ps) => ps.snippet)} Run this on the host, then check again.{/if}
                    </p>
                    <div class="shrink-0 flex items-center gap-3">
                      <button
                        type="button"
                        on:click={recheck}
                        disabled={rechecking}
                        class="flex items-center gap-1 text-xs text-fjord-accent hover:underline disabled:opacity-50">
                        {#if rechecking}<Spinner size={11} />{/if}
                        Check again
                      </button>
                      <button
                        type="button"
                        on:click={() => (showSetup = false)}
                        class="text-xs text-fjord-fg-muted hover:text-fjord-fg">Hide</button
                      >
                    </div>
                  </div>
                  {#each setups as ps, i}{@render setupCard(ps, i)}{/each}
                </div>
              {/if}
            </div>
          {/if}

          {#if kind?.supportsDhcp && !isPrivate}
            <div class="flex flex-col gap-1">
              <!-- Named for WHO supplies the address. "From DHCP" and "From a
                   range" named the mechanism and read as modes you were locked
                   into: one sounding like addresses were not yours to choose,
                   the other like it was how you chose one. Static is the third
                   and was missing -- it is what most people mean by "set an
                   IP", and it was reachable only by typing into a field on a
                   different screen. -->
              <span class="text-sm font-semibold text-fjord-fg-secondary">Addresses</span>
              <div class="flex gap-2">
                {#each [{ id: 'dhcp', label: 'DHCP' }, { id: 'pool', label: 'Range' }, { id: 'static', label: 'Static' }].filter((x) => !(x.id === 'static' && kind?.noStatic)) as src}
                  <button
                    type="button"
                    on:click={() => { addressSource = src.id as typeof addressSource; applyParent(); }}
                    class="flex-1 px-3 py-2 rounded-md text-sm font-medium border transition-colors {addressSource ===
                    src.id
                      ? 'bg-fjord-accent/20 text-fjord-accent border-fjord-accent/50'
                      : 'border-fjord-border text-fjord-fg-secondary hover:bg-fjord-border'}">{src.label}</button
                  >
                {/each}
              </div>
              <p class="text-xs text-fjord-fg-dim">
                {#if addressSource === 'dhcp'}
                  The DHCP server on this segment leases each stack an address, and reservations you already have
                  for a MAC apply. A stack can still be given a fixed address instead.
                {:else if addressSource === 'pool'}
                  {form.subnet || 'The subnet'} is handed out by podman's IPAM from a range set aside here. appjail
                  cannot ask it, so an appjail stack needs an address typed in.
                {:else}
                  Nothing allocates: every stack is given an address when it attaches, on either engine. Forgetting
                  one is an error rather than a surprise.
                {/if}
              </p>
            </div>
          {/if}

          <!-- Subnet and gateway are REQUIRED wherever something allocates, so
               they sit in the form, not in Advanced. Advanced used to hold
               them and was forced open whenever the subnet was empty -- which
               is every new network, so it was never closed. -->
          {#if (addressSource === 'pool' || addressSource === 'static') && !isPrivate}
            <div class="grid grid-cols-2 gap-2">
              <div class="flex flex-col gap-1">
                <label class="text-xs font-semibold text-fjord-fg-muted" for="n-subnet"
                  >Subnet{#if addressSource === 'static'} (the segment){/if}</label
                >
                <input id="n-subnet" bind:value={form.subnet} on:blur={() => { guessGateway(); defaultRange(); }} placeholder="192.168.4.0/24" class={inputCls} />
              </div>
              {#if kind?.needsGateway}
                <div class="flex flex-col gap-1">
                  <label class="text-xs font-semibold text-fjord-fg-muted" for="n-gw">Gateway</label>
                  <input id="n-gw" bind:value={form.gateway} placeholder="192.168.4.1" class={inputCls} />
                </div>
              {/if}
            </div>
          {/if}

          <button
            type="button"
            on:click={() => (advanced = !advanced)}
            class="flex items-center gap-1.5 text-xs text-fjord-fg-muted hover:text-fjord-fg self-start"
          >
            <Icon name={advanced ? 'chevron-up' : 'chevron-down'} size={12} /> Advanced
          </button>

          {#if !advanced && addressSource === 'dhcp' && !isPrivate}
            <p class="text-xs text-fjord-fg-dim -mt-1">
              Addresses come from the DHCP server on that segment, using each container's MAC, so
              your existing reservations apply and nothing here has to know the subnet.
            </p>
          {:else if !kind?.supportsDhcp && kind?.addressNote}
            <!-- The DHCP choice is simply absent for a kind that cannot have
                 it, which reads as something fjord forgot. Say whose addresses
                 these are instead. -->
            <p class="text-xs text-fjord-fg-dim -mt-1">
              {kind.addressNote}
              {#if kind.addressNoteCheck}
                <button
                  type="button"
                  data-address-note-check={kind.addressNoteCheck}
                  on:click={() => {
                    creating = false;
                    dispatch('openChecks', kind.addressNoteCheck ?? '');
                  }}
                  class="ml-1 text-fjord-accent hover:underline cursor-pointer"
                >Enable in System > Checks</button>
              {/if}
            </p>
          {/if}

          {#if advanced}
            {#if (addressSource === 'pool' || addressSource === 'static') && !isPrivate}
              <!-- IPv6, optional and independent: a network may be v4-only,
                   dual-stack, or v6-only. Offered only where something
                   allocates from a subnet, because that is the only place a
                   v6 range can come from. -->
              {#if addressSource === 'pool' || addressSource === 'static'}
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div class="flex flex-col gap-1">
                    <label class="text-xs font-semibold text-fjord-fg-muted" for="n-subnet6">IPv6 subnet <span class="font-normal text-fjord-fg-faint">(optional)</span></label>
                    <input id="n-subnet6" bind:value={form.subnet6} placeholder="fd00:4:103::/64" class={inputCls} />
                  </div>
                  {#if kind?.needsGateway}
                    <div class="flex flex-col gap-1">
                      <label class="text-xs font-semibold text-fjord-fg-muted" for="n-gw6">IPv6 gateway</label>
                      <input id="n-gw6" bind:value={form.gateway6} placeholder="fd00:4:103::1" class={inputCls} />
                    </div>
                  {/if}
                </div>
              {/if}

              <!-- A range belongs to the pool only: on a static network
                   nothing allocates, so there is nothing to allocate FROM.
                   Widening the block above to show the subnet for static
                   brought these along with it. -->
              {#if kind?.supportsRange && addressSource === 'pool'}
                <div class="grid grid-cols-2 gap-2">
                  <div class="flex flex-col gap-1">
                    <label class="text-xs font-semibold text-fjord-fg-muted" for="n-rs">Range start</label>
                    <input id="n-rs" bind:value={form.rangeStart} placeholder="192.168.4.200" class={inputCls} />
                  </div>
                  <div class="flex flex-col gap-1">
                    <label class="text-xs font-semibold text-fjord-fg-muted" for="n-re">Range end</label>
                    <input id="n-re" bind:value={form.rangeEnd} placeholder="192.168.4.250" class={inputCls} />
                  </div>
                </div>
                <p class="text-xs text-fjord-fg-dim -mt-2">
                  Containers get an address from this range: podman's IPAM picks one; a jail needs an
                  address you choose from it. Your router knows nothing about the range, so keep it clear
                  of whatever it leases.{#if chosenParent?.hostIp}
                    This host is <span class="font-mono text-fjord-fg-muted">{chosenParent.hostIp}</span> on
                    that segment.{/if}
                </p>
              {/if}
            {/if}

            {#if kind?.supportsMtu}
              <div class="flex flex-col gap-1 max-w-40">
                <label class="text-xs font-semibold text-fjord-fg-muted" for="n-mtu">MTU</label>
                <input id="n-mtu" bind:value={form.mtu} placeholder="1500" class={inputCls} />
              </div>
            {/if}
          {/if}
        {/if}

        {#if createError}
          <p class="text-sm text-fjord-danger">{createError}</p>
        {/if}

        {#if engineSummary.length}
          <div class="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-fjord-border pt-3 text-xs text-fjord-fg-faint">
            {#each engineSummary as e}
              <span class="flex items-center gap-1.5">
                <Icon name="check" size={12} class="text-fjord-success shrink-0" />
                <span>{e}</span>
              </span>
            {/each}
            {#if parents.length}
              <span class="font-mono"
                >{parents.length} {(kind?.parentLabel || 'bridge').toLowerCase()}{parents.length === 1 ? '' : 's'} on this host</span
              >
            {/if}
          </div>
        {/if}

        <div class="flex justify-end items-center gap-2 pt-2">
          <!-- The reason Create is off, on screen: a tooltip was the only place it was said. -->
          {#if createBlockedBy || blocked}
            <span class="text-xs text-fjord-warning mr-auto">{createBlockedBy || 'No bridge on this host yet -- make one first (commands above)'}</span>
          {/if}
          <button on:click={closeCreate} disabled={submitting} class="px-4 py-2 rounded-md text-sm text-fjord-fg-secondary hover:bg-fjord-border disabled:opacity-50">Cancel</button>
          <button
            on:click={submitCreate}
            disabled={submitting || blocked || !canSubmit}
            title={createBlockedBy}
            class="px-4 py-2 rounded-md text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50 disabled:cursor-not-allowed"
            >{submitting ? 'Creating…' : 'Create'}</button
          >
        </div>
      </div>
    </div>
  </div>
{/if}

{#if editingNet}
  <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
  <div
    class="fixed inset-0 bg-black/70 backdrop-blur-sm flex items-center-safe justify-center overflow-y-auto z-50 p-4"
    on:click|self={() => !editSaving && closeEdit()}
    role="dialog"
    aria-modal="true"
    aria-labelledby="net-edit-title"
    tabindex="-1"
  >
    <div class="bg-fjord-card border border-fjord-border rounded-xl shadow-2xl w-full max-w-lg p-6">
      <div class="flex items-center justify-between gap-2 mb-4">
        <h3 id="net-edit-title" class="text-lg font-bold text-fjord-fg">Edit <span class="font-mono">{editingNet.name}</span></h3>
        <span class="text-[11px] font-medium bg-fjord-accent/20 text-fjord-accent px-2 py-0.5 rounded">{editingNet.driver}</span>
      </div>

      <div class="flex flex-col gap-4">
        {#if editLockedAll}
          <div class="rounded-lg border border-fjord-warning/35 bg-fjord-warning/10 px-3 py-2.5 text-xs text-fjord-fg-body">
            {userCountLabel(editingNet)} attached. This network backend fixes network settings when created. Move or stop the attached apps before editing this network.
          </div>
        {:else if editLockedBreaking}
          <div class="rounded-lg border border-fjord-border bg-fjord-inset px-3 py-2.5 text-xs text-fjord-fg-muted">
            {#if editForm.addressSource === 'dhcp'}
              {userCountLabel(editingNet)} attached. Bridge and address mode are locked so running apps do not break. Safe changes apply when each app restarts.
            {:else}
              {userCountLabel(editingNet)} attached. Bridge, address mode, and IPv4 subnet are locked so running apps do not break. Safe changes apply when each app restarts.
            {/if}
          </div>
        {/if}

        {#if !editIsNAT}
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div class="flex flex-col gap-1">
            <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-parent">Bridge / Interface</label>
            {#if !editLockedBreaking && parents.length > 0}
              <select id="edit-parent" bind:value={editForm.parent} class={inputCls}>
                {#if editForm.parent && !parents.some((p) => p.name === editForm.parent)}
                  <option value={editForm.parent}>{editForm.parent}</option>
                {/if}
                {#each parents as p}
                  <option value={p.name}>{p.name}{p.subnet ? ` (${p.subnet})` : ''}</option>
                {/each}
              </select>
            {:else}
              <input id="edit-parent" bind:value={editForm.parent} disabled={editLockedBreaking} class={inputCls} />
            {/if}
          </div>

          <div class="flex flex-col gap-1">
            <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-mode">Addresses</label>
            <select id="edit-mode" bind:value={editForm.addressSource} disabled={editLockedBreaking} class={inputCls}>
              <option value="dhcp">DHCP</option>
              <option value="pool">Range (pool)</option>
              {#if editForm.addressSource === 'static' || kinds.some((k) => k.id === 'lan' && !k.noStatic)}
                <option value="static">Static only</option>
              {/if}
            </select>
          </div>
        </div>
        {/if}

        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div class="flex flex-col gap-1">
            <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-subnet">
              {editForm.addressSource === 'dhcp' ? 'Segment (optional)' : 'IPv4 subnet'}
            </label>
            <input
              id="edit-subnet"
              bind:value={editForm.subnet}
              disabled={editLockedAll || (editLockedBreaking && editForm.addressSource !== 'dhcp')}
              placeholder="192.168.4.0/24"
              class={inputCls}
            />
          </div>
          <div class="flex flex-col gap-1">
            <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-gw">IPv4 gateway</label>
            <input
              id="edit-gw"
              bind:value={editForm.gateway}
              disabled={editLockedAll}
              placeholder="192.168.4.1"
              class={inputCls}
            />
          </div>
        </div>

        {#if editForm.addressSource === 'pool'}
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div class="flex flex-col gap-1">
              <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-rstart">Pool start</label>
              <input id="edit-rstart" bind:value={editForm.rangeStart} disabled={editLockedAll} placeholder="192.168.4.200" class={inputCls} />
            </div>
            <div class="flex flex-col gap-1">
              <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-rend">Pool end</label>
              <input id="edit-rend" bind:value={editForm.rangeEnd} disabled={editLockedAll} placeholder="192.168.4.250" class={inputCls} />
            </div>
          </div>
        {/if}

        {#if editAllowsV6}
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <div class="flex flex-col gap-1">
              <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-s6">IPv6 subnet (optional)</label>
              <input id="edit-s6" bind:value={editForm.subnet6} disabled={editLockedAll} placeholder="fd00:4:103::/64" class={inputCls} />
            </div>
            <div class="flex flex-col gap-1">
              <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-gw6">IPv6 gateway</label>
              <input id="edit-gw6" bind:value={editForm.gateway6} disabled={editLockedAll || !editForm.subnet6.trim()} placeholder="fd00:4:103::1" class={inputCls} />
            </div>
          </div>
        {:else}
          <p class="text-xs text-fjord-fg-faint">IPv6 is not available on a DHCP network. Use a Range or Static network for IPv6.</p>
        {/if}

        <div class="flex flex-col gap-1 max-w-40">
          <label class="text-xs font-semibold text-fjord-fg-muted" for="edit-mtu">MTU (optional)</label>
          <input id="edit-mtu" bind:value={editForm.mtu} disabled={editLockedAll} placeholder="1500" class={inputCls} />
        </div>

        {#if editError}
          <p class="text-sm text-fjord-danger">{editError}</p>
        {/if}

        <div class="flex justify-end items-center gap-2 pt-2">
          <button
            type="button"
            disabled={editSaving}
            on:click={closeEdit}
            class="px-4 py-2 rounded-md text-sm text-fjord-fg-secondary hover:bg-fjord-border"
          >Cancel</button>
          {#if !editLockedAll}
            <button
              type="button"
              on:click={submitEdit}
              disabled={!editCanSave}
              class="px-4 py-2 rounded-md text-sm font-medium bg-fjord-accent hover:bg-fjord-accent-hover text-white disabled:opacity-50 disabled:cursor-not-allowed"
            >{editSaving ? 'Saving…' : 'Save changes'}</button>
          {/if}
        </div>
      </div>
    </div>
  </div>
{/if}

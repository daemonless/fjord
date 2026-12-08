import { toast } from '../toast';
import { clearDemoStorage, DemoSandbox, type DemoFixturesBundle } from './sandbox';

class DemoEventSource extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 2;

  readonly CONNECTING = 0;
  readonly OPEN = 1;
  readonly CLOSED = 2;

  url: string;
  withCredentials = false;
  readyState = 0;
  onopen: ((this: EventSource, ev: Event) => any) | null = null;
  onmessage: ((this: EventSource, ev: MessageEvent) => any) | null = null;
  onerror: ((this: EventSource, ev: Event) => any) | null = null;

  private register: (es: DemoEventSource) => () => void;
  private unregister: (() => void) | null = null;

  constructor(url: string | URL, register: (es: DemoEventSource) => () => void) {
    super();
    this.url = String(url);
    this.register = register;
    setTimeout(() => {
      if (this.readyState === DemoEventSource.CLOSED) return;
      this.readyState = DemoEventSource.OPEN;
      this.unregister = this.register(this);
      const ev = new Event('open');
      this.onopen?.call(this as unknown as EventSource, ev);
      this.dispatchEvent(ev);
    }, 15);
  }

  deliver(payload: unknown): void {
    if (this.readyState !== DemoEventSource.OPEN) return;
    const ev = new MessageEvent('message', { data: JSON.stringify(payload) });
    this.onmessage?.call(this as unknown as EventSource, ev);
    this.dispatchEvent(ev);
  }

  close(): void {
    this.readyState = DemoEventSource.CLOSED;
    this.unregister?.();
    this.unregister = null;
  }
}

class DemoShellSocket extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;

  readonly CONNECTING = 0;
  readonly OPEN = 1;
  readonly CLOSING = 2;
  readonly CLOSED = 3;

  url: string;
  protocol = '';
  extensions = '';
  bufferedAmount = 0;
  binaryType: BinaryType = 'arraybuffer';
  readyState = 0;
  onopen: ((this: WebSocket, ev: Event) => any) | null = null;
  onmessage: ((this: WebSocket, ev: MessageEvent) => any) | null = null;
  onclose: ((this: WebSocket, ev: CloseEvent) => any) | null = null;
  onerror: ((this: WebSocket, ev: Event) => any) | null = null;

  private line = '';
  private stackName: string;
  private containerName: string;
  private getSandbox: () => Promise<DemoSandbox>;
  private encoder = new TextEncoder();

  constructor(url: string | URL, getSandbox: () => Promise<DemoSandbox>) {
    super();
    this.url = String(url);
    this.getSandbox = getSandbox;
    const parsed = new URL(this.url, location.href);
    const m = /\/api\/stacks\/([^/]+)\/exec/.exec(parsed.pathname);
    this.stackName = m ? decodeURIComponent(m[1]) : 'app';
    this.containerName = parsed.searchParams.get('container') || this.stackName;

    setTimeout(async () => {
      if (this.readyState === DemoShellSocket.CLOSED) return;
      this.readyState = DemoShellSocket.OPEN;
      const openEv = new Event('open');
      this.onopen?.call(this as unknown as WebSocket, openEv);
      this.dispatchEvent(openEv);
      const sb = await this.getSandbox();
      const about = sb.getAbout();
      const osLabel = String(about.os || 'os');
      const archLabel = String(about.arch || 'amd64');
      this.write(
        `\x1b[90m[simulated ${osLabel}/${archLabel} shell: try help, ps axuww, ifconfig, df -h, uname -a, env]\x1b[0m\r\n` +
          this.prompt(),
      );
    }, 25);
  }

  private prompt(): string {
    return `\x1b[32mroot@${this.containerName}\x1b[0m:\x1b[34m/config\x1b[0m # `;
  }

  private write(text: string): void {
    if (this.readyState !== DemoShellSocket.OPEN) return;
    const bytes = this.encoder.encode(text);
    const buf = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    const ev = new MessageEvent('message', { data: buf });
    this.onmessage?.call(this as unknown as WebSocket, ev);
    this.dispatchEvent(ev);
  }

  send(data: string | ArrayBufferLike | Blob | ArrayBufferView): void {
    if (this.readyState !== DemoShellSocket.OPEN || typeof data !== 'string') return;
    if (data.startsWith('1')) return;
    const input = data.startsWith('0') ? data.slice(1) : data;
    for (const ch of input) {
      if (ch === '\r' || ch === '\n') {
        this.write('\r\n');
        this.runCommand(this.line.trim());
        this.line = '';
      } else if (ch === '\x7f' || ch === '\b') {
        if (this.line.length > 0) {
          this.line = this.line.slice(0, -1);
          this.write('\b \b');
        }
      } else if (ch === '\x03') {
        this.line = '';
        this.write('^C\r\n' + this.prompt());
      } else if (ch === '\x0c') {
        this.write('\x1b[2J\x1b[H' + this.prompt() + this.line);
      } else if (ch >= ' ') {
        this.line += ch;
        this.write(ch);
      }
    }
  }

  private async runCommand(cmd: string): Promise<void> {
    if (!cmd) {
      this.write(this.prompt());
      return;
    }
    const sb = await this.getSandbox();
    const about = sb.getAbout();
    const st = sb.getStack(this.stackName);
    const ver = st?.state?.app_version || 'latest';
    const ip = st?.linkHost || st?.networkIp || '10.88.0.12';
    const iface = st?.state?.engine === 'appjail' ? 'epair0b' : 'eth0';
    const isBsd = String(about.os || '').toLowerCase() === 'freebsd';
    const osTitle = isBsd ? 'FreeBSD' : String(about.os || 'OS');
    const osRel = isBsd ? '15.0-RELEASE' : '6.12';
    const statSuffix = isBsd ? 'J' : '';
    const parts = cmd.split(/\s+/);
    const bin = parts[0];
    const flags = parts.slice(1).join(' ');
    if (bin === 'help') {
      this.write(
        'Simulated commands: help, ps [axuww], ifconfig, df -h, id, whoami, pwd, uname -a, ls, env, clear, exit\r\n',
      );
    } else if (bin === 'uname') {
      this.write(
        flags.includes('a')
          ? `${osTitle} ${this.containerName} ${osRel} ${about.arch || 'amd64'}\r\n`
          : `${osTitle}\r\n`,
      );
    } else if (bin === 'freebsd-version') {
      this.write(`${osRel}-p7\r\n`);
    } else if (bin === 'id') {
      this.write('uid=0(root) gid=0(wheel) groups=0(wheel),5(operator)\r\n');
    } else if (bin === 'whoami') {
      this.write('root\r\n');
    } else if (bin === 'pwd') {
      this.write('/config\r\n');
    } else if (bin === 'ps') {
      const procCmd = `/usr/local/bin/${this.stackName} --data=/config`;
      if (flags.includes('u')) {
        this.write(
          [
            'USER   PID %CPU %MEM    VSZ   RSS TT  STAT STARTED    TIME COMMAND',
            `bsd      1  0.2  1.8 294812 98420  -  Ss${statSuffix}  08:00   0:04.81 ${procCmd}`,
            `root    42  0.0  0.1  14128  3280  0  Ss${statSuffix}  08:33   0:00.01 /bin/sh`,
            `root    43  0.0  0.1  13840  2916  0  R+${statSuffix}  08:33   0:00.00 ${cmd}`,
          ].join('\r\n') + '\r\n',
        );
      } else {
        this.write(
          [
            'PID TT  STAT    TIME COMMAND',
            `  1  -  Ss${statSuffix}  0:04.81 ${procCmd} (${ver})`,
            ` 42  0  Ss${statSuffix}  0:00.01 /bin/sh`,
            ` 43  0  R+${statSuffix}  0:00.00 ${cmd}`,
          ].join('\r\n') + '\r\n',
        );
      }
    } else if (bin === 'ifconfig') {
      this.write(
        [
          'lo0: flags=1008049<UP,LOOPBACK,RUNNING,MULTICAST,LOWER_UP> metric 0 mtu 16384',
          '\tinet 127.0.0.1 netmask 0xff000000',
          `${iface}: flags=1008843<UP,BROADCAST,RUNNING,SIMPLEX,MULTICAST,LOWER_UP> metric 0 mtu 1500`,
          `\tinet ${ip} netmask 0xffffff00 broadcast ${ip.replace(/\.\d+$/, '.255')}`,
        ].join('\r\n') + '\r\n',
      );
    } else if (bin === 'df') {
      const ds = st?.state?.dataset || '/dev/root';
      const parentDs = ds.includes('/') ? ds.slice(0, ds.lastIndexOf('/')) : ds;
      this.write(
        [
          'Filesystem                        Size    Used   Avail Capacity  Mounted on',
          `${parentDs.padEnd(33)} 440G    18G    422G     4%    /`,
          `${ds.padEnd(33)} 422G    64M    422G     0%    /config`,
        ].join('\r\n') + '\r\n',
      );
    } else if (bin === 'ls') {
      this.write('config.xml  logs  backups\r\n');
    } else if (bin === 'env') {
      const envText = String(st?.env || 'PUID=1000\nPGID=1000\nTZ=UTC\n').trim().replace(/\n/g, '\r\n');
      this.write(envText + '\r\n');
    } else if (bin === 'clear') {
      this.write('\x1b[2J\x1b[H');
    } else if (bin === 'exit') {
      this.write('logout\r\n');
      this.close(1000, 'logout');
      return;
    } else {
      this.write(`sh: ${bin}: not simulated in browser demo (try help)\r\n`);
    }
    this.write(this.prompt());
  }

  close(code = 1000, reason = ''): void {
    if (this.readyState === DemoShellSocket.CLOSED) return;
    this.readyState = DemoShellSocket.CLOSED;
    const ev = new CloseEvent('close', { code, reason, wasClean: true });
    this.onclose?.call(this as unknown as WebSocket, ev);
    this.dispatchEvent(ev);
  }
}

function mountDemoBanner(onReset: () => void): void {
  const attach = () => {
    if (document.getElementById('fjord-demo-pill')) return;
    const pill = document.createElement('div');
    pill.id = 'fjord-demo-pill';
    pill.setAttribute('role', 'note');
    pill.style.cssText = [
      'position:fixed',
      'right:16px',
      'bottom:12px',
      'z-index:25',
      'display:flex',
      'align-items:center',
      'gap:8px',
      'padding:5px 10px',
      'border-radius:9999px',
      'font-size:12px',
      'line-height:1.3',
      'background:var(--color-fjord-card, #28282c)',
      'color:var(--color-fjord-fg-muted, #94a3b8)',
      'border:1px solid var(--color-fjord-border, #3b3b40)',
      'box-shadow:0 4px 14px rgba(0,0,0,0.28)',
    ].join(';');

    const dot = document.createElement('span');
    dot.style.cssText =
      'width:7px;height:7px;border-radius:9999px;background:var(--color-fjord-accent, #3584e4);flex-shrink:0';
    pill.appendChild(dot);

    const label = document.createElement('span');
    label.textContent = 'Simulated host';
    pill.appendChild(label);

    const companionRoot = location.hostname === 'fjord.daemonless.io' ? 'https://daemonless.io' : location.origin;
    const linkCss =
      'color:var(--color-fjord-fg-secondary, #cbd5e1);text-decoration:underline;text-underline-offset:2px';

    const proxyLink = document.createElement('a');
    proxyLink.href = `${companionRoot}/reverse-proxy/demo/`;
    proxyLink.textContent = 'Proxy';
    proxyLink.style.cssText = linkCss;
    pill.appendChild(proxyLink);

    const cacheLink = document.createElement('a');
    cacheLink.href = `${companionRoot}/pkg-cache/demo/`;
    cacheLink.textContent = 'Cache';
    cacheLink.style.cssText = linkCss;
    pill.appendChild(cacheLink);

    const docs = document.createElement('a');
    docs.href = '../';
    docs.textContent = 'Docs';
    docs.style.cssText = linkCss;
    pill.appendChild(docs);

    const reset = document.createElement('button');
    reset.type = 'button';
    reset.textContent = 'Reset';
    reset.style.cssText = [
      'padding:1px 7px',
      'border-radius:9999px',
      'border:1px solid var(--color-fjord-border, #3b3b40)',
      'background:transparent',
      'color:var(--color-fjord-fg-secondary, #cbd5e1)',
      'cursor:pointer',
      'font-size:11px',
    ].join(';');
    reset.addEventListener('click', () => {
      if (!window.confirm('Reset the demo and discard simulated changes in this tab?')) return;
      onReset();
      window.location.reload();
    });
    pill.appendChild(reset);

    document.body.appendChild(pill);
  };

  if (document.body) attach();
  else window.addEventListener('DOMContentLoaded', attach, { once: true });
}

function installSampleLinkGuard(getSandbox: () => Promise<DemoSandbox>): void {
  let domain = 'home.arpa';
  let lanPrefix = '192.168.1.';
  let liveSandbox: DemoSandbox | null = null;
  getSandbox()
    .then((sb) => {
      liveSandbox = sb;
      const info = sb.getSampleHostsInfo();
      domain = info.domain;
      lanPrefix = info.lanPrefix;
    })
    .catch(() => {});

  const isSampleHost = (hostname: string) => {
    if (!hostname || hostname === location.hostname) return false;
    if (liveSandbox) {
      const info = liveSandbox.getSampleHostsInfo();
      domain = info.domain;
      lanPrefix = info.lanPrefix;
    }
    return (
      hostname === domain ||
      hostname.endsWith(`.${domain}`) ||
      hostname.startsWith(lanPrefix) ||
      hostname.startsWith('10.89.') ||
      hostname.startsWith('10.0.')
    );
  };

  const origOpen = window.open?.bind(window);

  const companionDemoUrl = (u: URL): string | null => {
    const match = liveSandbox?.getCompanionDemoApp(u);
    if (!match) return null;
    const root = location.hostname === 'fjord.daemonless.io' ? 'https://daemonless.io' : location.origin;
    if (match.app === 'reverse-proxy') {
      const sub = match.subpath && match.subpath !== '/' ? `#${match.subpath}` : '';
      return `${root}/reverse-proxy/demo/${sub}`;
    }
    return `${root}/pkg-cache/demo/`;
  };

  const handler = (e: MouseEvent) => {
    if (e.type === 'auxclick' && e.button !== 1) return;
    const anchor = (e.target as HTMLElement | null)?.closest?.('a[href]') as HTMLAnchorElement | null;
    if (!anchor) return;
    try {
      const u = new URL(anchor.href, location.href);
      if (u.origin !== location.origin && isSampleHost(u.hostname)) {
        e.preventDefault();
        e.stopPropagation();
        const demoUrl = companionDemoUrl(u);
        if (demoUrl) {
          if (e.type === 'auxclick' && origOpen) origOpen(demoUrl, '_blank', 'noopener');
          else location.assign(demoUrl);
          return;
        }
        toast(`Sample address (${u.origin}): in a real install this opens the running app.`, { kind: 'info' });
      }
    } catch {}
  };

  document.addEventListener('click', handler, true);
  document.addEventListener('auxclick', handler, true);

  if (origOpen) {
    window.open = ((url?: string | URL, target?: string, features?: string): WindowProxy | null => {
      if (url !== undefined) {
        try {
          const u = new URL(String(url), location.href);
          if (u.origin !== location.origin && isSampleHost(u.hostname)) {
            const demoUrl = companionDemoUrl(u);
            if (demoUrl) {
              location.assign(demoUrl);
              return null;
            }
            toast(`Sample address (${u.origin}): in a real install this opens the running app.`, { kind: 'info' });
            return null;
          }
        } catch {}
      }
      return origOpen(url, target, features);
    }) as typeof window.open;
  }
}

export function installDemoTransport(): void {
  const realFetch = window.fetch.bind(window);
  const subscribers = new Set<DemoEventSource>();

  const emitEvent = (ev: unknown) => {
    for (const sub of subscribers) sub.deliver(ev);
  };

  let sandboxPromise: Promise<DemoSandbox> | null = null;
  const getSandbox = (): Promise<DemoSandbox> => {
    if (!sandboxPromise) {
      const fixturesUrl = new URL(`${import.meta.env.BASE_URL}demo-fixtures.json`, location.href).toString();
      sandboxPromise = realFetch(fixturesUrl, { cache: 'no-cache' })
        .then((r) => {
          if (!r.ok) throw new Error(`Failed to load demo fixtures: ${r.status}`);
          return r.json() as Promise<DemoFixturesBundle>;
        })
        .then(
          (bundle) =>
            new DemoSandbox(bundle, {
              storage: window.sessionStorage,
              emitEvent,
              onUnhandledMutation: (method, path) => {
                console.warn(`[demo] unhandled request: ${method} ${path}`);
                toast('This action is not simulated in the browser demo.', { kind: 'info' });
              },
              baseUrl: import.meta.env.BASE_URL,
            }),
        );
    }
    return sandboxPromise;
  };

  window.fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
    const rawUrl = input instanceof Request ? input.url : String(input);
    const u = new URL(rawUrl, location.href);
    if (u.pathname === '/trust/check') {
      return new Response('ok', { status: 200 });
    }
    const isLocalApi =
      u.origin === location.origin &&
      (u.pathname.startsWith('/api/') ||
        u.pathname.startsWith('/catalog/') ||
        /\/catalog\/[^/]+\/manifests\/[^/]+\.yaml$/.test(u.pathname));

    if (!isLocalApi) {
      return realFetch(input, init);
    }

    const method = (init?.method || (input instanceof Request ? input.method : 'GET')).toUpperCase();
    let bodyText = '';
    if (typeof init?.body === 'string') {
      bodyText = init.body;
    } else if (input instanceof Request && method !== 'GET' && method !== 'HEAD') {
      try {
        bodyText = await input.clone().text();
      } catch {}
    }
    const sig = init?.signal ?? (input instanceof Request ? input.signal : undefined);

    const sb = await getSandbox();
    const res = await sb.handle(method, u, bodyText, realFetch, sig);
    const headers = new Headers(res.headers || {});
    if (res.stream) {
      return new Response(res.stream, { status: res.status, headers });
    }
    if (res.json !== undefined) {
      if (!headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
      return new Response(JSON.stringify(res.json), { status: res.status, headers });
    }
    const body = res.status === 204 || res.status === 304 ? null : (res.text ?? '');
    return new Response(body, { status: res.status, headers });
  };

  const NativeEventSource = window.EventSource;
  class PatchedEventSource extends DemoEventSource {
    constructor(url: string | URL, eventSourceInitDict?: EventSourceInit) {
      const u = new URL(String(url), location.href);
      if (u.origin !== location.origin || !u.pathname.startsWith('/api/events')) {
        return new NativeEventSource(url, eventSourceInitDict) as unknown as PatchedEventSource;
      }
      super(url, (es) => {
        subscribers.add(es);
        return () => subscribers.delete(es);
      });
    }
  }
  window.EventSource = PatchedEventSource as unknown as typeof EventSource;

  const NativeWebSocket = window.WebSocket;
  class PatchedWebSocket extends DemoShellSocket {
    constructor(url: string | URL, protocols?: string | string[]) {
      const u = new URL(String(url), location.href);
      if (u.host !== location.host || !u.pathname.startsWith('/api/stacks/')) {
        return new NativeWebSocket(url, protocols) as unknown as PatchedWebSocket;
      }
      super(url, getSandbox);
    }
  }
  window.WebSocket = PatchedWebSocket as unknown as typeof WebSocket;

  installSampleLinkGuard(getSandbox);
  mountDemoBanner(() => {
    clearDemoStorage(window.sessionStorage);
  });
}

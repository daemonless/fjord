import { describe, expect, it } from 'vitest';
import { detectJailDistro, stackJailDistro } from './jailDistro';

describe('detectJailDistro', () => {
  it('identifies native FreeBSD releases and OCI base images', () => {
    expect(detectJailDistro('15.1-RELEASE')).toMatchObject({
      id: 'freebsd',
      label: 'FreeBSD',
      tag: '15.1-RELEASE',
      subtitle: 'FreeBSD · 15.1-RELEASE',
    });
    expect(detectJailDistro('ghcr.io/daemonless/base-core:15')).toMatchObject({
      id: 'freebsd',
      label: 'FreeBSD',
      tag: '15',
      subtitle: 'FreeBSD · 15',
    });
    expect(detectJailDistro('ghcr.io/freebsd/freebsd-runtime:15.2')).toMatchObject({
      id: 'freebsd',
      subtitle: 'FreeBSD · 15.2',
    });
  });

  it('identifies Linux distributions and tags cleanly', () => {
    expect(detectJailDistro('registry.fedoraproject.org/fedora:rawhide')).toMatchObject({
      id: 'fedora',
      label: 'Fedora',
      subtitle: 'Fedora · rawhide',
    });
    expect(detectJailDistro('docker.io/library/alpine:3.21@sha256:abcdef')).toMatchObject({
      id: 'alpine',
      label: 'Alpine',
      subtitle: 'Alpine · 3.21',
    });
    expect(detectJailDistro('docker.io/library/debian:trixie')).toMatchObject({
      id: 'debian',
      subtitle: 'Debian · trixie',
    });
    expect(detectJailDistro('ubuntu:24.04')).toMatchObject({
      id: 'ubuntu',
      subtitle: 'Ubuntu · 24.04',
    });
    expect(detectJailDistro('archlinux:latest')).toMatchObject({
      id: 'arch',
      subtitle: 'Arch · latest',
    });
    expect(detectJailDistro('ghcr.io/void-linux/void-glibc:latest')).toMatchObject({
      id: 'void',
      subtitle: 'Void · latest',
    });
    expect(detectJailDistro('ghcr.io/void-linux/base:latest')).toMatchObject({
      id: 'void',
      subtitle: 'Void · latest',
    });
    expect(detectJailDistro('mcr.microsoft.com/devcontainers/base:ubuntu')).toMatchObject({
      id: 'ubuntu',
      subtitle: 'Ubuntu · ubuntu',
    });
  });

  it('only classifies generic leaf "base" as FreeBSD when not Linux/linuxCompat', () => {
    expect(detectJailDistro('ghcr.io/daemonless/base:15')).toMatchObject({
      id: 'freebsd',
      subtitle: 'FreeBSD · 15',
    });
    expect(detectJailDistro('custom.local/base:latest', { linuxCompat: true })).toMatchObject({
      id: 'linux',
      subtitle: 'Linux · latest',
    });
    expect(detectJailDistro('custom.local/base:latest', { hostOS: 'linux' })).toMatchObject({
      id: 'linux',
      subtitle: 'Linux · latest',
    });
  });

  it('expands compose env vars and falls back by hostOS / linuxCompat', () => {
    const d = stackJailDistro(
      {
        compose: 'services:\n  dev:\n    image: "custom.local/mybox:${TAG:-v2}"\n',
        env: '',
        linuxCompat: true,
      },
      'freebsd',
    );
    expect(d).toMatchObject({
      id: 'linux',
      label: 'Linux',
      subtitle: 'Linux · v2',
    });
  });
});

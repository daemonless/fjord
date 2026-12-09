package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	"github.com/daemonless/fjord/pkg/dataset"
	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/hostnet"
	"github.com/daemonless/fjord/pkg/sbom"
	"github.com/daemonless/fjord/pkg/stack"
	"github.com/daemonless/fjord/pkg/updates"
)

var demoFixturesOut = flag.String("demo-fixtures", "", "write demo fixtures JSON to path")

type demoFixturesBundle struct {
	Version     string                     `json:"version"`
	GeneratedAt string                     `json:"generatedAt"`
	Get         map[string]json.RawMessage `json:"get"`
	Manifests   map[string]string          `json:"manifests"`
}

type demoFixtureBackend struct {
	engine.Backend
	name     string
	statuses map[string]engine.StackStatus
	nets     []engine.Network
	vols     []engine.Volume
	used     map[string]string
	caps     engine.Capabilities
	mounts   []string
}

func (b *demoFixtureBackend) Name() string                      { return b.name }
func (b *demoFixtureBackend) Capabilities() engine.Capabilities { return b.caps }
func (b *demoFixtureBackend) Networks(context.Context) ([]engine.Network, error) {
	out := make([]engine.Network, len(b.nets))
	copy(out, b.nets)
	return out, nil
}
func (b *demoFixtureBackend) NetworkKinds() []engine.NetworkKind {
	if b.name == "appjail" {
		return []engine.NetworkKind{
			{ID: "virtualnet", Label: "NAT virtualnet"},
			{ID: "epair", Label: "LAN bridge (epair)", ParentLabel: "Bridge", Shared: true},
		}
	}
	return []engine.NetworkKind{
		{ID: "bridge", Label: "Private NAT bridge", SupportsRange: true, NeedsGateway: true},
		{ID: "epair", Label: "LAN bridge (epair)", ParentLabel: "Bridge", Shared: true, SupportsDHCP: true, SupportsRange: true, NeedsGateway: true},
	}
}
func (b *demoFixtureBackend) NetworkParents(context.Context) ([]engine.NetworkParent, error) {
	return []engine.NetworkParent{
		{Name: "bridge0", InUse: true, Subnet: "192.168.1.0/24", Gateway: "192.168.1.1", HostIP: "192.168.1.10"},
	}, nil
}
func (b *demoFixtureBackend) Volumes(context.Context) ([]engine.Volume, error) {
	out := make([]engine.Volume, len(b.vols))
	copy(out, b.vols)
	return out, nil
}
func (b *demoFixtureBackend) UsedPorts(context.Context) (map[string]string, error) {
	out := make(map[string]string, len(b.used))
	for k, v := range b.used {
		out[k] = v
	}
	return out, nil
}
func (b *demoFixtureBackend) Status(_ context.Context, st *stack.Stack) (engine.StackStatus, error) {
	if s, ok := b.statuses[st.Name]; ok {
		return s, nil
	}
	return engine.StackStatus{State: "stopped"}, nil
}
func (b *demoFixtureBackend) HostMounts(context.Context) ([]string, error) {
	return b.mounts, nil
}
func (b *demoFixtureBackend) RunningImages(context.Context, *stack.Stack) ([]engine.RunningImage, error) {
	return nil, nil
}
func (b *demoFixtureBackend) ImageRepoDigests(context.Context, string) ([]string, error) {
	return nil, nil
}
func (b *demoFixtureBackend) PruneCapabilities() engine.PruneCapabilities {
	return engine.PruneCapabilities{
		Containers: true,
		Images:     true,
		AllImages:  true,
		Volumes:    true,
		Networks:   true,
	}
}
func (b *demoFixtureBackend) DiskUsage(context.Context) ([]engine.DiskRow, error) {
	return []engine.DiskRow{
		{Type: "Images", Total: 12, Active: 9, Size: "4.1GB", Reclaimable: "640MB", RawReclaimable: 671088640},
		{Type: "Containers", Total: 9, Active: 8, Size: "218MB", Reclaimable: "14MB", RawReclaimable: 14680064},
		{Type: "Local Volumes", Total: 3, Active: 2, Size: "1.4GB", Reclaimable: "0B", RawReclaimable: 0},
	}, nil
}

func demoSeedCatalogApps() ([]map[string]any, map[string]string) {
	apps := []map[string]any{
		{
			"id":            "jellyfin",
			"name":          "Jellyfin",
			"category":      "Media Servers",
			"class":         "service",
			"description":   "Free software media system that puts you in control of managing and streaming your media.",
			"image":         "ghcr.io/daemonless/jellyfin",
			"version":       "10.11.11_1",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": true, "image": "ghcr.io/daemonless/jellyfin:pkg-latest", "version": "10.11.11_1"},
			},
		},
		{
			"id":            "radarr",
			"name":          "Radarr",
			"category":      "Media Management",
			"class":         "service",
			"description":   "Movie collection manager for Usenet and BitTorrent users.",
			"image":         "ghcr.io/daemonless/radarr",
			"version":       "7.0.3.10918",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/radarr:latest", "version": "7.0.3.10918"},
				{"id": "develop", "label": "Develop", "default": false, "image": "ghcr.io/daemonless/radarr:develop", "version": "7.0.3.10918"},
				{"id": "nightly", "label": "Nightly", "default": false, "image": "ghcr.io/daemonless/radarr:nightly", "version": "7.1.0.10940"},
				{"id": "pkg", "label": "FreeBSD quarterly packages", "default": false, "image": "ghcr.io/daemonless/radarr:pkg", "version": "7.0.2.10890"},
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": false, "image": "ghcr.io/daemonless/radarr:pkg-latest", "version": "7.0.3.10918"},
			},
		},
		{
			"id":            "sonarr",
			"name":          "Sonarr",
			"category":      "Media Management",
			"class":         "service",
			"description":   "Smart PVR for newsgroup and bittorrent users.",
			"image":         "ghcr.io/daemonless/sonarr",
			"version":       "4.0.20.3014",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/sonarr:latest", "version": "4.0.20.3014"},
				{"id": "nightly", "label": "Nightly", "default": false, "image": "ghcr.io/daemonless/sonarr:nightly", "version": "4.0.20.3014"},
				{"id": "pkg", "label": "FreeBSD quarterly packages", "default": false, "image": "ghcr.io/daemonless/sonarr:pkg", "version": "4.0.19.3001"},
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": false, "image": "ghcr.io/daemonless/sonarr:pkg-latest", "version": "4.0.20.3014"},
			},
		},
		{
			"id":            "immich",
			"name":          "Immich",
			"category":      "Photos & Media",
			"class":         "stack",
			"description":   "High performance self-hosted photo and video management solution.",
			"image":         "ghcr.io/daemonless/immich-server",
			"version":       "v3.4.2",
			"architectures": []string{"amd64"},
			"variants":      []map[string]any{},
		},
		{
			"id":            "gitea",
			"name":          "Gitea",
			"category":      "Development",
			"class":         "service",
			"description":   "Painless self-hosted all-in-one software development service.",
			"image":         "ghcr.io/daemonless/gitea",
			"version":       "28.4.0",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/gitea:latest", "version": "28.4.0"},
				{"id": "pkg", "label": "FreeBSD quarterly packages", "default": false, "image": "ghcr.io/daemonless/gitea:pkg", "version": "28.3.0"},
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": false, "image": "ghcr.io/daemonless/gitea:pkg-latest", "version": "28.4.0"},
			},
		},
		{
			"id":            "adguardhome",
			"name":          "AdGuard Home",
			"category":      "Network",
			"class":         "service",
			"description":   "Network-wide software for blocking ads and tracking.",
			"image":         "ghcr.io/daemonless/adguardhome",
			"version":       "v1.0.1",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/adguardhome:latest", "version": "v1.0.1"},
				{"id": "pkg", "label": "FreeBSD quarterly packages", "default": false, "image": "ghcr.io/daemonless/adguardhome:pkg", "version": "v1.0.1"},
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": false, "image": "ghcr.io/daemonless/adguardhome:pkg-latest", "version": "v1.0.1"},
			},
		},
		{
			"id":            "uptime-kuma",
			"name":          "Uptime Kuma",
			"category":      "Monitoring",
			"class":         "service",
			"description":   "Fancy self-hosted monitoring tool.",
			"image":         "ghcr.io/daemonless/uptime-kuma",
			"version":       "2.5.13",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/uptime-kuma:latest", "version": "2.5.13"},
			},
		},
		{
			"id":            "reverse-proxy",
			"name":          "Daemonless Reverse Proxy",
			"category":      "Network",
			"class":         "service",
			"description":   "Give every app on your network a real name with HTTPS: radarr.home.lan instead of 192.168.1.20:7878. Set up in a browser, no config files.",
			"image":         "ghcr.io/daemonless/reverse-proxy",
			"version":       "0.4.2",
			"architectures": []string{"amd64", "aarch64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/reverse-proxy:latest", "version": "0.4.2"},
			},
		},
		{
			"id":            "pkg-cache",
			"name":          "Daemonless pkg cache",
			"category":      "Infrastructure",
			"class":         "service",
			"description":   "Managed FreeBSD and Linux package caching appliance that proxies upstream mirrors to speed up builds and insulate against outages.",
			"image":         "ghcr.io/daemonless/pkg-cache",
			"version":       "0.2.1",
			"architectures": []string{"amd64", "aarch64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/pkg-cache:latest", "version": "0.2.1"},
			},
		},
		{
			"id":            "vaultwarden",
			"name":          "Vaultwarden",
			"category":      "Security",
			"class":         "service",
			"description":   "Lightweight Bitwarden-compatible password manager server.",
			"image":         "ghcr.io/daemonless/vaultwarden",
			"version":       "1.37.2_1",
			"architectures": []string{"amd64"},
			"variants": []map[string]any{
				{"id": "latest", "label": "Latest", "default": true, "image": "ghcr.io/daemonless/vaultwarden:latest", "version": "1.37.2_1"},
				{"id": "pkg", "label": "FreeBSD quarterly packages", "default": false, "image": "ghcr.io/daemonless/vaultwarden:pkg", "version": "1.37.1"},
				{"id": "pkg-latest", "label": "FreeBSD latest packages", "default": false, "image": "ghcr.io/daemonless/vaultwarden:pkg-latest", "version": "1.37.2_1"},
			},
		},
	}

	manifests := map[string]string{
		"jellyfin": `name: jellyfin
services:
  jellyfin:
    image: ghcr.io/daemonless/jellyfin:pkg-latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:8096"
    volumes:
      - "${CONFIG_DATA}:/config"
      - "${MOVIES_PATH}:/movies"
      - "${TV_PATH}:/tv"
    environment:
      - TZ=${TZ}
x-fjord:
  info:
    id: jellyfin
    name: Jellyfin
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "8096"
    - name: CONFIG_DATA
      label: App configuration
      type: zfs_dataset
      default: config
    - name: MOVIES_PATH
      label: Movie library
      type: path
    - name: TV_PATH
      label: TV library
      type: path
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"radarr": `name: radarr
services:
  radarr:
    image: ghcr.io/daemonless/radarr:latest
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.mlock: "true"
    ports:
      - "${WEB_PORT}:7878"
    volumes:
      - "${CONFIG_DATA}:/config"
      - "${MOVIES_PATH}:/movies"
      - "${DOWNLOADS_PATH}:/downloads"
    environment:
      - TZ=${TZ}
x-fjord:
  info:
    id: radarr
    name: Radarr
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "7878"
    - name: CONFIG_DATA
      label: App configuration
      type: zfs_dataset
      default: config
    - name: MOVIES_PATH
      label: Movie library
      type: path
    - name: DOWNLOADS_PATH
      label: Downloads folder
      type: path
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"sonarr": `name: sonarr
services:
  sonarr:
    image: ghcr.io/daemonless/sonarr:latest
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.mlock: "true"
    ports:
      - "${WEB_PORT}:8989"
    volumes:
      - "${CONFIG_DATA}:/config"
      - "${TV_PATH}:/tv"
      - "${DOWNLOADS_PATH}:/downloads"
    environment:
      - TZ=${TZ}
x-fjord:
  info:
    id: sonarr
    name: Sonarr
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "8989"
    - name: CONFIG_DATA
      label: App configuration
      type: zfs_dataset
      default: config
    - name: TV_PATH
      label: TV library
      type: path
    - name: DOWNLOADS_PATH
      label: Downloads folder
      type: path
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"immich": `name: immich
services:
  immich-server:
    image: ghcr.io/daemonless/immich-server:latest
    restart: unless-stopped
    depends_on:
      - redis
      - database
    ports:
      - "${WEB_PORT}:2283"
    volumes:
      - "${PHOTOS_PATH}:/data"
    environment:
      - DB_HOSTNAME=database
      - REDIS_HOSTNAME=redis
      - DB_PASSWORD=${DB_PASSWORD}
      - TZ=${TZ}
  redis:
    image: ghcr.io/daemonless/redis:latest
    restart: unless-stopped
    volumes:
      - "${REDIS_DATA}:/config"
  database:
    image: ghcr.io/daemonless/immich-postgres:18
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.sysvipc: "true"
    volumes:
      - "${DB_DATA}:/var/lib/postgresql/data"
    environment:
      - POSTGRES_PASSWORD=${DB_PASSWORD}
      - POSTGRES_USER=postgres
      - POSTGRES_DB=immich
x-fjord:
  info:
    id: immich
    name: Immich
    class: stack
    web_port: "${WEB_PORT}"
  networking:
    '*': private
    immich-server: default
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "2283"
    - name: PHOTOS_PATH
      label: Photo library
      type: path
    - name: REDIS_DATA
      label: Cache data
      type: zfs_dataset
      default: redis
    - name: DB_DATA
      label: Database data
      type: zfs_dataset
      default: db
    - name: DB_PASSWORD
      label: Database password
      type: secret
      generate: true
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"gitea": `name: gitea
services:
  gitea:
    image: ghcr.io/daemonless/gitea:latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:3000"
      - "${SSH_PORT}:22"
    volumes:
      - "${CONFIG_DATA}:/config"
    environment:
      - GITEA__server__ROOT_URL=${PUBLIC_URL}
      - GITEA__database__DB_TYPE=${GITEA__database__DB_TYPE}
      - GITEA__database__HOST=${GITEA__database__HOST}
      - GITEA__database__USER=${GITEA__database__USER}
      - GITEA__database__PASSWD=${GITEA__database__PASSWD}
      - GITEA__database__NAME=${GITEA__database__NAME}
      - TZ=${TZ}
x-fjord:
  info:
    id: gitea
    name: Gitea
    web_port: "${WEB_PORT}"
  networking:
    '*': private
    gitea: default
  choices:
    - id: database
      kind: database
      label: Database
      default: sqlite
      options:
        - id: sqlite
          label: SQLite
          doc: A file in the app's config folder.
          env:
            GITEA__database__DB_TYPE: sqlite3
        - id: postgres
          label: PostgreSQL
          doc: One more container, its data in its own folder.
          env:
            GITEA__database__DB_TYPE: postgres
            GITEA__database__HOST: postgres
          defaults:
            DATABASE_LOCATION: '{{base}}/{{stack}}/postgres'
            GITEA__database__NAME: gitea
            GITEA__database__USER: gitea
          secrets:
            - GITEA__database__PASSWD
          services: |
            postgres:
              image: ghcr.io/daemonless/postgres:17
              restart: always
              annotations:
                org.freebsd.jail.allow.sysvipc: "true"
              environment:
                - POSTGRES_USER=${GITEA__database__USER}
                - POSTGRES_PASSWORD=${GITEA__database__PASSWD}
                - POSTGRES_DB=${GITEA__database__NAME}
              volumes:
                - "${DATABASE_LOCATION}:/var/lib/postgresql/data"
          depends_on:
            gitea:
              - postgres
          hostnames:
            postgres: GITEA__database__HOST
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "3000"
    - name: SSH_PORT
      label: Git SSH port
      type: port
      default: "2222"
    - name: CONFIG_DATA
      label: Repository data
      type: zfs_dataset
      default: config
    - name: PUBLIC_URL
      label: Public URL
      type: public_url
      optional: true
    - name: GITEA__database__DB_TYPE
      type: string
      default: ""
      optional: true
    - name: GITEA__database__HOST
      type: string
      default: ""
      optional: true
    - name: GITEA__database__USER
      type: string
      default: ""
      optional: true
    - name: GITEA__database__PASSWD
      type: secret
      default: ""
      optional: true
    - name: GITEA__database__NAME
      type: string
      default: ""
      optional: true
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"adguardhome": `name: adguardhome
services:
  adguardhome:
    image: ghcr.io/daemonless/adguardhome:latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:3000"
      - "53:53"
      - "53:53/udp"
    volumes:
      - "${CONF_DATA}:/opt/adguardhome/conf"
      - "${WORK_DATA}:/opt/adguardhome/work"
    environment:
      - TZ=${TZ}
x-fjord:
  info:
    id: adguardhome
    name: AdGuard Home
    web_port: "${WEB_PORT}"
  appjail:
    director: |
      options:
        - virtualnet: ':<random> default'
        - nat:
      services:
        adguardhome:
          name: adguardhome
          options:
            - expose: !ENV '${WEB_PORT}:3000 proto:tcp'
          volumes:
            - conf: /opt/adguardhome/conf
            - work: /opt/adguardhome/work
      volumes:
        conf:
          device: !ENV '${CONF_DATA}'
        work:
          device: !ENV '${WORK_DATA}'
    makejail: |
      ARG tag=latest
      OPTION container=boot
      OPTION overwrite=force
      OPTION from=ghcr.io/daemonless/adguardhome:${tag}
  variables:
    - name: WEB_PORT
      label: Admin Web UI
      type: port
      default: "3000"
    - name: CONF_DATA
      label: Configuration
      type: zfs_dataset
      default: conf
    - name: WORK_DATA
      label: Work data
      type: zfs_dataset
      default: work
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"uptime-kuma": `name: uptime-kuma
services:
  uptime-kuma:
    image: ghcr.io/daemonless/uptime-kuma:latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:3001"
    volumes:
      - "${DATA_DIR}:/app/data"
    environment:
      - TZ=${TZ}
x-fjord:
  info:
    id: uptime-kuma
    name: Uptime Kuma
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "3001"
    - name: DATA_DIR
      label: Monitor data
      type: zfs_dataset
      default: data
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
		"reverse-proxy": `name: reverse-proxy
services:
  reverse-proxy:
    image: ghcr.io/daemonless/reverse-proxy:latest
    restart: always
    ports:
      - "${PORT_80}:80"
      - "${PORT_443}:443"
      - "${WEB_PORT}:8443"
    volumes:
      - "${CONFIG_DATA}:/config"
      - "${DATA_DATA}:/data"
    environment:
      - PUID=${PUID}
      - PGID=${PGID}
      - TZ=${TZ}
      - RP_PAIRING_KEY=${RP_PAIRING_KEY}
      - RP_PAIRING_NAME=${RP_PAIRING_NAME}
      - RP_PAIRING_ID=${RP_PAIRING_ID}
      - RP_SETUP_TOKEN=${RP_SETUP_TOKEN}
      - RP_PAIRING_URL=${RP_PAIRING_URL}
x-fjord:
  info:
    id: reverse-proxy
    name: Daemonless Reverse Proxy
    web_port: "${WEB_PORT}"
    web_https: true
  provides:
    names:
      port: 8443
      key: "${RP_PAIRING_KEY}"
      setup_token: "${RP_SETUP_TOKEN}"
      client_url: "${RP_PAIRING_URL}"
      client_id: "${RP_PAIRING_ID}"
      client_name: "${RP_PAIRING_NAME}"
  choices:
    - id: container_labels
      label: Names from container labels
      doc: Containers on this machine with io.daemonless.proxy labels get names here.
      default: "off"
      options:
        - id: "off"
          label: "Off"
        - id: "on"
          label: "On: the proxy reads podman's socket"
          env:
            RP_PODMAN_DIR: /var/run/podman
  variables:
    - name: PORT_80
      label: "HTTP: trust page and redirects to HTTPS"
      type: port
      default: "80"
    - name: PORT_443
      label: "HTTPS: your hosts"
      type: port
      default: "443"
    - name: WEB_PORT
      label: Admin UI (HTTPS)
      type: port
      default: "8443"
    - name: CONFIG_DATA
      label: Admin state and secrets
      type: zfs_dataset
      default: config
    - name: DATA_DATA
      label: Certificates, ACME account and the internal CA
      type: zfs_dataset
      default: data
    - name: PUID
      label: User ID for the admin process
      type: string
      default: "1000"
    - name: PGID
      label: Group ID for the admin process
      type: string
      default: "1000"
    - name: TZ
      label: Timezone
      type: string
      default: UTC
    - name: RP_PAIRING_KEY
      type: secret
      generate: true
    - name: RP_SETUP_TOKEN
      type: secret
      generate: true
    - name: RP_PAIRING_NAME
      type: string
      default: fjord
      optional: true
    - name: RP_PAIRING_ID
      type: string
      optional: true
    - name: RP_PAIRING_URL
      type: string
      optional: true
`,
		"pkg-cache": `name: pkg-cache
services:
  pkg-cache:
    image: ghcr.io/daemonless/pkg-cache:latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:80"
    volumes:
      - "${CONFIG_DATA}:/config"
      - "${CACHE_DATA}:/cache"
    environment:
      - TZ=${TZ}
      - PKG_UPSTREAM=${PKG_UPSTREAM}
      - PKG_CACHE_SIZE=${PKG_CACHE_SIZE}
      - SKIP_CHOWN=${SKIP_CHOWN}
      - PKG_LOG_MAX_SIZE=${PKG_LOG_MAX_SIZE}
      - PKG_CACHE_PKG=${PKG_CACHE_PKG}
      - PKG_CACHE_APT=${PKG_CACHE_APT}
      - PKG_CACHE_DNF=${PKG_CACHE_DNF}
      - PKG_CACHE_APK=${PKG_CACHE_APK}
      - PKG_CACHE_PACMAN=${PKG_CACHE_PACMAN}
x-fjord:
  info:
    id: pkg-cache
    name: Daemonless pkg cache
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: HTTP stats page and mirror endpoint
      type: port
      default: "80"
    - name: CONFIG_DATA
      label: Logs and persisted stats totals
      type: zfs_dataset
      default: config
    - name: CACHE_DATA
      label: Package cache storage (proxy_cache)
      type: zfs_dataset
      default: cache
    - name: TZ
      label: Timezone
      type: string
      default: UTC
    - name: PKG_UPSTREAM
      label: FreeBSD pkg mirror to proxy
      type: string
      default: pkg.FreeBSD.org
    - name: PKG_CACHE_SIZE
      label: Max on-disk cache size
      type: size
      default: 50g
    - name: SKIP_CHOWN
      label: Skip startup recursive chown after first start
      type: bool
      default: "true"
    - name: PKG_LOG_MAX_SIZE
      label: Size cap for each on-disk log
      type: size
      default: 50m
    - name: PKG_CACHE_PKG
      label: Cache FreeBSD pkg repositories and /vuxml/
      type: bool
      default: "true"
      optional: true
    - name: PKG_CACHE_APT
      label: Cache apt repositories (Debian and Ubuntu)
      type: bool
      default: "true"
      optional: true
    - name: PKG_CACHE_DNF
      label: Cache dnf repositories (Fedora and EPEL)
      type: bool
      default: "true"
      optional: true
    - name: PKG_CACHE_APK
      label: Cache Alpine apk repositories
      type: bool
      default: "true"
      optional: true
    - name: PKG_CACHE_PACMAN
      label: Cache Arch Linux pacman repositories
      type: bool
      default: "true"
      optional: true
`,
		"vaultwarden": `name: vaultwarden
services:
  vaultwarden:
    image: ghcr.io/daemonless/vaultwarden:latest
    restart: unless-stopped
    ports:
      - "${WEB_PORT}:80"
    volumes:
      - "${CONFIG_DATA}:/config"
    environment:
      - SIGNUPS_ALLOWED=${SIGNUPS_ALLOWED}
      - DOMAIN=${PUBLIC_URL}
      - TZ=${TZ}
x-fjord:
  info:
    id: vaultwarden
    name: Vaultwarden
    web_port: "${WEB_PORT}"
  variables:
    - name: WEB_PORT
      label: Web UI
      type: port
      default: "80"
    - name: CONFIG_DATA
      label: Data directory (database, attachments, icons)
      type: zfs_dataset
      default: config
    - name: SIGNUPS_ALLOWED
      label: Allow new signups
      type: bool
      default: "true"
    - name: PUBLIC_URL
      label: Public HTTPS URL
      type: public_url
      optional: true
    - name: TZ
      label: Timezone
      type: string
      default: UTC
`,
	}
	return apps, manifests
}

func TestDemoFixtures(t *testing.T) {
	root := t.TempDir()
	stacksDir := filepath.Join(root, "stacks")
	appDataDir := filepath.Join(root, "containers")
	if err := os.MkdirAll(filepath.Join(appDataDir, "vaultwarden", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "vaultwarden", "config", "db.sqlite3"), bytes.Repeat([]byte("v"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	cniDir := filepath.Join(root, "cni")
	if err := os.MkdirAll(cniDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hostnet.UseConflists(cniDir))
	lanConflist := `{"cniVersion":"0.4.0","name":"lan","plugins":[{"type":"epair","bridge":"bridge0","ipam":{"type":"host-local","ranges":[[{"subnet":"192.168.1.0/24","gateway":"192.168.1.1","rangeStart":"192.168.1.40","rangeEnd":"192.168.1.90"}]]}}]}`
	if err := os.WriteFile(filepath.Join(cniDir, "lan.conflist"), []byte(lanConflist), 0o644); err != nil {
		t.Fatal(err)
	}

	origHasZFS := hasZFSStorageFn
	origPlanLoc := planLocationDatasetFn
	origJailed := storageJailedFn
	origListLive := listLiveDatasetsFn
	origListKept := listKeptCopiesFn
	origListSnaps := listSnapshotsFn
	origMount := datasetMountFn
	origAt := datasetAtFn
	origOwned := datasetOwnedFn
	t.Cleanup(func() {
		hasZFSStorageFn = origHasZFS
		planLocationDatasetFn = origPlanLoc
		storageJailedFn = origJailed
		listLiveDatasetsFn = origListLive
		listKeptCopiesFn = origListKept
		listSnapshotsFn = origListSnaps
		datasetMountFn = origMount
		datasetAtFn = origAt
		datasetOwnedFn = origOwned
	})

	baseTime := time.Unix(1790000000, 0).UTC()
	hasZFSStorageFn = func(context.Context) bool { return true }
	storageJailedFn = func() bool { return false }
	planLocationDatasetFn = func(_ context.Context, p string) dataset.LocationPlan {
		return dataset.LocationPlan{Path: p, Dataset: "zroot/containers", AlreadyDataset: true}
	}
	listLiveDatasetsFn = func(context.Context) ([]dataset.LiveDataset, error) {
		return []dataset.LiveDataset{
			{Name: "zroot/containers/vaultwarden", Mountpoint: filepath.Join(appDataDir, "vaultwarden"), Stack: "vaultwarden", UsedBytes: 19293798},
		}, nil
	}
	listKeptCopiesFn = func(context.Context, string) ([]dataset.KeptCopy, error) { return nil, nil }
	listSnapshotsFn = func(_ context.Context, ds string, _ bool) ([]dataset.SnapInfo, error) {
		if ds == "zroot/containers/vaultwarden" {
			return []dataset.SnapInfo{{Name: ds + "@fjord-update-1789900000", Kind: "update", Created: baseTime.Add(-24 * time.Hour), UsedBytes: 1048576}}, nil
		}
		return nil, nil
	}
	datasetMountFn = func(_ context.Context, ds string) string {
		return filepath.Join(appDataDir, filepath.Base(ds))
	}
	datasetAtFn = func(_ context.Context, p string) (string, bool) {
		for _, prefix := range []string{appDataDir, "/containers"} {
			if strings.HasPrefix(p, prefix) {
				rel := strings.TrimPrefix(strings.TrimPrefix(p, prefix), "/")
				if rel == "" {
					return "zroot/containers", true
				}
				return "zroot/containers/" + strings.SplitN(rel, "/", 2)[0], true
			}
		}
		return "", false
	}
	datasetOwnedFn = func(context.Context, string, string) error { return nil }

	retDays := 30
	if err := updateSettings(root, func(st *savedSettings) {
		st.SetupDone = true
		st.AutoUpdateOffered = true
		st.AppData = []string{appDataDir}
		st.DefaultNetwork = "lan"
		st.Timezone = "UTC"
		st.RestorePointDefault = "updates"
		st.RestorePointRetentionDays = &retDays
		st.RestorePointDailyTime = "02:00"
		st.FolderSets = []FolderSet{
			{ID: "movies", Name: "Movies", Folders: []string{"/tank/media/movies"}, Match: "MOVIE|FILM"},
			{ID: "tv", Name: "TV Shows", Folders: []string{"/tank/media/tv"}, Match: "TV|SERIES|SHOW"},
			{ID: "downloads", Name: "Downloads", Folders: []string{"/tank/downloads"}, Match: "DOWNLOAD"},
			{ID: "photos", Name: "Photos", Folders: []string{"/tank/photos"}, Match: "PHOTO|UPLOAD"},
		}
	}); err != nil {
		t.Fatal(err)
	}

	keptRecs := []keptRecord{{
		Path:      filepath.Join(appDataDir, "vaultwarden"),
		Dataset:   "zroot/containers/vaultwarden",
		Name:      "vaultwarden",
		AppID:     "vaultwarden",
		Catalog:   "daemonless",
		DeletedAt: baseTime.Add(-36 * time.Hour),
		Version:   "1.37.1",
	}}
	rawKept, err := json.Marshal(keptRecs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptDataPath(root), rawKept, 0o600); err != nil {
		t.Fatal(err)
	}

	seedApps, allManifests := demoSeedCatalogApps()
	cat := seedTestCatalog(t, root, "daemonless", seedApps, allManifests)
	sources := []catalog.Source(defaultCatalogs("freebsd"))
	cat.SetSources(sources)
	if len(sources) > 0 {
		srcDir := filepath.Join(root, "catalog", sources[0].ID)
		if err := os.MkdirAll(filepath.Join(srcDir, "manifests"), 0o755); err != nil {
			t.Fatal(err)
		}
		rawCat, err := json.Marshal(map[string]any{"apps": seedApps})
		if err != nil {
			t.Fatal(err)
		}
		catFile := filepath.Join(srcDir, "catalog.json")
		if err := os.WriteFile(catFile, rawCat, 0o644); err != nil {
			t.Fatal(err)
		}
		for id, m := range allManifests {
			if err := os.WriteFile(filepath.Join(srcDir, "manifests", id+".yaml"), []byte(m), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if extDir := os.Getenv("FJORD_DEMO_CATALOG_DIR"); extDir != "" {
			if rawExt, err := os.ReadFile(filepath.Join(extDir, "catalog.json")); err == nil {
				if err := os.WriteFile(catFile, rawExt, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if ents, err := os.ReadDir(filepath.Join(extDir, "manifests")); err == nil {
				for _, ent := range ents {
					if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".yaml") {
						b, err := os.ReadFile(filepath.Join(extDir, "manifests", ent.Name()))
						if err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(srcDir, "manifests", ent.Name()), b, 0o644); err != nil {
							t.Fatal(err)
						}
						allManifests[strings.TrimSuffix(ent.Name(), ".yaml")] = string(b)
					}
				}
			}
		}
		if err := os.Chtimes(catFile, baseTime, baseTime); err != nil {
			t.Fatal(err)
		}
	}

	mgr := stack.NewManager(stacksDir)
	type stackSeed struct {
		name      string
		display   string
		appID     string
		group     string
		order     int
		engine    string
		desired   string
		version   string
		rpPolicy  string
		updPolicy string
		choices   map[string]string
		compose   string
		env       string
		director  string
		makejail  string
		status    engine.StackStatus
	}

	seeds := []stackSeed{
		{
			name: "reverse-proxy", display: "Reverse Proxy", appID: "reverse-proxy", group: "Infrastructure", order: 1,
			desired: "running", version: "0.4.2", rpPolicy: "updates", updPolicy: "minor",
			choices: map[string]string{"container_labels": "off"},
			compose: `name: reverse-proxy
services:
  reverse-proxy:
    image: ghcr.io/daemonless/reverse-proxy:latest
    restart: always
    networks:
      lan:
        ipv4_address: 192.168.1.40
    volumes:
      - /containers/reverse-proxy/config:/config
      - /containers/reverse-proxy/data:/data
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=UTC
      - RP_PAIRING_NAME=fjord
      - RP_PAIRING_ID=demo-freebsd
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
  web_https: true
`,
			env: "PORT_80=80\nPORT_443=443\nWEB_PORT=8443\nPUID=1000\nPGID=1000\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "reverse-proxy_reverse-proxy_1", Service: "reverse-proxy", State: "running",
					Exposed:   []int{80, 443, 8443},
					Addresses: map[string]string{"lan": "192.168.1.40"},
				}},
			},
		},
		{
			name: "pkg-cache", display: "pkg-cache", appID: "pkg-cache", group: "Infrastructure", order: 2,
			desired: "running", version: "0.2.1", rpPolicy: "updates", updPolicy: "minor",
			compose: `name: pkg-cache
services:
  pkg-cache:
    image: ghcr.io/daemonless/pkg-cache:latest
    restart: unless-stopped
    networks:
      lan:
        ipv4_address: 192.168.1.39
    volumes:
      - /containers/pkg-cache/config:/config
      - /containers/pkg-cache/cache:/cache
    environment:
      - TZ=UTC
      - PKG_UPSTREAM=pkg.FreeBSD.org
      - PKG_CACHE_SIZE=50g
      - SKIP_CHOWN=true
      - PKG_LOG_MAX_SIZE=50m
      - PKG_CACHE_PKG=true
      - PKG_CACHE_APT=true
      - PKG_CACHE_DNF=true
      - PKG_CACHE_APK=true
      - PKG_CACHE_PACMAN=true
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=80\nPKG_UPSTREAM=pkg.FreeBSD.org\nPKG_CACHE_SIZE=50g\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "pkg-cache_pkg-cache_1", Service: "pkg-cache", State: "running",
					Exposed:   []int{80},
					Addresses: map[string]string{"lan": "192.168.1.39"},
				}},
			},
		},
		{
			name: "jellyfin", display: "Jellyfin", appID: "jellyfin", group: "Media", order: 4,
			desired: "running", version: "10.11.11_1", rpPolicy: "updates", updPolicy: "minor",
			compose: `name: jellyfin
services:
  jellyfin:
    image: ghcr.io/daemonless/jellyfin:pkg-latest
    restart: unless-stopped
    networks:
      lan:
        ipv4_address: 192.168.1.41
    volumes:
      - /containers/jellyfin/config:/config
      - /tank/media/movies:/movies
      - /tank/media/tv:/tv
    environment:
      - TZ=UTC
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=8096\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "jellyfin_jellyfin_1", Service: "jellyfin", State: "running",
					Exposed:   []int{8096},
					Addresses: map[string]string{"lan": "192.168.1.41"},
				}},
			},
		},
		{
			name: "radarr", display: "Radarr", appID: "radarr", group: "Media", order: 5,
			desired: "running", version: "7.0.2.10890", rpPolicy: "updates", updPolicy: "patch",
			compose: `name: radarr
services:
  radarr:
    image: ghcr.io/daemonless/radarr:latest
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.mlock: "true"
    networks:
      lan:
        ipv4_address: 192.168.1.42
    volumes:
      - /containers/radarr/config:/config
      - /tank/media/movies:/movies
      - /tank/downloads:/downloads
    environment:
      - TZ=UTC
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=7878\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "radarr_radarr_1", Service: "radarr", State: "running",
					Exposed:   []int{7878},
					Addresses: map[string]string{"lan": "192.168.1.42"},
				}},
			},
		},
		{
			name: "sonarr", display: "Sonarr", appID: "sonarr", group: "Media", order: 6,
			desired: "running", version: "4.0.20.3014", rpPolicy: "updates", updPolicy: "patch",
			compose: `name: sonarr
services:
  sonarr:
    image: ghcr.io/daemonless/sonarr:latest
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.mlock: "true"
    networks:
      lan:
        ipv4_address: 192.168.1.43
    volumes:
      - /containers/sonarr/config:/config
      - /tank/media/tv:/tv
      - /tank/downloads:/downloads
    environment:
      - TZ=UTC
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=8989\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "sonarr_sonarr_1", Service: "sonarr", State: "running",
					Exposed:   []int{8989},
					Addresses: map[string]string{"lan": "192.168.1.43"},
				}},
			},
		},
		{
			name: "immich", display: "Immich", appID: "immich", order: 7,
			desired: "running", version: "v3.4.2", rpPolicy: "daily",
			compose: `name: immich
services:
  immich-server:
    image: ghcr.io/daemonless/immich-server:latest
    restart: unless-stopped
    depends_on:
      - redis
      - database
    networks:
      lan:
        ipv4_address: 192.168.1.44
      fjord-immich: {}
    volumes:
      - /tank/photos:/data
    environment:
      - DB_HOSTNAME=database
      - REDIS_HOSTNAME=redis
      - TZ=UTC
  redis:
    image: ghcr.io/daemonless/redis:latest
    restart: unless-stopped
    networks:
      fjord-immich: {}
    volumes:
      - /containers/immich/redis:/config
  database:
    image: ghcr.io/daemonless/immich-postgres:18
    restart: unless-stopped
    annotations:
      org.freebsd.jail.allow.sysvipc: "true"
    networks:
      fjord-immich: {}
    volumes:
      - /containers/immich/db:/var/lib/postgresql/data
    environment:
      - POSTGRES_USER=postgres
      - POSTGRES_DB=immich
networks:
  lan:
    external: true
  fjord-immich:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=2283\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{
					{
						Name: "immich_immich-server_1", Service: "immich-server", State: "running",
						Exposed:   []int{2283},
						Addresses: map[string]string{"lan": "192.168.1.44", "fjord-immich": "10.89.4.2"},
					},
					{
						Name: "immich_redis_1", Service: "redis", State: "running",
						Exposed:   []int{6379},
						Addresses: map[string]string{"fjord-immich": "10.89.4.3"},
					},
					{
						Name: "immich_database_1", Service: "database", State: "running",
						Exposed:   []int{5432},
						Addresses: map[string]string{"fjord-immich": "10.89.4.4"},
					},
				},
			},
		},
		{
			name: "gitea", display: "Gitea", appID: "gitea", order: 8,
			desired: "running", version: "28.4.0", rpPolicy: "daily",
			choices: map[string]string{"database": "postgres"},
			compose: `name: gitea
services:
  gitea:
    image: ghcr.io/daemonless/gitea:latest
    restart: unless-stopped
    depends_on:
      - postgres
    networks:
      lan:
        ipv4_address: 192.168.1.45
      fjord-gitea: {}
    volumes:
      - /containers/gitea/config:/config
    environment:
      - GITEA__server__ROOT_URL=https://git.home.arpa
      - GITEA__database__DB_TYPE=postgres
      - GITEA__database__HOST=postgres
      - TZ=UTC
  postgres:
    image: ghcr.io/daemonless/postgres:17
    restart: always
    annotations:
      org.freebsd.jail.allow.sysvipc: "true"
    networks:
      fjord-gitea: {}
    volumes:
      - /containers/gitea/postgres:/var/lib/postgresql/data
    environment:
      - POSTGRES_USER=gitea
      - POSTGRES_DB=gitea
networks:
  lan:
    external: true
  fjord-gitea:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=3000\nSSH_PORT=2222\nPUBLIC_URL=https://git.home.arpa\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{
					{
						Name: "gitea_gitea_1", Service: "gitea", State: "running",
						Exposed:   []int{3000, 22},
						Addresses: map[string]string{"lan": "192.168.1.45", "fjord-gitea": "10.89.5.2"},
					},
					{
						Name: "gitea_postgres_1", Service: "postgres", State: "running",
						Exposed:   []int{5432},
						Addresses: map[string]string{"fjord-gitea": "10.89.5.3"},
					},
				},
			},
		},
		{
			name: "adguardhome", display: "AdGuard Home", appID: "adguardhome", engine: "appjail", group: "Infrastructure", order: 3,
			desired: "running", version: "v1.0.1", rpPolicy: "updates",
			compose: `name: adguardhome
services:
  adguardhome:
    image: ghcr.io/daemonless/adguardhome:latest
    restart: unless-stopped
    networks:
      lan:
        ipv4_address: 192.168.1.53
    volumes:
      - /containers/adguardhome/conf:/opt/adguardhome/conf
      - /containers/adguardhome/work:/opt/adguardhome/work
    environment:
      - TZ=UTC
networks:
  lan:
    external: true
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=3000\nTZ=UTC\n",
			director: `options:
  - virtualnet: 'lan:adguard default address:192.168.1.53'
services:
  adguardhome:
    name: adguardhome
    options:
      - from: 'ghcr.io/daemonless/adguardhome:latest'
    volumes:
      - conf: /opt/adguardhome/conf
      - work: /opt/adguardhome/work
volumes:
  conf:
    device: /containers/adguardhome/conf
  work:
    device: /containers/adguardhome/work
`,
			makejail: "ARG tag=latest\nOPTION container=boot\nOPTION overwrite=force\nOPTION from=ghcr.io/daemonless/adguardhome:${tag}\n",
			status: engine.StackStatus{
				State: "running",
				Containers: []engine.ContainerStatus{{
					Name: "adguardhome", Service: "adguardhome", State: "running",
					Exposed:   []int{3000, 53},
					Addresses: map[string]string{"lan": "192.168.1.53"},
				}},
			},
		},
		{
			name: "uptime-kuma", display: "Uptime Kuma", appID: "uptime-kuma", order: 9,
			desired: "stopped", version: "2.5.13", rpPolicy: "updates",
			compose: `name: uptime-kuma
services:
  uptime-kuma:
    image: ghcr.io/daemonless/uptime-kuma:latest
    restart: unless-stopped
    ports:
      - "3001:3001"
    volumes:
      - /containers/uptime-kuma/data:/app/data
    environment:
      - TZ=UTC
x-fjord:
  web_port: "${WEB_PORT}"
`,
			env: "WEB_PORT=3001\nTZ=UTC\n",
			status: engine.StackStatus{
				State: "stopped",
				Containers: []engine.ContainerStatus{{
					Name: "uptime-kuma_uptime-kuma_1", Service: "uptime-kuma", State: "stopped",
				}},
			},
		},
	}

	podStatuses := map[string]engine.StackStatus{}
	ajStatuses := map[string]engine.StackStatus{}
	for _, s := range seeds {
		st := &stack.Stack{
			Name:     s.name,
			Compose:  s.compose,
			Env:      s.env,
			Director: s.director,
			Makejail: s.makejail,
		}
		if err := mgr.Save(st); err != nil {
			t.Fatal(err)
		}
		if m, ok := allManifests[s.appID]; ok {
			if err := os.WriteFile(filepath.Join(stacksDir, s.name, "manifest.yaml"), []byte(m), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		eng := s.engine
		if eng == "" {
			eng = "podman"
		}
		state := &stack.State{
			SchemaVersion: 1,
			Origin: stack.OriginInfo{
				Type:    "catalog",
				AppID:   s.appID,
				Catalog: "daemonless",
			},
			DesiredState:       s.desired,
			Engine:             eng,
			DisplayName:        s.display,
			Group:              s.group,
			Order:              s.order,
			AppVersion:         s.version,
			InstalledAt:        baseTime.Add(-7 * 24 * time.Hour).Format(time.RFC3339),
			UpdatedAt:          baseTime.Add(-2 * 24 * time.Hour).Format(time.RFC3339),
			Dataset:            "zroot/containers/" + s.name,
			UpdatePolicy:       s.updPolicy,
			RestorePointPolicy: s.rpPolicy,
			Choices:            s.choices,
		}
		if s.name == "radarr" {
			state.Rollback = map[string]stack.RollbackImage{
				"radarr": {Ref: "ghcr.io/daemonless/radarr:latest@sha256:9c4d1f2e8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d", At: baseTime.Add(-5 * 24 * time.Hour).Format(time.RFC3339)},
			}
		}
		if err := mgr.SaveState(s.name, state); err != nil {
			t.Fatal(err)
		}
		if eng == "appjail" {
			ajStatuses[s.name] = s.status
		} else {
			podStatuses[s.name] = s.status
		}
	}

	podBe := &demoFixtureBackend{
		name:     "podman",
		statuses: podStatuses,
		caps: engine.Capabilities{
			RemoteVolumes:   true,
			NetworkRemove:   true,
			UpdateServices:  true,
			PinServices:     true,
			RestartPolicies: []string{"no", "on-failure", "always", "unless-stopped"},
			RestartOnExit:   true,
		},
		nets: []engine.Network{
			{
				Name:          "podman",
				Driver:        "bridge",
				Subnet:        "10.88.0.0/16",
				Gateway:       "10.88.0.1",
				AddressSource: "engine",
			},
			{
				Name:          "lan",
				Driver:        "epair",
				Bridge:        "bridge0",
				Subnet:        "192.168.1.0/24",
				Gateway:       "192.168.1.1",
				RangeStart:    "192.168.1.35",
				RangeEnd:      "192.168.1.90",
				AddressSource: "pool",
				Editable:      "safe",
				Engines:       []string{"podman", "appjail"},
			},
			{
				Name:          "fjord-immich",
				Driver:        "bridge",
				Subnet:        "10.89.4.0/24",
				Gateway:       "10.89.4.1",
				Private:       true,
				OwnedBy:       "immich",
				AddressSource: "pool",
			},
			{
				Name:          "fjord-gitea",
				Driver:        "bridge",
				Subnet:        "10.89.5.0/24",
				Gateway:       "10.89.5.1",
				Private:       true,
				OwnedBy:       "gitea",
				AddressSource: "pool",
			},
		},
		vols: []engine.Volume{
			{Name: "immich-model-cache", Driver: "local", Mountpoint: "/var/db/containers/storage/volumes/immich-model-cache/_data", CreatedAt: baseTime.Add(-6 * 24 * time.Hour).Format(time.RFC3339)},
			{Name: "nas-backups", Driver: "local", Kind: "nfs", Mountpoint: "/var/db/containers/storage/volumes/nas-backups/_data", Options: map[string]string{"device": "192.168.1.2:/tank/backups", "type": "nfs"}, CreatedAt: baseTime.Add(-10 * 24 * time.Hour).Format(time.RFC3339)},
		},
		used: map[string]string{
			"8080/tcp": "reverse-proxy",
			"3001/tcp": "uptime-kuma",
		},
	}

	ajBe := &demoFixtureBackend{
		name:     "appjail",
		statuses: ajStatuses,
		caps: engine.Capabilities{
			RestartPolicies: []string{"no", "always", "unless-stopped"},
		},
		nets: []engine.Network{
			{
				Name:          "ajnet",
				Driver:        "virtualnet",
				Subnet:        "10.0.0.0/24",
				Gateway:       "10.0.0.1",
				AddressSource: "engine",
			},
			{
				Name:          "lan",
				Driver:        "epair",
				Bridge:        "bridge0",
				Subnet:        "192.168.1.0/24",
				Gateway:       "192.168.1.1",
				AddressSource: "static",
				Static:        true,
				Engines:       []string{"podman", "appjail"},
			},
		},
	}

	hist := history.New(root)
	histEntries := []history.Entry{
		{At: baseTime.Add(-6 * 24 * time.Hour), Stack: "jellyfin", Action: history.Install, Trigger: history.ByYou, Result: history.OK, Message: "Installed on lan (192.168.1.41)"},
		{At: baseTime.Add(-4 * 24 * time.Hour), Stack: "immich", Action: history.Install, Trigger: history.ByYou, Result: history.OK, Message: "Installed 3 services on lan + private network"},
		{At: baseTime.Add(-2 * 24 * time.Hour), Stack: "radarr", Action: history.Update, Trigger: history.ByAutomatic, Result: history.OK, Services: []string{"radarr"}, Changes: []history.Change{{Service: "radarr", From: &history.Image{Ref: "ghcr.io/daemonless/radarr:7.0.1"}, To: &history.Image{Ref: "ghcr.io/daemonless/radarr:7.0.2.10890"}}}},
		{At: baseTime.Add(-36 * time.Hour), Stack: "vaultwarden", Action: history.Delete, Trigger: history.ByYou, Result: history.OK, Message: "Deleted stack; app data kept at /containers/vaultwarden"},
		{At: baseTime.Add(-12 * time.Hour), Stack: "gitea", Action: history.Snapshot, Trigger: history.ByAutomatic, Result: history.OK, Message: "Saved daily restore point"},
	}
	for _, e := range histEntries {
		if err := hist.Append(e); err != nil {
			t.Fatal(err)
		}
	}

	gate, err := newAuthGate(root, "127.0.0.1:3567", "none", "")
	if err != nil {
		t.Fatal(err)
	}
	events := newEventHub()
	srv := &server{
		syncing:     map[string]bool{},
		pendingSync: map[string]bool{},
		platformsFn: builtHere,
		manager:     mgr,
		backends:    map[string]engine.Backend{"podman": podBe, "appjail": ajBe},
		defEngine:   "podman",
		cat:         cat,
		fjordRoot:   root,
		hist:        hist,
		stacksDir:   stacksDir,
		listenAddr:  "0.0.0.0:3567",
		seen:        newFirstSeen(root),
		auto:        newAutoState(root),
		rpSched:     newRPScheduleState(root),
		live:        newLiveStatus(),
		events:      events,
		auth:        gate,
		conds:       newConditionsState(),
		health:      newHealthMonitor(),
	}
	srv.jobs = newJobHub(events)
	srv.conds.checkedAt = baseTime
	srv.conds.active = []Condition{}

	srv.fleet.checkedAt = time.Now()
	for _, s := range seeds {
		st := updates.Status{State: "current", Tag: "latest"}
		if s.name == "jellyfin" {
			st.Tag = "pkg-latest"
		}
		if s.name == "radarr" {
			st = updates.Status{
				State:       "available",
				Tag:         "latest",
				FromVersion: "7.0.2.10890",
				ToVersion:   "7.0.3.10918",
				Latest:      "sha256:4a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b",
				Services: []updates.ServiceStatus{{
					Service:     "radarr",
					Image:       "ghcr.io/daemonless/radarr:latest",
					State:       "available",
					Tag:         "latest",
					FromVersion: "7.0.2.10890",
					ToVersion:   "7.0.3.10918",
					Running:     "sha256:1111222233334444555566667777888899990000aaaabbbbccccddddeeeeffff",
					Latest:      "sha256:4a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b",
				}},
			}
		}
		srv.fleet.put(s.name, st)
	}

	mux := http.NewServeMux()
	gate.routes(mux)
	srv.routes(mux)

	sanitize := func(raw []byte) json.RawMessage {
		txt := string(raw)
		txt = strings.ReplaceAll(txt, appDataDir, "/containers")
		txt = strings.ReplaceAll(txt, stacksDir, "/var/db/fjord/stacks")
		txt = strings.ReplaceAll(txt, root, "/var/db/fjord")
		return json.RawMessage(strings.TrimSpace(txt))
	}

	callGet := func(path string) json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://192.168.1.10:3567"+path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
		}
		var check any
		if err := json.Unmarshal(rec.Body.Bytes(), &check); err != nil {
			t.Fatalf("GET %s invalid JSON: %v", path, err)
		}
		return sanitize(rec.Body.Bytes())
	}

	marshalJSON := func(v any) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	bundle := demoFixturesBundle{
		GeneratedAt: baseTime.Format(time.RFC3339),
		Get:         map[string]json.RawMessage{},
		Manifests:   allManifests,
	}

	paths := []string{
		"/api/auth/state",
		"/api/about",
		"/api/setup/state",
		"/api/stacks",
		"/api/updates",
		"/api/history",
		"/api/conditions",
		"/api/jobs",
		"/api/networks",
		"/api/networks?engine=podman",
		"/api/networks?engine=appjail",
		"/api/networks/kinds",
		"/api/networks/parents",
		"/api/volumes",
		"/api/catalogs",
		"/catalog/catalog.json",
		"/api/mount-options",
		"/api/settings/storage",
		"/api/settings/wizard",
		"/api/settings/restart",
		"/api/settings/network",
		"/api/settings/catalog-refresh",
		"/api/settings/timezone",
		"/api/folder-sets",
		"/api/plugins",
		"/api/autoupdate",
		"/api/notices",
		"/api/host-notices",
		"/api/maintenance/leftovers",
	}
	for _, p := range paths {
		bundle.Get[p] = callGet(p)
	}

	var autoDoc map[string]any
	if err := json.Unmarshal(bundle.Get["/api/autoupdate"], &autoDoc); err != nil {
		t.Fatal(err)
	}
	autoDoc["nextDue"] = baseTime.Add(15 * time.Hour).Format(time.RFC3339)
	bundle.Get["/api/autoupdate"] = marshalJSON(autoDoc)

	var updDoc map[string]any
	if err := json.Unmarshal(bundle.Get["/api/updates"], &updDoc); err != nil {
		t.Fatal(err)
	}
	updDoc["checkedAt"] = baseTime.Format(time.RFC3339)
	bundle.Get["/api/updates"] = marshalJSON(updDoc)

	bundle.Get["/api/mount-options"] = marshalJSON(map[string]any{
		"offered": []mountOption{
			{Name: "ro", Label: "Read-only", Help: "The container can read the folder but not change it."},
			{Name: "U", Label: "Owned by the app", Help: "Change the folder's owner to the container's user at start. Changes the files on the host, every one of them."},
		},
	})
	bundle.Get["/api/networks/suggest"] = marshalJSON(map[string]any{
		"subnet":  "192.168.1.0/24",
		"gateway": "192.168.1.1",
		"parent":  "bridge0",
	})
	bundle.Get["/api/networks/setup"] = marshalJSON(map[string]any{
		"setups": []engine.ParentSetup{},
	})

	bundle.Get["/api/auth/state"] = marshalJSON(map[string]any{
		"off":      false,
		"account":  true,
		"signedIn": true,
		"user":     "admin",
	})
	bundle.Get["/api/auth/account"] = marshalJSON(map[string]any{
		"user": "admin",
		"sessions": []map[string]any{{
			"id":       "demo-1",
			"browser":  "Chrome on FreeBSD",
			"addr":     "192.168.1.25",
			"created":  baseTime.Add(-2 * time.Hour).Format(time.RFC3339),
			"lastUsed": baseTime.Format(time.RFC3339),
			"current":  true,
		}},
		"activity": []map[string]any{{
			"time": baseTime.Add(-2 * time.Hour).Format(time.RFC3339),
			"kind": "login",
			"addr": "192.168.1.25",
			"text": "Signed in",
		}},
	})

	var about map[string]any
	if err := json.Unmarshal(bundle.Get["/api/about"], &about); err != nil {
		t.Fatal(err)
	}
	about["version"] = "0.5.0"
	about["hostname"] = "freebsd-nas"
	about["os"] = "freebsd"
	about["arch"] = "amd64"
	about["mode"] = "host"
	about["fjordRoot"] = "/var/db/fjord"
	about["stacksDir"] = "/var/db/fjord/stacks"
	about["timezone"] = "UTC"
	about["hostTimezone"] = "UTC"
	about["directHost"] = "192.168.1.10"
	bundle.Get["/api/about"] = marshalJSON(about)
	bundle.Get["/api/setup/state"] = marshalJSON(setupStatePayload("freebsd", true))

	bundle.Get["/api/engine"] = marshalJSON(map[string]any{
		"default": "podman",
		"jailed":  false,
		"engines": []engineInfo{
			{
				Name:            "podman",
				Description:     "OCI containers on FreeBSD jails via podman and ocijail",
				Default:         true,
				Available:       true,
				Enabled:         true,
				RestartPolicies: []string{"no", "on-failure", "always", "unless-stopped"},
				RestartOnExit:   true,
				KeepsUpToDate:   true,
			},
			{
				Name:            "appjail",
				Description:     "Native FreeBSD jails orchestrated with appjail-director and Makejails",
				Default:         false,
				Available:       true,
				Enabled:         true,
				RestartPolicies: []string{"no", "always", "unless-stopped"},
			},
		},
	})

	bundle.Get["/api/setup"] = marshalJSON(struct {
		doctor.Report
		Muted []string `json:"muted"`
	}{
		Report: doctor.Report{
			OS:         "freebsd",
			Mode:       "host",
			CanInstall: true,
			Checks: []doctor.Result{
				{ID: "zfs", Name: "ZFS app-data pool", Status: doctor.OK, Detail: "zroot/containers mounted at /containers"},
				{ID: "podman", Name: "Podman runtime", Engine: "podman", Status: doctor.OK, Detail: "5.4.2 (ocijail)"},
				{ID: "fdescfs", Name: "fdescfs (/dev/fd)", Engine: "podman", Status: doctor.OK, Detail: "mounted"},
				{ID: "pf", Name: "Packet Filter (pf) anchors", Group: "firewall", Status: doctor.OK, Detail: "cni-rdr and appjail-nat active"},
				{ID: "bridge", Name: "LAN bridge (bridge0)", Group: "networking", Status: doctor.OK, Detail: "igc0 member, 192.168.1.10/24"},
				{ID: "appjail", Name: "AppJail + Director", Engine: "appjail", Status: doctor.OK, Detail: "3.10.0"},
			},
		},
		Muted: []string{},
	})

	bundle.Get["/api/names"] = marshalJSON(map[string]any{
		"provider":  "reverse-proxy",
		"ready":     true,
		"domain":    "home.arpa",
		"trustName": "proxy.home.arpa",
		"trustUrl":  "http://192.168.1.40/trust",
		"hostAddrs": []string{"192.168.1.10"},
		"self":      map[string]any{"id": "demo-freebsd", "name": "freebsd-nas"},
		"names": map[string]any{
			"jellyfin":    map[string]any{"id": "n1", "name": "jellyfin", "url": "https://jellyfin.home.arpa", "access": "lan"},
			"radarr":      map[string]any{"id": "n2", "name": "radarr", "url": "https://radarr.home.arpa", "access": "lan"},
			"sonarr":      map[string]any{"id": "n3", "name": "sonarr", "url": "https://sonarr.home.arpa", "access": "lan"},
			"immich":      map[string]any{"id": "n4", "name": "photos", "url": "https://photos.home.arpa", "access": "lan"},
			"gitea":       map[string]any{"id": "n5", "name": "git", "url": "https://git.home.arpa", "access": "lan"},
			"adguardhome": map[string]any{"id": "n6", "name": "dns", "url": "https://dns.home.arpa", "access": "lan"},
			"pkg-cache":   map[string]any{"id": "n7", "name": "pkg-cache", "url": "https://pkg-cache.home.arpa", "access": "lan"},
		},
		"taken": []string{"proxy", "router"},
	})

	storageStacks := make([]storageStackInfo, 0, len(seeds))
	for _, s := range seeds {
		storageStacks = append(storageStacks, storageStackInfo{
			Name:        s.name,
			DisplayName: s.display,
			Dataset:     "zroot/containers/" + s.name,
			SizeBytes:   67108864,
		})
	}
	bundle.Get["/api/settings/storage/datasets"] = marshalJSON(map[string]any{
		"hasZfs":            true,
		"canCreateDataset":  true,
		"suggestedLocation": "/containers",
		"suggestedDataset":  "zroot/containers",
		"locations": []storageLocationInfo{{
			Path:      "/containers",
			Dataset:   "zroot/containers",
			IsDataset: true,
		}},
		"stacks": storageStacks,
	})

	bundle.Get["/api/settings/restore-points"] = marshalJSON(map[string]any{
		"hasZfs":        true,
		"defaultPolicy": "updates",
		"retentionDays": 30,
		"dailyTime":     "02:00",
		"readyCount":    len(seeds),
		"dailyCount":    2,
		"totalCount":    len(seeds),
		"running":       false,
		"next":          baseTime.Add(14 * time.Hour).Format(time.RFC3339),
		"last": rpRunRecord{
			At:      baseTime.Add(-10 * time.Hour),
			Day:     baseTime.Format("2006-01-02"),
			Trigger: "automatic",
			Saved:   2,
			Done:    []string{"immich", "gitea"},
		},
	})

	rows, _ := podBe.DiskUsage(context.Background())
	bundle.Get["/api/maintenance/df"] = marshalJSON(map[string]any{
		"engine":       "podman",
		"capabilities": podBe.PruneCapabilities(),
		"rows":         rows,
	})

	bundle.Get["/api/system/netavark"] = marshalJSON(map[string]any{
		"backend":   "netavark",
		"podman":    5,
		"tool":      true,
		"canSwitch": false,
		"canBack":   false,
		"networks":  []string{"lan"},
		"running":   false,
	})

	bundle.Get["/api/adopt/names"] = marshalJSON([]string{"prowlarr", "syncthing"})
	bundle.Get["/api/adopt"] = marshalJSON([]adoptCandidate{
		{
			Unmanaged: engine.Unmanaged{
				ID:    "91f4c2a8b01e",
				Name:  "prowlarr",
				Image: "ghcr.io/daemonless/prowlarr:latest",
				State: "running",
			},
			Engine:  "podman",
			Service: "prowlarr",
			Compose: "name: prowlarr\nservices:\n  prowlarr:\n    image: ghcr.io/daemonless/prowlarr:latest\n    restart: unless-stopped\n    ports:\n      - \"9696:9696\"\n    volumes:\n      - /containers/prowlarr/config:/config\nx-fjord:\n  web_port: \"9696\"\n",
			Env:     "WEB_PORT=9696\nTZ=UTC\n",
			Notes:   []string{"Container port 9696/tcp preserved."},
		},
		{
			Unmanaged: engine.Unmanaged{
				ID:    "syncthing",
				Name:  "syncthing",
				Image: "ghcr.io/daemonless/syncthing:latest",
				State: "running",
			},
			Engine:   "appjail",
			Service:  "syncthing",
			Compose:  "name: syncthing\nservices:\n  syncthing:\n    image: ghcr.io/daemonless/syncthing:latest\n    ports:\n      - \"8384:8384\"\n    volumes:\n      - /containers/syncthing/config:/config\nx-fjord:\n  web_port: \"8384\"\n",
			Env:      "DIRECTOR_PROJECT=syncthing\nWEB_PORT=8384\nTZ=UTC\n",
			Director: "services:\n  syncthing:\n    name: syncthing\n    options:\n      - expose: '8384:8384 proto:tcp'\n    volumes:\n      - config: /config\nvolumes:\n  config:\n    device: /containers/syncthing/config\n",
			Makejail: "OPTION container=boot\nOPTION from=ghcr.io/daemonless/syncthing:latest\n",
			Notes:    []string{"Adopted from existing AppJail jail syncthing."},
		},
	})

	for _, s := range seeds {
		bundle.Get["/api/stacks/"+s.name] = callGet("/api/stacks/" + s.name)
		bundle.Get["/api/stacks/"+s.name+"/history"] = callGet("/api/stacks/" + s.name + "/history")

		notCovered := []string{}
		if s.name == "jellyfin" {
			notCovered = []string{"/tank/media/movies", "/tank/media/tv"}
		} else if s.name == "radarr" {
			notCovered = []string{"/tank/media/movies", "/tank/downloads"}
		} else if s.name == "sonarr" {
			notCovered = []string{"/tank/media/tv", "/tank/downloads"}
		} else if s.name == "immich" {
			notCovered = []string{"/tank/photos"}
		}
		snaps := []restorePointView{
			{
				Name:      "zroot/containers/" + s.name + "@fjord-update-1789900000",
				Kind:      "update",
				HostPath:  "/containers/" + s.name + "/.zfs/snapshot/fjord-update-1789900000",
				CreatedAt: baseTime.Add(-48 * time.Hour),
				UsedBytes: 6291456,
			},
		}
		if s.rpPolicy == "daily" {
			snaps = append([]restorePointView{{
				Name:      "zroot/containers/" + s.name + "@fjord-daily-1789980000",
				Kind:      "scheduled",
				HostPath:  "/containers/" + s.name + "/.zfs/snapshot/fjord-daily-1789980000",
				CreatedAt: baseTime.Add(-10 * time.Hour),
				UsedBytes: 2097152,
			}}, snaps...)
		}
		rp := restorePointsResponse{
			Dataset:            "zroot/containers/" + s.name,
			HasZFS:             true,
			CurrentVersion:     s.version,
			Policy:             s.rpPolicy,
			RetentionDays:      30,
			DailyTime:          "02:00",
			RestoredFolders:    []string{"/containers/" + s.name},
			NotRestoredFolders: []string{},
			NotCovered:         notCovered,
			Snapshots:          snaps,
			KeptCopies:         []dataset.KeptCopy{},
		}
		bundle.Get["/api/stacks/"+s.name+"/restore-points"] = marshalJSON(rp)

		tag := "latest"
		if s.name == "jellyfin" {
			tag = "pkg-latest"
		}
		updCheck := map[string]any{
			"state":       "current",
			"tag":         tag,
			"perService":  s.engine != "appjail",
			"pinServices": s.engine != "appjail",
		}
		if s.name == "radarr" {
			updCheck["state"] = "available"
			updCheck["fromVersion"] = "7.0.2.10890"
			updCheck["toVersion"] = "7.0.3.10918"
			updCheck["services"] = []updates.ServiceStatus{{
				Service:     "radarr",
				Image:       "ghcr.io/daemonless/radarr:latest",
				State:       "available",
				Tag:         "latest",
				FromVersion: "7.0.2.10890",
				ToVersion:   "7.0.3.10918",
			}}
			updCheck["rollback"] = map[string]any{
				"radarr": map[string]string{
					"ref": "ghcr.io/daemonless/radarr:latest@sha256:9c4d1f2e8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d",
					"at":  baseTime.Add(-5 * 24 * time.Hour).Format(time.RFC3339),
				},
			}
			bundle.Get["/api/stacks/radarr/changes"] = marshalJSON(struct {
				sbom.Diff
				Class string          `json:"class"`
				Auto  updates.Verdict `json:"auto"`
			}{
				Diff: sbom.Diff{
					VersionFrom: "7.0.2.10890",
					VersionTo:   "7.0.3.10918",
					Packages:    true,
					Source:      "cyclonedx",
					Changed: []sbom.Change{
						{Name: "radarr", From: "7.0.2.10890", To: "7.0.3.10918"},
						{Name: "sqlite3", From: "3.46.1", To: "3.47.2"},
					},
				},
				Class: "minor",
				Auto:  updates.Verdict{Act: false, Reason: "policy is patch updates only"},
			})
		}
		bundle.Get["/api/stacks/"+s.name+"/update-check"] = marshalJSON(updCheck)

		ctrs := make([]string, 0, len(s.status.Containers))
		for _, c := range s.status.Containers {
			ctrs = append(ctrs, c.Name)
		}
		keeps := make([]keptPath, 0, len(notCovered))
		for _, p := range notCovered {
			keeps = append(keeps, keptPath{Path: p, Why: "not this stack's own folder"})
		}
		bundle.Get["/api/stacks/"+s.name+"/delete-preview"] = marshalJSON(map[string]any{
			"containers": ctrs,
			"stackDir":   "/var/db/fjord/stacks/" + s.name,
			"appData": []dataDir{{
				Path:    "/containers/" + s.name,
				Dataset: "zroot/containers/" + s.name,
				Bytes:   67108864,
			}},
			"keeps": keeps,
		})
	}

	appIDs := make([]string, 0, len(allManifests))
	for id := range allManifests {
		appIDs = append(appIDs, id)
	}
	sort.Strings(appIDs)
	for _, id := range appIDs {
		req := httptest.NewRequest(http.MethodGet, "http://192.168.1.10:3567/api/apps/"+id+"/plan", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			bundle.Get["/api/apps/"+id+"/plan"] = sanitize(rec.Body.Bytes())
		}
	}

	preHash, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(preHash)
	bundle.Version = hex.EncodeToString(sum[:6])

	outPath := *demoFixturesOut
	if outPath == "" {
		outPath = os.Getenv("FJORD_WRITE_DEMO_FIXTURES")
	}
	if outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			t.Fatal(err)
		}
		formatted, err := json.MarshalIndent(bundle, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		formatted = append(formatted, '\n')
		if err := os.WriteFile(outPath, formatted, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

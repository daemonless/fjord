// Package registry lists the tags an image ref has published, using the
// standard OCI distribution API + anonymous-token challenge -- so it works
// against any registry (ghcr, Docker Hub, a private one), nothing hardcoded.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

var client = &http.Client{
	Timeout: 20 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("refusing redirect from https to non-https URL")
		}
		return nil
	},
}

// Tags returns the raw tag list for an image repo, e.g.
// "ghcr.io/daemonless/radarr" -> ["latest","6.3.0.10514",...]. Registries
// that paginate (Docker Hub, quay, ghcr past ~1000 tags) send the next page
// in a Link header; every page is followed, so the newest tags aren't
// silently missing from update checks.
func Tags(ctx context.Context, image string) ([]string, error) {
	host, repo := splitImage(image)
	if err := validateRegistryRef(host, repo, ""); err != nil {
		return nil, err
	}
	u := "https://" + host + "/v2/" + repo + "/tags/list"
	var tags []string
	tok := ""
	for page := 0; u != "" && page < 100; page++ {
		body, hdr, nextTok, err := getAuthedWithToken(ctx, u, repo, tok)
		if err != nil {
			return nil, err
		}
		tok = nextTok
		var out struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("decode tags: %w", err)
		}
		tags = append(tags, out.Tags...)
		u = nextLink(u, hdr.Get("Link"))
	}
	return tags, nil
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>\s*;[^,]*rel="?next"?`)

// nextLink resolves the rel="next" target of a Link header against the page
// it came from (registries send it path-relative). "" when there is none.
func nextLink(current, link string) string {
	m := linkNextRe.FindStringSubmatch(link)
	if m == nil {
		return ""
	}
	base, err := url.Parse(current)
	if err != nil {
		return ""
	}
	next, err := base.Parse(m[1])
	if err != nil {
		return ""
	}
	if next.Scheme != base.Scheme || next.Host != base.Host || next.User != nil {
		return ""
	}
	return next.String()
}

// manifestAccept asks for the multi-arch index first, then a plain manifest.
// Requesting the index means Digest returns the *index* digest for multi-arch
// images (what podman actually pulls) rather than one arch's manifest digest.
const manifestAccept = "application/vnd.oci.image.index.v1+json," +
	"application/vnd.docker.distribution.manifest.list.v2+json," +
	"application/vnd.oci.image.manifest.v1+json," +
	"application/vnd.docker.distribution.manifest.v2+json"

// Digest resolves an image ref ("repo:tag", "repo", or "host/repo:tag") to the
// content digest podman would pull -- the index digest for multi-arch images,
// else the single manifest digest. Used to pin a stack to an exact image.
func Digest(ctx context.Context, image string) (string, error) {
	host, repo, ref := manifestRef(image)
	if err := validateRegistryRef(host, repo, ref); err != nil {
		return "", err
	}
	u := "https://" + host + "/v2/" + repo + "/manifests/" + ref
	dg, err := manifestDigest(ctx, u, repo)
	if err != nil {
		return "", err
	}
	if dg == "" {
		return "", fmt.Errorf("registry returned no digest for %s", image)
	}
	return dg, nil
}

// PlatformDigest is the manifest digest THIS host would run from the index at
// indexDigest: the entry for runtime.GOOS/GOARCH, else the first for GOARCH.
// "" with no error when the digest names a plain manifest, not an index.
//
// It exists because an index digest changes when ANY of its platforms is
// rebuilt. An arm64-only rebuild gives the tag a new index while the amd64
// bytes stay the same, and podman records the new index on the image it
// already has -- so comparing index digests alone reports an update that
// pulls nothing new.
//
// A GET, so it counts against Docker Hub's anonymous pull quota; callers ask
// only when the index digest has not already matched.
func PlatformDigest(ctx context.Context, image, indexDigest string) (string, error) {
	host, repo := imageRepo(image)
	if err := validateRegistryRef(host, repo, indexDigest); err != nil {
		return "", err
	}
	u := "https://" + host + "/v2/" + repo + "/manifests/" + indexDigest
	resp, err := doMethod(ctx, http.MethodGet, u, "", manifestAccept)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := token(ctx, challenge, repo)
		if err != nil {
			return "", err
		}
		if resp, err = doMethod(ctx, http.MethodGet, u, tok, manifestAccept); err != nil {
			return "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	var idx struct {
		Manifests []indexEntry `json:"manifests"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&idx); err != nil {
		return "", fmt.Errorf("decode index: %w", err)
	}
	return pickPlatform(idx.Manifests, runtime.GOOS, runtime.GOARCH), nil
}

// ErrNotFound is a manifest or blob the registry does not have -- for an
// attestation, the ordinary answer: most images carry none.
var ErrNotFound = errors.New("not found in registry")

// imageRepo is an image ref's registry host and repository, without tag or
// digest.
func imageRepo(image string) (host, repo string) {
	host, repo = splitImage(image)
	if at := strings.LastIndex(repo, "@"); at >= 0 {
		repo = repo[:at]
	}
	if colon := strings.LastIndex(repo, ":"); colon > strings.LastIndex(repo, "/") {
		repo = repo[:colon]
	}
	return host, repo
}

// Manifest fetches the manifest at ref (a tag or a digest) in image's
// repository, returning its body and media type.
func Manifest(ctx context.Context, image, ref, accept string) ([]byte, string, error) {
	host, repo := imageRepo(image)
	if err := validateRegistryRef(host, repo, ref); err != nil {
		return nil, "", err
	}
	body, hdr, err := fetch(ctx, "https://"+host+"/v2/"+repo+"/manifests/"+ref, repo, accept, 4<<20)
	if err != nil {
		return nil, "", err
	}
	return body, hdr.Get("Content-Type"), nil
}

// Blob fetches a blob by digest, reading at most limit bytes.
func Blob(ctx context.Context, image, digest string, limit int64) ([]byte, error) {
	host, repo := imageRepo(image)
	if err := validateRegistryRef(host, repo, digest); err != nil {
		return nil, err
	}
	body, _, err := fetch(ctx, "https://"+host+"/v2/"+repo+"/blobs/"+digest, repo, "", limit)
	return body, err
}

// fetch is a GET that follows a 401 token challenge. A 404 is ErrNotFound.
func fetch(ctx context.Context, u, repo, accept string, limit int64) ([]byte, http.Header, error) {
	var hdrs []string
	if accept != "" {
		hdrs = []string{accept}
	}
	resp, err := doMethod(ctx, http.MethodGet, u, "", hdrs...)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := token(ctx, challenge, repo)
		if err != nil {
			return nil, nil, err
		}
		if resp, err = doMethod(ctx, http.MethodGet, u, tok, hdrs...); err != nil {
			return nil, nil, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body, resp.Header, err
}

// indexEntry is one platform's manifest in an image index.
type indexEntry struct {
	Digest   string `json:"digest"`
	Platform struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
}

// pickPlatform chooses the host's entry: exact os/arch first, then
// linux/<goarch> on FreeBSD (for Linuxulator images), then arch alone (an
// index that names no OS).
func pickPlatform(ms []indexEntry, goos, goarch string) string {
	for _, m := range ms {
		if m.Platform.OS == goos && m.Platform.Architecture == goarch {
			return m.Digest
		}
	}
	if goos == "freebsd" {
		for _, m := range ms {
			if m.Platform.OS == "linux" && m.Platform.Architecture == goarch {
				return m.Digest
			}
		}
	}
	for _, m := range ms {
		if m.Platform.Architecture == goarch {
			return m.Digest
		}
	}
	return ""
}

// manifestDigest resolves a tag to its Docker-Content-Digest with a HEAD
// request (index Accept header, 401 token challenge followed). HEAD matters:
// Docker Hub counts GET /manifests as a pull against the anonymous quota
// (100 per 6h), and the fleet check runs across every stack every 30 min. A
// registry that answers HEAD without the digest header gets one GET retry.
func manifestDigest(ctx context.Context, u, repo string) (string, error) {
	dg, status, err := manifestHead(ctx, http.MethodHead, u, repo)
	if err == nil && dg == "" && (status == http.StatusOK || status == http.StatusMethodNotAllowed) {
		dg, _, err = manifestHead(ctx, http.MethodGet, u, repo)
	}
	return dg, err
}

func manifestHead(ctx context.Context, method, u, repo string) (digest string, status int, err error) {
	resp, err := doMethod(ctx, method, u, "", manifestAccept)
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := token(ctx, challenge, repo)
		if err != nil {
			return "", 0, err
		}
		if resp, err = doMethod(ctx, method, u, tok, manifestAccept); err != nil {
			return "", 0, err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed && method == http.MethodHead {
		return "", resp.StatusCode, nil // caller retries with GET
	}
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	return resp.Header.Get("Docker-Content-Digest"), resp.StatusCode, nil
}

// Version is one published pin within a train.
type Version struct {
	Version string `json:"version"`
	Tag     string `json:"tag"`
}

// Scheme is an image's tag scheme as its catalog entry declares it: every
// rolling channel tag the image publishes, and which of those are aliases
// following another channel. Passing one replaces guessing which tags are
// channels; nil infers the scheme from the tag list alone, which is all an
// adopted stack running some third-party image can do.
type Scheme struct {
	Channels []string          // every rolling tag, canonical and alias alike
	Aliases  map[string]string // alias tag -> the canonical channel it follows
}

// Key fingerprints a scheme for cache keying. Nil and empty are the same key.
func (s *Scheme) Key() string {
	if s == nil {
		return ""
	}
	ch := append([]string(nil), s.Channels...)
	sort.Strings(ch)
	al := make([]string, 0, len(s.Aliases))
	for a, c := range s.Aliases {
		al = append(al, a+"="+c)
	}
	sort.Strings(al)
	return strings.Join(ch, ",") + "|" + strings.Join(al, ",")
}

// Trains groups an image's published tags into release trains, keyed by the
// train's rolling tag (e.g. "latest", "pkg"), each with its pinned versions
// newest-first. sch is the image's declared scheme, or nil to discover one
// from the tags themselves -- channel tags vs "<version>-<channel>" pins.
func Trains(ctx context.Context, image string, sch *Scheme) (map[string][]Version, error) {
	tags, err := Tags(ctx, image)
	if err != nil {
		return nil, err
	}
	return discoverTrains(filterArchTags(tags), sch), nil
}

// Only amd64 and aarch64 are supported. archWords are the recognized arch tag
// suffixes; hostArchWords are the ones meaning "this host".
var archWords = map[string]bool{
	"amd64": true, "x86_64": true, "x64": true,
	"aarch64": true, "arm64": true,
}

func hostArchWords() map[string]bool {
	if runtime.GOARCH == "arm64" {
		return map[string]bool{"aarch64": true, "arm64": true}
	}
	return map[string]bool{"amd64": true, "x86_64": true, "x64": true}
}

// archPrefixes are the arch words linuxserver puts in front of a tag
// ("amd64-1.9.0", "arm64v8-1.9.0", "arm32v7-1.9.0"), mapped to the host arch
// each means; "" is an arch fjord never runs on.
var archPrefixes = map[string]string{
	"amd64": "amd64", "x86_64": "amd64",
	"arm64v8": "arm64", "arm64": "arm64", "aarch64": "arm64",
	"arm32v7": "", "arm32v6": "", "armhf": "", "i386": "", "ppc64le": "", "s390x": "", "riscv64": "",
}

// archOf splits a tag into its arch word and the tag without it, suffix
// ("1.3-amd64") or prefix ("amd64-1.3"). ok is false for a plain tag.
func archOf(t string) (arch, base string, ok bool) {
	if i := strings.LastIndex(t, "-"); i >= 0 && archWords[t[i+1:]] {
		return t[i+1:], t[:i], true
	}
	if i := strings.Index(t, "-"); i >= 0 {
		if a, known := archPrefixes[t[:i]]; known {
			return a, t[i+1:], true
		}
	}
	return "", t, false
}

// platformOf splits "<tag>-<os>-<arch>" ("latest-linux-amd64") into the OS
// and the plain tag. ok is false for anything else.
func platformOf(t string) (goos, base string, ok bool) {
	arch, rest, ok := archOf(t)
	if !ok || arch == "" || !strings.Contains(t, "-"+arch) {
		return "", "", false
	}
	for _, o := range []string{"linux", "freebsd"} {
		if strings.HasSuffix(rest, "-"+o) {
			return o, strings.TrimSuffix(rest, "-"+o), true
		}
	}
	return "", "", false
}

// filterArchTags strips per-arch noise from a version picker: drop the other
// arch entirely (e.g. "-aarch64" on amd64, not runnable here), and drop a
// host-arch tag ("1.3-amd64", "amd64-1.3") when a plain multi-arch equivalent
// ("1.3") exists, since podman pulls the right arch from the multi-arch tag
// anyway. A host-arch tag with NO plain equivalent is kept so nothing
// installable is lost. Left in, linuxserver's "amd64-1.9.0" made "1.9.0" look
// like a channel other tags pin against, and every train came out empty.
func filterArchTags(tags []string) []string {
	host := hostArchWords()
	plain := map[string]bool{}
	for _, t := range tags {
		if _, _, ok := archOf(t); !ok {
			plain[t] = true
		}
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		// dbuild's per-platform pieces of a multi-platform tag
		// ("latest-linux-amd64", "beta-freebsd-arm64"): another OS is never
		// runnable here, this OS's is redundant once the plain tag exists.
		if goos, base, ok := platformOf(t); ok {
			if goos != runtime.GOOS || plain[base] {
				continue
			}
			out = append(out, t)
			continue
		}
		if arch, base, ok := archOf(t); ok {
			if !host[arch] || plain[base] {
				continue // other arch, or redundant with a multi-arch tag
			}
		}
		out = append(out, t)
	}
	return out
}

func discoverTrains(tags []string, sch *Scheme) map[string][]Version {
	var clean []string
	for _, t := range tags {
		if t == "" || strings.HasPrefix(t, "sha256-") || strings.HasSuffix(t, ".att") || strings.HasSuffix(t, ".sig") {
			continue // cosign attestation/signature noise
		}
		clean = append(clean, t)
	}
	// A channel is a tag other tags pin against ("<version>-<channel>"), or a
	// tag with no version at all ("latest", "pkg"). The first rule matters for
	// images that publish one rolling channel per major -- redis's
	// "8.6-pkg-latest" with pins "8.6.6-8.6-pkg-latest": it starts with a digit
	// but is a channel, not a version, and its pins must not be pooled into
	// "pkg-latest" with every other major's (which made 8.6 offer an
	// "upgrade" to 8.10).
	isChannel := map[string]bool{}
	// A declared channel is a channel, full stop -- including one that starts
	// with a digit ("18") or that nothing ever pins against ("18-pkg", an
	// alias). Only tags the image actually publishes are seeded, so a channel
	// retired from the registry does not conjure an empty train.
	if sch != nil {
		published := map[string]bool{}
		for _, t := range clean {
			published[t] = true
		}
		for _, c := range sch.Channels {
			if published[c] {
				isChannel[c] = true
			}
		}
	}
	for _, t := range clean {
		if isChannel[t] {
			continue
		}
		if t[0] < '0' || t[0] > '9' {
			isChannel[t] = true
			continue
		}
		for _, other := range clean {
			if other != t && strings.HasSuffix(other, "-"+t) {
				isChannel[t] = true
				break
			}
		}
	}
	// Second rule: a tag that extends a channel is itself a channel, not a
	// version of it. postgres publishes a rolling "18" plus "18-pkg" and
	// "18-pkg-latest" -- the same channel built from FreeBSD packages. Nothing
	// is tagged "18.4-18-pkg" (the pins are "18.4-18-pkg-latest"), so the rule
	// above never sees "18-pkg" pinned against and files it as a VERSION of
	// the "pkg" train. That pooled every major's channel into one train and
	// offered a stack on 17-pkg an "upgrade" to 18-pkg: a major PostgreSQL
	// jump that will not start on an existing data directory.
	// Iterated so "18" promotes "18-pkg", which promotes nothing further; the
	// bound just stops a pathological tag set from spinning.
	//
	// This runs even with a declared scheme, and deliberately. A scheme
	// predating the aliases (a catalog fetched before they were published)
	// names "18" but not "18-pkg", and skipping the rule there would file
	// "18-pkg" as a *version* of the "pkg" train -- offering a stack on
	// 14-pkg an "upgrade" to 18-pkg, the exact major jump this all exists to
	// prevent. With a complete scheme the rule is a no-op: the aliases are
	// already seeded. Its cost is over-promoting a pre-release ("2.1-rc1"),
	// which only ever yields an empty train, and so no upgrade at all.
	for i := 0; i < 4; i++ {
		grew := false
		for _, t := range clean {
			if isChannel[t] {
				continue
			}
			for c := range isChannel {
				if strings.HasPrefix(t, c+"-") {
					isChannel[t] = true
					grew = true
					break
				}
			}
		}
		if !grew {
			break
		}
	}

	var channels, pins []string
	for _, t := range clean {
		if isChannel[t] {
			channels = append(channels, t)
		} else {
			pins = append(pins, t)
		}
	}
	// Longest channel first so "pkg-latest" beats "pkg" when suffix-matching.
	sort.Slice(channels, func(i, j int) bool { return len(channels[i]) > len(channels[j]) })

	out := map[string][]Version{}
	for _, ch := range channels {
		out[ch] = []Version{}
	}
	suffixUsed := map[string]bool{}
	var bare []Version
	for _, p := range pins {
		// Classify by the tag minus any arch suffix: a host-arch pin kept by
		// filterArchTags ("1.2-nightly-amd64", seen while CI has pushed the
		// per-arch tags but not yet the multi-arch one) belongs to its
		// channel, not to the default train as a "bare" version.
		base := p
		if i := strings.LastIndex(p, "-"); i >= 0 && archWords[p[i+1:]] {
			base = p[:i]
		}
		matched := false
		for _, ch := range channels {
			if strings.HasSuffix(base, "-"+ch) {
				out[ch] = append(out[ch], Version{Version: strings.TrimSuffix(base, "-"+ch), Tag: p})
				suffixUsed[ch] = true
				matched = true
				break
			}
		}
		if !matched {
			bare = append(bare, Version{Version: base, Tag: p})
		}
	}
	// Bare "<version>" pins belong to the default train: a channel that never
	// appears as a version suffix (typically "latest").
	if len(bare) > 0 {
		// "latest" when it exists: a bare "<version>" pin is a version of the
		// default channel, and picking whichever unused channel happens to
		// sort last put them in "18-pkg" once the per-major channels were
		// classified correctly.
		def := ""
		for _, ch := range channels {
			if ch == "latest" {
				def = ch
				break
			}
		}
		if def == "" {
			// Else the shortest channel nothing pins against: "pkg" before
			// "18-pkg-latest", since a bare pin is least specific.
			for i := len(channels) - 1; i >= 0; i-- {
				if !suffixUsed[channels[i]] {
					def = channels[i]
					break
				}
			}
		}
		if def == "" && len(channels) > 0 {
			def = channels[0]
		}
		if def != "" {
			out[def] = append(out[def], bare...)
		}
	}
	for k, vs := range out {
		sort.Slice(vs, func(i, j int) bool { return naturalLess(vs[j].Version, vs[i].Version) })
		out[k] = vs
	}
	// An alias is a second name for a channel, so nothing pins against it:
	// "18-pkg" is the same rolling tag as "18", and every pin is "<ver>-18".
	// Left alone it is an empty train, and a stack installed from :18-pkg is
	// offered no versions and so never an update. Give it the versions of the
	// channel it follows -- but only if it has none of its own, since an alias
	// carrying pins from a retired scheme ("17.7-pkg" under today's "pkg",
	// which now follows 18) would otherwise be offered a major-version jump.
	if sch != nil {
		for alias, canon := range sch.Aliases {
			if vs, ok := out[alias]; ok && len(vs) == 0 && len(out[canon]) > 0 {
				out[alias] = append([]Version(nil), out[canon]...) // own slice: trains are sorted in place
			}
		}
	}
	return out
}

// naturalLess compares strings with embedded numbers numerically ("6.9" < "6.10").
func naturalLess(a, b string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			an, ni := grabNum(a, i)
			bn, nj := grabNum(b, j)
			if an != bn {
				return an < bn
			}
			i, j = ni, nj
			continue
		}
		if a[i] != b[j] {
			return a[i] < b[j]
		}
		i++
		j++
	}
	return len(a)-i < len(b)-j
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func grabNum(s string, i int) (int, int) {
	n := 0
	for i < len(s) && isDigit(s[i]) {
		n = n*10 + int(s[i]-'0')
		i++
	}
	return n, i
}

// getAuthed does the GET, and if the registry answers 401 with a Bearer
// challenge, fetches an anonymous token from the advertised realm and retries.
// Returns the response headers too (pagination lives in Link).
func getAuthed(ctx context.Context, u, repo string) ([]byte, http.Header, error) {
	body, hdr, _, err := getAuthedWithToken(ctx, u, repo, "")
	return body, hdr, err
}

func getAuthedWithToken(ctx context.Context, u, repo, bearer string) ([]byte, http.Header, string, error) {
	resp, err := do(ctx, u, bearer)
	if err != nil {
		return nil, nil, bearer, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err := token(ctx, challenge, repo)
		if err != nil {
			return nil, nil, "", err
		}
		bearer = tok
		if resp, err = do(ctx, u, bearer); err != nil {
			return nil, nil, "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, bearer, fmt.Errorf("registry %s: %s", u, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return body, resp.Header, bearer, err
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

func token(ctx context.Context, challenge, repo string) (string, error) {
	m := map[string]string{}
	for _, kv := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		m[kv[1]] = kv[2]
	}
	realm := m["realm"]
	if realm == "" {
		return "", fmt.Errorf("registry gave no token realm")
	}
	realmURL, err := url.Parse(realm)
	if err != nil || realmURL.Scheme != "https" || realmURL.Host == "" || realmURL.User != nil {
		return "", fmt.Errorf("registry gave invalid token realm")
	}
	scope := m["scope"]
	if scope == "" {
		scope = "repository:" + repo + ":pull"
	}
	q := realmURL.Query()
	q.Set("scope", scope)
	if s := m["service"]; s != "" {
		q.Set("service", s)
	}
	realmURL.RawQuery = q.Encode()
	resp, err := do(ctx, realmURL.String(), "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token: %s", resp.Status)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	json.Unmarshal(body, &t)
	if t.Token != "" {
		return t.Token, nil
	}
	return t.AccessToken, nil
}

func do(ctx context.Context, u, bearer string, accept ...string) (*http.Response, error) {
	return doMethod(ctx, http.MethodGet, u, bearer, accept...)
}

func doMethod(ctx context.Context, method, u, bearer string, accept ...string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if len(accept) > 0 && accept[0] != "" {
		req.Header.Set("Accept", accept[0])
	}
	return client.Do(req)
}

// splitImage splits "host/path/repo" into host + repo. A first segment with a
// "." or ":" (or "localhost") is the registry; otherwise it's a Docker Hub
// short name.
func splitImage(image string) (host, repo string) {
	s := strings.TrimSpace(image)
	i := strings.IndexByte(s, '/')
	if i < 0 || (!strings.ContainsAny(s[:i], ".:") && s[:i] != "localhost") {
		// Bare "alpine" / "user/app": Docker Hub's API host, not the website.
		if i < 0 {
			s = "library/" + s
		}
		return "registry-1.docker.io", s
	}
	host = s[:i]
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	return host, s[i+1:]
}

// Repo returns an image ref's registry/repo, dropping any tag and @digest.
func Repo(image string) string {
	ref := image
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		ref = ref[:colon]
	}
	return ref
}

// manifestRef splits an image into registry host, repository and the
// reference to ask the registry for: a pinned "@sha256:..." digest when there
// is one (its tag beside it is dropped), else the tag, else "latest". Split
// at the last colon first, "repo:tag@sha256:abc" asked for
// /v2/repo:tag@sha256/manifests/abc (review 4.7.1).
func manifestRef(image string) (host, repo, ref string) {
	host, repo = splitImage(image)
	if at := strings.Index(repo, "@"); at >= 0 {
		repo, ref = repo[:at], repo[at+1:]
		if slash, colon := strings.LastIndex(repo, "/"), strings.LastIndex(repo, ":"); colon > slash {
			repo = repo[:colon]
		}
		return host, repo, ref
	}
	ref = "latest"
	if slash, colon := strings.LastIndex(repo, "/"), strings.LastIndex(repo, ":"); colon > slash {
		repo, ref = repo[:colon], repo[colon+1:]
	}
	return host, repo, ref
}

// validateRegistryRef rejects URL-smuggling characters (userinfo, query,
// fragment, path traversal, or whitespace) before interpolating image parts
// into an OCI registry URL.
func validateRegistryRef(host, repo, ref string) error {
	if host == "" || strings.ContainsAny(host, "/?#@\\ \t\r\n") {
		return fmt.Errorf("invalid registry host %q", host)
	}
	if repo == "" || strings.ContainsAny(repo, "?#@\\ \t\r\n") {
		return fmt.Errorf("invalid image repository %q", repo)
	}
	for _, seg := range strings.Split(repo, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid image repository %q", repo)
		}
	}
	if ref != "" && (strings.ContainsAny(ref, "/?#@\\ \t\r\n") || ref == "." || ref == "..") {
		return fmt.Errorf("invalid image reference %q", ref)
	}
	return nil
}

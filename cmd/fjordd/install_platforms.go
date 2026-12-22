package main

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/registry"
	"github.com/daemonless/fjord/pkg/stack"
)

// noBuildForInstall is the refusal when one of a new stack's images has no
// build for this host, asked of the registry before anything is written: the
// wizard checks only the main image, and only in the browser. An image
// pinned to a digest, one whose reference is still a variable, or one the
// registry cannot answer for goes through; the engine checks the pulled
// image again before it starts.
func (s *server) noBuildForInstall(ctx context.Context, st *stack.Stack) string {
	_, _, why := s.prepareInstallPlatforms(ctx, st, s.defaultEngine(), catalog.Entry{})
	return why
}

// prepareInstallPlatforms checks every service image against eng's allowed
// platforms and injects `platform: linux/<arch>` into st.Compose for services
// that run via Linuxulator on a non-Linux host.
func (s *server) prepareInstallPlatforms(ctx context.Context, st *stack.Stack, eng string, entry catalog.Entry) (composeYAML string, linuxCompat bool, refusal string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	composeYAML = st.Compose
	allowed := s.allowedPlatforms(eng)
	entryLinux := s.isEntryLinuxOnly(entry)
	linuxPlat := "linux/" + s.effectiveArch()
	needPlatform := map[string]string{}
	asked := map[string][]string{}
	askedErr := map[string]error{}

	for _, svc := range composepkg.ParseServices(st.Compose, st.EnvMap()) {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(svc.Platform)), "linux/") && s.effectiveOS() != "linux" {
			if !s.linuxContainersEnabled() || !s.engineSupportsLinuxCompat(eng) {
				return "", false, fmt.Sprintf("%s: requires Linux compatibility on %s", svc.Name, cmp.Or(eng, s.defaultEngine()))
			}
			linuxCompat = true
		}
		img := svc.Image
		if img == "" || svc.Built {
			continue
		}
		if strings.Contains(img, "@") || strings.Contains(img, "${") {
			if entryLinux && s.effectiveOS() != "linux" {
				if !s.linuxContainersEnabled() || !s.engineSupportsLinuxCompat(eng) {
					return "", false, fmt.Sprintf("%s: requires Linux compatibility on %s", svc.Name, cmp.Or(eng, s.defaultEngine()))
				}
				linuxCompat = true
				if svc.Platform == "" {
					needPlatform[svc.Name] = linuxPlat
				}
			}
			continue
		}
		ps, ok := asked[img]
		err := askedErr[img]
		if !ok && err == nil {
			ps, err = s.platformsOf(ctx, registry.Repo(img), installTag(img))
			asked[img] = ps
			askedErr[img] = err
		}
		if err != nil {
			if entryLinux && s.effectiveOS() != "linux" {
				if !s.linuxContainersEnabled() || !s.engineSupportsLinuxCompat(eng) {
					return "", false, fmt.Sprintf("%s: requires Linux compatibility on %s", svc.Name, cmp.Or(eng, s.defaultEngine()))
				}
				linuxCompat = true
				if svc.Platform == "" {
					needPlatform[svc.Name] = linuxPlat
				}
			}
			continue
		}
		if !registry.RunsOn(ps, allowed) {
			if s.linuxContainersEnabled() && !s.engineSupportsLinuxCompat(eng) && registry.RunsOn(ps, []string{linuxPlat}) {
				return "", false, fmt.Sprintf("%s: %s:%s requires Linux compatibility -- %s only runs native %s images",
					svc.Name, registry.Repo(img), installTag(img), cmp.Or(eng, s.defaultEngine()), s.hostPlatform())
			}
			return "", false, fmt.Sprintf("%s: %s:%s has no build for this host (%s) -- it is built for %s",
				svc.Name, registry.Repo(img), installTag(img), s.hostPlatform(), strings.Join(ps, ", "))
		}
		if s.isLinuxCompatPlatforms(ps, allowed) {
			linuxCompat = true
			if svc.Platform == "" {
				needPlatform[svc.Name] = linuxPlat
			}
		}
	}
	if len(needPlatform) > 0 {
		if updated, err := composepkg.SetServicePlatforms(composeYAML, needPlatform); err == nil {
			composeYAML = updated
		}
	}
	return composeYAML, linuxCompat, ""
}

// installTag is an image reference's tag, "latest" when it names none.
func installTag(image string) string {
	slash := strings.LastIndex(image, "/")
	if colon := strings.LastIndex(image, ":"); colon > slash {
		return image[colon+1:]
	}
	return "latest"
}

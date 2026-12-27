package registry

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

var (
	tagsFn  = Tags // swapped in tests
	tagsMu  sync.Mutex
	tagsMap = map[string]*tagsEntry{}
)

type tagsEntry struct {
	done chan struct{}
	at   time.Time
	tags []string
	err  error
}

const maxCachedTagRepos = 256

// CachedTags is Tags memoized per image for TrainsTTL, single-flight.
// Errors are not cached so a transient registry hiccup is retried next call.
func CachedTags(ctx context.Context, image string) ([]string, error) {
	host, repo := splitImage(image)
	if err := validateRegistryRef(host, repo, ""); err != nil {
		return nil, err
	}
	now := nowFn()
	tagsMu.Lock()
	e, ok := tagsMap[image]
	if ok {
		select {
		case <-e.done:
			if e.err == nil && now.Sub(e.at) < TrainsTTL {
				tagsMu.Unlock()
				return e.tags, nil
			}
			delete(tagsMap, image)
			ok = false
		default:
		}
	}
	if !ok {
		if len(tagsMap) >= maxCachedTagRepos {
			for k, v := range tagsMap {
				select {
				case <-v.done:
					if v.err != nil || now.Sub(v.at) >= TrainsTTL {
						delete(tagsMap, k)
					}
				default:
				}
			}
			if len(tagsMap) >= maxCachedTagRepos {
				for k, v := range tagsMap {
					select {
					case <-v.done:
						delete(tagsMap, k)
					default:
					}
					if len(tagsMap) < maxCachedTagRepos {
						break
					}
				}
			}
		}
		e = &tagsEntry{done: make(chan struct{})}
		tagsMap[image] = e
		tagsMu.Unlock()

		// Run the shared single-flight fetch on a detached bounded context so one
		// caller disconnecting early does not fail concurrent waiters.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		tags, err := tagsFn(fctx, image)
		cancel()

		tagsMu.Lock()
		e.tags, e.err = tags, err
		e.at = nowFn()
		if err != nil && tagsMap[image] == e {
			delete(tagsMap, image)
		}
		close(e.done)
		tagsMu.Unlock()

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return e.tags, e.err
	}
	tagsMu.Unlock()
	select {
	case <-e.done:
		return e.tags, e.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var (
	baseDateRe  = regexp.MustCompile(`(?:^|[-._])(19|20)\d{6}(?:$|[-._])`)
	baseArchRe  = regexp.MustCompile(`(?i)-(amd64|arm64|aarch64|ppc64le|s390x|x86_64|armhf|armv7|i386|386|riscv64)$`)
	baseNoiseRe = regexp.MustCompile(`(?i)(^sha256-|\.(sig|att|sbom)$|beta|alpha|rc\d|prerelease|snap|snapshot|nightly|kitten|backports|experimental|modular|branched|heisenbug|-RELEASE-|^\d+\.\d+p\d+$|^\d+\.\d+-[A-Za-z0-9]+-\d+\.\d+)`)
	baseNumRe   = regexp.MustCompile(`^(\d+)(?:\.(\d+))?(?:-(latest|quarterly|slim|minimal|pkg-latest|pkg))?$`)

	baseNamedOrder = map[string]int{
		"latest":      0,
		"stable-slim": 1,
		"stable":      2,
		"base":        3,
		"base-devel":  4,
		"minimal":     5,
		"pkg":         6,
		"pkg-latest":  7,
		"rolling":     8,
		"edge":        9,
		"rawhide":     10,
		"devel":       11,
	}

	baseSuffixOrder = map[string]int{
		"":           0,
		"slim":       1,
		"minimal":    1,
		"latest":     2,
		"quarterly":  3,
		"pkg":        4,
		"pkg-latest": 5,
	}
)

type majorTag struct {
	maj int
	suf string
	tag string
}

type minorTag struct {
	maj    int
	min    int
	minStr string
	suf    string
	tag    string
}

func isUbuntuSeries(minors []minorTag) bool {
	if len(minors) < 2 {
		return false
	}
	matched := 0
	hasLTS := false
	for _, m := range minors {
		if m.maj >= 10 && m.maj <= 99 && (m.minStr == "04" || m.minStr == "10") {
			matched++
			if m.maj%2 == 0 && m.minStr == "04" {
				hasLTS = true
			}
		}
	}
	return hasLTS && matched*5 >= len(minors)*4
}

func isUbuntuLTS(m minorTag) bool {
	return m.maj >= 10 && m.maj <= 99 && m.maj%2 == 0 && m.minStr == "04"
}

// FilterBaseTags selects a clean, short, newest-first list of OS base image
// tags from a raw registry tag list. It drops date-stamped snapshots
// (YYYYMMDD), arch-specific tags, cosign artifacts, pre-releases, and ancient
// releases while preserving major channels, recent minor releases, and
// well-known rolling tags. If preferred is present in tags, it is placed first.
func FilterBaseTags(tags []string, preferred string) []string {
	var majors []majorTag
	var minors []minorTag
	var named []string
	seen := map[string]bool{}

	for _, t := range tags {
		if t == "" || seen[t] {
			continue
		}
		if baseDateRe.MatchString(t) || baseArchRe.MatchString(t) || baseNoiseRe.MatchString(t) {
			continue
		}
		if m := baseNumRe.FindStringSubmatch(t); m != nil {
			maj, err := strconv.Atoi(m[1])
			if err != nil || maj > 2000 {
				continue
			}
			suf := m[3]
			if m[2] == "" {
				majors = append(majors, majorTag{maj: maj, suf: suf, tag: t})
			} else {
				minv, err := strconv.Atoi(m[2])
				if err != nil {
					continue
				}
				minors = append(minors, minorTag{maj: maj, min: minv, minStr: m[2], suf: suf, tag: t})
			}
			seen[t] = true
			continue
		}
		if _, ok := baseNamedOrder[t]; ok || (preferred != "" && t == preferred) {
			named = append(named, t)
			seen[t] = true
		}
	}

	sort.Slice(majors, func(i, j int) bool {
		if majors[i].maj != majors[j].maj {
			return majors[i].maj > majors[j].maj
		}
		oi, oj := baseSuffixOrder[majors[i].suf], baseSuffixOrder[majors[j].suf]
		if oi != oj {
			return oi < oj
		}
		return majors[i].suf < majors[j].suf
	})

	topMajNums := map[int]bool{}
	var outMaj []string
	for _, m := range majors {
		if !topMajNums[m.maj] {
			if len(topMajNums) >= 4 {
				continue
			}
			topMajNums[m.maj] = true
		}
		outMaj = append(outMaj, m.tag)
	}

	var outMin []string
	// Include minor releases when the repo has 0, 1, or 2 major channels (e.g.
	// Alpine 3 + 3.25..3.22, Daemonless 15/14 + 15.2/15.1, Ubuntu 26.04..22.04,
	// FreeBSD 15.2..14.4). Multi-major distros (Debian, Rocky, Alma, Fedora)
	// already expose clean major channels without crowding out latest.
	if len(topMajNums) <= 2 {
		ubuntuSeries := len(outMaj) == 0 && isUbuntuSeries(minors)
		sort.Slice(minors, func(i, j int) bool {
			if ubuntuSeries {
				li, lj := isUbuntuLTS(minors[i]), isUbuntuLTS(minors[j])
				if li != lj {
					return li
				}
			}
			if minors[i].maj != minors[j].maj {
				return minors[i].maj > minors[j].maj
			}
			if minors[i].min != minors[j].min {
				return minors[i].min > minors[j].min
			}
			oi, oj := baseSuffixOrder[minors[i].suf], baseSuffixOrder[minors[j].suf]
			if oi != oj {
				return oi < oj
			}
			return minors[i].suf < minors[j].suf
		})
		topMinPairs := map[[2]int]bool{}
		for _, m := range minors {
			if len(outMaj) > 0 && m.suf != "" && m.suf != "pkg" && m.suf != "pkg-latest" {
				continue
			}
			pair := [2]int{m.maj, m.min}
			if !topMinPairs[pair] {
				if len(topMinPairs) >= 5 {
					continue
				}
				topMinPairs[pair] = true
			}
			outMin = append(outMin, m.tag)
		}
	}

	sort.Slice(named, func(i, j int) bool {
		oi, okI := baseNamedOrder[named[i]]
		if !okI {
			oi = 99
		}
		oj, okJ := baseNamedOrder[named[j]]
		if !okJ {
			oj = 99
		}
		if oi != oj {
			return oi < oj
		}
		return named[i] < named[j]
	})

	var res []string
	added := map[string]bool{}
	add := func(t string) {
		if t == "" || added[t] {
			return
		}
		added[t] = true
		res = append(res, t)
	}
	if preferred != "" && seen[preferred] {
		add(preferred)
	}
	for _, t := range outMaj {
		add(t)
	}
	for _, t := range outMin {
		add(t)
	}
	for _, t := range named {
		add(t)
	}
	if len(res) > 10 {
		res = res[:10]
	}
	if len(res) == 0 {
		if preferred != "" {
			return []string{preferred}
		}
		return []string{"latest"}
	}
	return res
}

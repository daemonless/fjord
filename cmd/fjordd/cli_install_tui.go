package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/engine"
	"github.com/daemonless/fjord/pkg/manifest"
	"github.com/daemonless/fjord/pkg/stack"
)

var errInstallCancelled = errors.New("cancelled")

type installTUIIO struct {
	in         io.Reader
	out        io.Writer
	sizeFn     func() (cols, rows int)
	noColor    bool
	dumbTerm   bool
	skipEnrich bool
}

type tuiKeyKind int

const (
	keyRune tuiKeyKind = iota
	keyEnter
	keyEsc
	keyCtrlC
	keyBackspace
	keyClearLine
	keyTab
	keyUp
	keyDown
	keyLeft
	keyRight
)

type tuiKey struct {
	kind tuiKeyKind
	ch   rune
}

type tuiKeyReader struct {
	r       io.Reader
	pending []byte
}

func newTUIKeyReader(r io.Reader) *tuiKeyReader {
	return &tuiKeyReader{r: r}
}

func (kr *tuiKeyReader) nextKey() (tuiKey, error) {
	for {
		if len(kr.pending) == 0 {
			var buf [64]byte
			n, err := kr.r.Read(buf[:])
			if n > 0 {
				kr.pending = append(kr.pending, buf[:n]...)
			}
			if len(kr.pending) == 0 {
				if err != nil {
					return tuiKey{}, err
				}
				continue
			}
		}

		b := kr.pending[0]
		switch b {
		case 0x03, 0x04:
			kr.pending = kr.pending[1:]
			return tuiKey{kind: keyCtrlC}, nil
		case '\r', '\n':
			kr.pending = kr.pending[1:]
			return tuiKey{kind: keyEnter}, nil
		case '\t':
			kr.pending = kr.pending[1:]
			return tuiKey{kind: keyTab}, nil
		case 0x7f, 0x08:
			kr.pending = kr.pending[1:]
			return tuiKey{kind: keyBackspace}, nil
		case 0x15:
			kr.pending = kr.pending[1:]
			return tuiKey{kind: keyClearLine}, nil
		case 0x1b:
			if len(kr.pending) == 1 {
				kr.pending = nil
				return tuiKey{kind: keyEsc}, nil
			}
			next := kr.pending[1]
			if next != '[' && next != 'O' {
				kr.pending = kr.pending[1:]
				return tuiKey{kind: keyEsc}, nil
			}
			if len(kr.pending) < 3 {
				kr.pending = kr.pending[2:]
				return tuiKey{kind: keyEsc}, nil
			}
			code := kr.pending[2]
			if next == '[' && code >= '0' && code <= '9' {
				end := 3
				for end < len(kr.pending) && (kr.pending[end] < 0x40 || kr.pending[end] > 0x7e) {
					end++
				}
				if end < len(kr.pending) {
					seq := string(kr.pending[2 : end+1])
					kr.pending = kr.pending[end+1:]
					if seq == "3~" {
						return tuiKey{kind: keyBackspace}, nil
					}
					continue
				}
				kr.pending = nil
				return tuiKey{kind: keyEsc}, nil
			}
			kr.pending = kr.pending[3:]
			switch code {
			case 'A':
				return tuiKey{kind: keyUp}, nil
			case 'B':
				return tuiKey{kind: keyDown}, nil
			case 'C':
				return tuiKey{kind: keyRight}, nil
			case 'D':
				return tuiKey{kind: keyLeft}, nil
			default:
				continue
			}
		default:
			r, sz := utf8.DecodeRune(kr.pending)
			if r == utf8.RuneError && sz == 1 && !utf8.FullRune(kr.pending) {
				var more [4]byte
				n, err := kr.r.Read(more[:])
				if n > 0 {
					kr.pending = append(kr.pending, more[:n]...)
					r, sz = utf8.DecodeRune(kr.pending)
				} else if err != nil {
					kr.pending = kr.pending[1:]
					continue
				}
			}
			kr.pending = kr.pending[sz:]
			if r >= 32 && r != 0x7f {
				return tuiKey{kind: keyRune, ch: r}, nil
			}
		}
	}
}

type tuiCatalogSource struct {
	catalogID   string
	catalogName string
	title       string
	class       string
	version     string
	variants    []catalog.Variant
}

type tuiVersionPin struct {
	Version string `json:"version"`
	Tag     string `json:"tag"`
}

type inlineEditState struct {
	prompt   string
	buf      []rune
	secret   bool
	hint     string
	complete func(cur string) (completed string, hint string)
	commit   func(val string)
}

type tuiDropdownOption struct {
	value string
	label string
}

type tuiDropdownState struct {
	options  []tuiDropdownOption
	cursor   int
	current  string
	onSelect func(ctx context.Context, value string)
}

type tuiRowKind string

const (
	rowName         tuiRowKind = "name"
	rowKeptData     tuiRowKind = "kept_data"
	rowOpenAt       tuiRowKind = "open_at"
	rowChoice       tuiRowKind = "choice"
	rowAsk          tuiRowKind = "ask"
	rowVar          tuiRowKind = "var"
	rowSummary      tuiRowKind = "summary"
	rowFoldOptions  tuiRowKind = "fold_options"
	rowRepo         tuiRowKind = "repo"
	rowTrain        tuiRowKind = "train"
	rowPin          tuiRowKind = "pin"
	rowAppData      tuiRowKind = "app_data"
	rowPath         tuiRowKind = "path"
	rowInfo         tuiRowKind = "info"
	rowSvcNet       tuiRowKind = "svc_net"
	rowStackNet     tuiRowKind = "stack_net"
	rowRestart      tuiRowKind = "restart"
	rowAutoUpdate   tuiRowKind = "auto_update"
	rowFoldAdvanced tuiRowKind = "fold_advanced"
	rowEngine       tuiRowKind = "engine"
	rowCustomTag    tuiRowKind = "custom_tag"
	rowStartAfter   tuiRowKind = "start_after"
	rowCaps         tuiRowKind = "caps"
	rowSubmit       tuiRowKind = "submit"
)

type tuiRow struct {
	kind       tuiRowKind
	key        string
	subKey     string
	label      string
	value      string
	note       string
	warnNote   bool
	selectable bool
	blocked    bool
}

type installTUI struct {
	client     *cliClient
	noColor    bool
	dumbTerm   bool
	skipEnrich bool

	appID   string
	title   string
	sources []tuiCatalogSource
	srcIdx  int

	engines          []engineInfo
	networks         []engine.Network
	appDataLocations []string
	folderSets       []FolderSet
	leftoverFolders  []leftoverDir
	stackIDs         []string
	names            namesView
	hostMode         bool

	manifest      *manifest.Manifest
	manifestRaw   string
	defaultedFrom map[string]string
	portNotes     map[string]string

	name         string
	engine       string
	catalogID    string
	appData      string
	train        string
	versionPin   string
	customTag    string
	wantName     bool
	givenName    string
	picks        map[string]string
	values       map[string]string
	paths        map[string][]string
	interfaces   map[string][]planIface
	stackNet     string
	stackIP      string
	stackIP6     string
	stackMAC     string
	restart      composepkg.Restart
	keepUpToDate bool
	freshData    bool
	noStart      bool
	gpuPlan      *gpuPlan
	gpu          *bool
	allowCaps    bool
	lastCapKey   string

	seededSlug   string
	seededBase   string
	suggestedURL map[string]string
	proxiedFor   *bool

	touchedName       bool
	touchedEngine     bool
	touchedCatalog    bool
	touchedAppData    bool
	touchedTag        bool
	touchedGivenName  bool
	wantNameSet       bool
	touchedNet        bool
	touchedRestart    bool
	touchedAutoUpdate bool
	touchedFreshData  bool
	touchedNoStart    bool
	touchedGPU        bool
	touchedVars       map[string]bool
	touchedChoices    map[string]bool

	trains          map[string][]tuiVersionPin
	versionsLoaded  bool
	rollingVersion  string
	downloadLabel   string
	capabilities    []string
	missingRequires []missingRequire

	showOptions  bool
	showAdvanced bool
	cursor       int
	scrollOffset int
	statusNote   string
	edit         *inlineEditState
	dropdown     *tuiDropdownState
}

var (
	sizeVarRe = regexp.MustCompile(`^([1-9][0-9]*)([kmgtKMGT][bB]?)$`)
	intVarRe  = regexp.MustCompile(`^-?\d+$`)
	verNumsRe = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)`)
	dateVerRe = regexp.MustCompile(`^v?\d{4}[-.]\d{2}[-.]\d{2}`)
)

func (c *cliClient) runInstallTUI(ctx context.Context, seed cliTUISeed) (installRequest, error) {
	ioCfg := c.tuiIO
	if ioCfg == nil {
		noColor := os.Getenv("NO_COLOR") != ""
		dumb := strings.EqualFold(os.Getenv("TERM"), "dumb")
		if dumb {
			noColor = true
		}
		inFile, _ := c.stdin.(*os.File)
		outFile, _ := c.stdout.(*os.File)
		ioCfg = &installTUIIO{
			in:       c.stdin,
			out:      c.stdout,
			noColor:  noColor,
			dumbTerm: dumb,
			sizeFn: func() (int, int) {
				if outFile != nil {
					if cols, rows, err := term.GetSize(int(outFile.Fd())); err == nil && cols > 0 && rows > 0 {
						return cols, rows
					}
				}
				if inFile != nil {
					if cols, rows, err := term.GetSize(int(inFile.Fd())); err == nil && cols > 0 && rows > 0 {
						return cols, rows
					}
				}
				return 80, 24
			},
		}
		if inFile != nil && term.IsTerminal(int(inFile.Fd())) {
			fd := int(inFile.Fd())
			oldState, err := term.MakeRaw(fd)
			if err != nil {
				return installRequest{}, err
			}
			defer func() { _ = term.Restore(fd, oldState) }()
		}
	}

	tui, err := newInstallTUI(ctx, c, seed, ioCfg)
	if err != nil {
		return installRequest{}, err
	}

	if !ioCfg.dumbTerm {
		_, _ = io.WriteString(ioCfg.out, "\x1b[?1049h\x1b[?25l")
		defer func() {
			_, _ = io.WriteString(ioCfg.out, "\x1b[?25h\x1b[?1049l")
		}()
	}

	kr := newTUIKeyReader(ioCfg.in)
	for {
		cols, rows := 80, 24
		if ioCfg.sizeFn != nil {
			if cCols, cRows := ioCfg.sizeFn(); cCols > 0 && cRows > 0 {
				cols, rows = cCols, cRows
			}
		}
		frame := tui.render(cols, rows)
		_, _ = io.WriteString(ioCfg.out, frame)

		k, err := kr.nextKey()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return installRequest{}, errInstallCancelled
			}
			return installRequest{}, err
		}
		done, finalReq, stepErr := tui.handleKey(ctx, k)
		if stepErr != nil {
			return installRequest{}, stepErr
		}
		if done {
			return finalReq, nil
		}
	}
}

func newInstallTUI(ctx context.Context, c *cliClient, seed cliTUISeed, ioCfg *installTUIIO) (*installTUI, error) {
	t := &installTUI{
		client:            c,
		noColor:           ioCfg.noColor || ioCfg.dumbTerm,
		dumbTerm:          ioCfg.dumbTerm,
		skipEnrich:        ioCfg.skipEnrich,
		appID:             seed.appID,
		title:             seed.appID,
		appDataLocations:  slices.Clone(seed.storageLocs),
		folderSets:        slices.Clone(seed.folderSets),
		manifest:          seed.manifest,
		manifestRaw:       seed.plan.Manifest,
		defaultedFrom:     maps.Clone(seed.plan.DefaultedFrom),
		portNotes:         maps.Clone(seed.plan.PortNotes),
		missingRequires:   slices.Clone(seed.plan.MissingRequires),
		name:              seed.req.Name,
		engine:            seed.req.Engine,
		catalogID:         seed.req.Catalog,
		appData:           seed.storageBase,
		picks:             maps.Clone(seed.picks),
		values:            maps.Clone(seed.req.Values),
		paths:             clonePathLists(seed.req.Paths),
		interfaces:        clonePlanIfaces(seed.plan.Interfaces),
		stackNet:          seed.req.Network,
		stackIP:           seed.req.IP,
		stackMAC:          seed.req.MAC,
		freshData:         seed.req.FreshData,
		noStart:           seed.req.Start != nil && !*seed.req.Start,
		gpuPlan:           cloneGPUPlan(seed.plan.GPU),
		gpu:               cloneBoolPtr(seed.req.GPU),
		allowCaps:         seed.allowCaps,
		suggestedURL:      map[string]string{},
		touchedName:       seed.touchedName,
		touchedEngine:     seed.touchedEngine,
		touchedCatalog:    seed.touchedCatalog,
		touchedAppData:    seed.touchedAppData,
		touchedTag:        seed.touchedTag,
		touchedGivenName:  seed.touchedGivenName,
		wantNameSet:       seed.wantNameSet,
		touchedNet:        seed.touchedNet,
		touchedRestart:    seed.touchedRestart,
		touchedAutoUpdate: seed.touchedAutoUpdate,
		touchedFreshData:  seed.touchedFreshData,
		touchedNoStart:    seed.touchedNoStart,
		touchedGPU:        seed.touchedGPU,
		touchedVars:       maps.Clone(seed.userVars),
		touchedChoices:    maps.Clone(seed.touchedChoices),
	}
	if t.picks == nil {
		t.picks = map[string]string{}
	}
	if t.values == nil {
		t.values = map[string]string{}
	}
	if t.paths == nil {
		t.paths = map[string][]string{}
	}
	if t.touchedVars == nil {
		t.touchedVars = map[string]bool{}
	}
	if t.touchedChoices == nil {
		t.touchedChoices = map[string]bool{}
	}
	if seed.req.Restart != nil {
		t.restart = *seed.req.Restart
	} else {
		t.restart = composepkg.Restart{Policy: "unless-stopped"}
	}
	if seed.req.KeepUpToDate != nil {
		t.keepUpToDate = *seed.req.KeepUpToDate
	}

	t.loadDaemonContext(ctx)

	if t.catalogID == "" && len(t.sources) > 0 {
		t.catalogID = t.sources[0].catalogID
	}
	for i, s := range t.sources {
		if s.catalogID == t.catalogID {
			t.srcIdx = i
			if s.title != "" {
				t.title = s.title
			}
			break
		}
	}

	defTrain := t.defaultTrain()
	if seed.touchedTag && seed.rawTagFlag != "" {
		if slices.Contains(t.trainIDs(), seed.rawTagFlag) {
			t.train = seed.rawTagFlag
		} else {
			t.train = defTrain
			t.customTag = seed.rawTagFlag
		}
	} else if seed.req.Tag != "" {
		t.train = seed.req.Tag
	} else {
		t.train = defTrain
	}

	if seed.wantNameSet {
		t.wantName = seed.wantName
		t.givenName = seed.req.GivenName
	} else if seed.req.GivenName != "" {
		t.wantName = true
		t.givenName = seed.req.GivenName
	} else if t.offerName() {
		t.wantName = true
		t.givenName = freeNameFor(nameLabel(t.folderOf(t.name)), t.names)
	}

	for _, v := range t.manifest.Variables {
		if v.Type == "public_url" && t.values[v.Name] != "" {
			t.suggestedURL[v.Name] = t.values[v.Name]
		}
	}
	t.seededSlug = t.folderOf(t.name)
	t.seededBase = t.effectiveStorageBase()

	t.syncDerivedState(ctx, true)
	if seed.allowCaps {
		t.allowCaps = true
	}
	t.refreshEnrichment(ctx)
	return t, nil
}

func (t *installTUI) loadDaemonContext(ctx context.Context) {
	var engResp struct {
		Default string       `json:"default"`
		Engines []engineInfo `json:"engines"`
	}
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/engine", nil, &engResp); err == nil {
		t.engines = engResp.Engines
		if t.engine == "" {
			t.engine = engResp.Default
		}
	}

	t.loadNetworksForEngine(ctx)

	var ns namesView
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/names", nil, &ns); err == nil {
		t.names = ns
	}

	var lo leftovers
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/maintenance/leftovers", nil, &lo); err == nil {
		t.leftoverFolders = lo.Folders
	}

	var stacks []stackWithStatus
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/stacks", nil, &stacks); err == nil {
		for _, st := range stacks {
			if st.Stack != nil && st.Name != "" {
				t.stackIDs = append(t.stackIDs, st.Name)
			}
		}
	}

	var about struct {
		Mode string `json:"mode"`
	}
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/about", nil, &about); err == nil {
		t.hostMode = about.Mode == "host"
	}

	catNames := map[string]string{}
	var catsResp struct {
		Catalogs []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"catalogs"`
	}
	if err := t.client.doJSON(ctx, http.MethodGet, "/api/catalogs", nil, &catsResp); err == nil {
		for _, c := range catsResp.Catalogs {
			catNames[c.ID] = c.Name
		}
	}

	var catDoc struct {
		Apps []struct {
			catalog.Entry
			Catalog string `json:"catalog"`
		} `json:"apps"`
	}
	if err := t.client.doJSON(ctx, http.MethodGet, "/catalog/catalog.json", nil, &catDoc); err == nil {
		for _, a := range catDoc.Apps {
			if a.ID != t.appID {
				continue
			}
			cname := catNames[a.Catalog]
			if cname == "" {
				cname = a.Catalog
			}
			title := a.Name
			if title == "" {
				title = a.ID
			}
			t.sources = append(t.sources, tuiCatalogSource{
				catalogID:   a.Catalog,
				catalogName: cname,
				title:       title,
				class:       a.Class,
				version:     a.Version,
				variants:    a.Variants,
			})
		}
	}
	if len(t.sources) > 0 && t.sources[0].title != "" {
		t.title = t.sources[0].title
	}
}

func (t *installTUI) loadNetworksForEngine(ctx context.Context) {
	p := "/api/networks"
	if t.engine != "" {
		p += "?engine=" + url.QueryEscape(t.engine)
	}
	var nets []engine.Network
	if err := t.client.doJSON(ctx, http.MethodGet, p, nil, &nets); err == nil {
		t.networks = nets
	} else {
		t.networks = nil
	}
}

func (t *installTUI) refreshEnrichment(ctx context.Context) {
	if t.skipEnrich {
		return
	}

	repo := t.primaryImageRepo()
	if repo != "" && t.train != "" {
		rctx, rcancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		q := url.Values{}
		q.Set("image", repo)
		q.Set("train", t.train)
		var roll struct {
			Version string `json:"version"`
		}
		if err := t.client.doJSON(rctx, http.MethodGet, "/api/registry/rolling?"+q.Encode(), nil, &roll); err == nil {
			t.rollingVersion = roll.Version
		}
		rcancel()
	}

	sctx, scancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer scancel()
	sizeReq := installRequest{
		AppID:    t.appID,
		Manifest: t.manifestRaw,
		Tag:      t.effectiveGlobalTag(),
		Choices:  t.picks,
		Engine:   t.engine,
		Values:   t.values,
	}
	var sizeResp installSizeResponse
	if err := t.client.doJSON(sctx, http.MethodPost, "/api/apps/size", sizeReq, &sizeResp); err == nil {
		t.downloadLabel = formatSizeSummary(sizeResp)
	}
}

func (t *installTUI) loadRegistryVersions(ctx context.Context) {
	if t.skipEnrich || t.versionsLoaded {
		return
	}
	t.versionsLoaded = true
	repo := t.primaryImageRepo()
	if repo == "" {
		return
	}
	vctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var trains map[string][]tuiVersionPin
	if err := t.client.doJSON(vctx, http.MethodGet, "/api/registry/versions?image="+url.QueryEscape(repo), nil, &trains); err == nil {
		t.trains = trains
	}
}

func formatSizeSummary(resp installSizeResponse) string {
	if len(resp.Images) == 0 {
		return ""
	}
	allLocal := true
	anyKnown := false
	for _, img := range resp.Images {
		if !img.Local {
			allLocal = false
		}
		if !img.Unknown && img.Bytes > 0 {
			anyKnown = true
		}
	}
	if allLocal {
		return "already on host"
	}
	if !anyKnown || resp.Download <= 0 {
		return ""
	}
	return "~" + formatHumanBytes(resp.Download)
}

func formatHumanBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%d MB", (n+mb/2)/mb)
	case n >= kb:
		return fmt.Sprintf("%d KB", (n+kb/2)/kb)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (t *installTUI) activeSource() *tuiCatalogSource {
	if t.srcIdx >= 0 && t.srcIdx < len(t.sources) {
		return &t.sources[t.srcIdx]
	}
	return nil
}

func (t *installTUI) isStackClass() bool {
	if t.manifest != nil && t.manifest.Class == "stack" {
		return true
	}
	if src := t.activeSource(); src != nil && src.class == "stack" {
		return true
	}
	return false
}

func (t *installTUI) primaryImageRepo() string {
	if src := t.activeSource(); src != nil {
		if repo := entryImageRepo(catalog.Entry{Variants: src.variants}); repo != "" {
			return repo
		}
	}
	return t.client.lookupAppImageRepo(context.Background(), t.appID, t.catalogID)
}

func (t *installTUI) trainIDs() []string {
	src := t.activeSource()
	if src == nil || len(src.variants) == 0 {
		if t.train != "" {
			return []string{t.train}
		}
		return nil
	}
	out := make([]string, 0, len(src.variants))
	for _, v := range src.variants {
		if v.ID != "" && !slices.Contains(out, v.ID) {
			out = append(out, v.ID)
		}
	}
	return out
}

func (t *installTUI) defaultTrain() string {
	if src := t.activeSource(); src != nil && len(src.variants) > 0 {
		return defaultTagFor(catalog.Entry{Variants: src.variants})
	}
	return "latest"
}

func (t *installTUI) effectiveTag() string {
	if ct := strings.TrimSpace(t.customTag); ct != "" {
		return ct
	}
	if t.versionPin != "" {
		return t.versionPin
	}
	if t.train != "" {
		return t.train
	}
	return "latest"
}

func (t *installTUI) effectiveGlobalTag() string {
	if t.isStackClass() {
		return ""
	}
	return t.effectiveTag()
}

func (t *installTUI) enabledEngines() []engineInfo {
	var out []engineInfo
	for _, e := range t.engines {
		if e.Enabled {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		for _, e := range t.engines {
			if e.Available {
				out = append(out, e)
			}
		}
	}
	return out
}

func (t *installTUI) currentEngineInfo() *engineInfo {
	for i := range t.engines {
		if t.engines[i].Name == t.engine {
			return &t.engines[i]
		}
	}
	return nil
}

func (t *installTUI) usesDirector() bool {
	if info := t.currentEngineInfo(); info != nil {
		return info.DirectorBundles
	}
	return t.client.engineUsesDirectorBundles(context.Background(), t.engine)
}

func (t *installTUI) optionUnsupportedOnEngine(o manifest.Option) bool {
	return t.usesDirector() && strings.TrimSpace(o.Services) != "" && o.Appjail == nil
}

func (t *installTUI) effectiveStorageBase() string {
	if t.appData != "" {
		return t.appData
	}
	if len(t.appDataLocations) > 0 && t.appDataLocations[0] != "" {
		return t.appDataLocations[0]
	}
	return "/containers"
}

func (t *installTUI) folderOf(name string) string {
	base := storageSlug(name, t.appID)
	if base == "" {
		base = t.appID
	}
	id := base
	for n := 2; slices.Contains(t.stackIDs, id); n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}

func (t *installTUI) offerName() bool {
	return t.names.Ready && t.manifest != nil && t.manifest.WebPort != "" && t.manifest.Names == nil
}

func (t *installTUI) nameOwnerOf(label string) string {
	if label == "" {
		return ""
	}
	for stackKey, h := range t.names.Names {
		if h.Name == label || slices.Contains(h.ExtraNames, label) {
			return stackKey
		}
	}
	if slices.Contains(t.names.Taken, label) {
		return "another host"
	}
	return ""
}

func (t *installTUI) nameTakenProblem() string {
	if !t.offerName() || !t.wantName {
		return ""
	}
	lbl := nameLabel(t.givenName)
	if lbl == "" {
		return "Enter a subdomain for Open it at, or turn it off"
	}
	owner := t.nameOwnerOf(lbl)
	if owner == "" {
		return ""
	}
	ownerName, _, _ := strings.Cut(owner, "/")
	return fmt.Sprintf("%s.%s is already used by %s", lbl, t.names.Domain, ownerName)
}

func (t *installTUI) namedURL() string {
	if !t.offerName() || !t.wantName || t.nameTakenProblem() != "" {
		return ""
	}
	lbl := nameLabel(t.givenName)
	if lbl == "" || t.names.Domain == "" {
		return ""
	}
	return "https://" + lbl + "." + t.names.Domain
}

func (t *installTUI) findKeptDataCurrent() *leftoverDir {
	base := strings.TrimRight(t.effectiveStorageBase(), "/")
	slug := t.folderOf(t.name)
	if base == "" || slug == "" {
		return nil
	}
	want := base + "/" + slug
	for i := range t.leftoverFolders {
		f := &t.leftoverFolders[i]
		if !f.SetAside && f.Path == want {
			return f
		}
	}
	return nil
}

func parsePlainVersionNumbers(v string) ([]int, bool) {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" || dateVerRe.MatchString(trimmed) {
		return nil, false
	}
	m := verNumsRe.FindStringSubmatch(trimmed)
	if m == nil {
		return nil, false
	}
	parts := strings.Split(m[1], ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		nums = append(nums, n)
	}
	return nums, true
}

func isOlderVersion(installing, kept string) bool {
	a, okA := parsePlainVersionNumbers(installing)
	b, okB := parsePlainVersionNumbers(kept)
	if !okA || !okB {
		return false
	}
	maxLen := max(len(a), len(b))
	for i := range maxLen {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func (t *installTUI) installingVersionString() string {
	if ct := strings.TrimSpace(t.customTag); ct != "" {
		return ct
	}
	if t.versionPin != "" {
		for _, p := range t.trains[t.train] {
			if p.Tag == t.versionPin && p.Version != "" {
				return p.Version
			}
		}
		return t.versionPin
	}
	if t.rollingVersion != "" {
		return t.rollingVersion
	}
	if pins := t.trains[t.train]; len(pins) > 0 && pins[0].Version != "" {
		return pins[0].Version
	}
	if src := t.activeSource(); src != nil {
		for _, v := range src.variants {
			if v.ID == t.train && v.Version != "" {
				return v.Version
			}
		}
		if src.version != "" {
			return src.version
		}
	}
	return ""
}

func (t *installTUI) replan(ctx context.Context, resetManifest bool) error {
	if resetManifest {
		t.picks = map[string]string{}
		t.values = map[string]string{}
		t.paths = map[string][]string{}
		t.touchedVars = map[string]bool{}
		t.touchedChoices = map[string]bool{}
		t.trains = nil
		t.versionsLoaded = false
		t.rollingVersion = ""
		t.versionPin = ""
		t.customTag = ""
		t.proxiedFor = nil
	}

	if t.usesDirector() && t.manifest != nil {
		for _, ch := range t.manifest.Choices {
			pickID := t.picks[ch.ID]
			if opt := ch.Option(pickID); opt != nil && t.optionUnsupportedOnEngine(*opt) {
				t.picks[ch.ID] = ch.Default
			}
		}
	}

	q := url.Values{}
	if t.engine != "" {
		q.Set("engine", t.engine)
	}
	if t.catalogID != "" {
		q.Set("catalog", t.catalogID)
	}
	if t.name != "" {
		q.Set("name", t.name)
	}
	if t.appData != "" {
		q.Set("appData", t.appData)
	}
	if !resetManifest && t.manifest != nil {
		for _, ch := range t.manifest.Choices {
			if pickID := t.picks[ch.ID]; pickID != "" {
				q.Add("choice", ch.ID+"="+pickID)
			}
		}
	}

	var plan installPlan
	if err := t.client.doJSON(ctx, http.MethodGet, appPlanURL(t.appID, q), nil, &plan); err != nil {
		return err
	}
	m, err := manifest.Parse(plan.Manifest)
	if err != nil {
		return err
	}

	prevIfaces := clonePlanIfaces(t.interfaces)
	t.manifest = m
	t.manifestRaw = plan.Manifest
	t.defaultedFrom = maps.Clone(plan.DefaultedFrom)
	t.portNotes = maps.Clone(plan.PortNotes)
	t.gpuPlan = cloneGPUPlan(plan.GPU)
	if !t.touchedGPU {
		if plan.GPU != nil && plan.GPU.Available {
			v := plan.GPU.Enabled
			t.gpu = &v
		} else {
			t.gpu = nil
		}
	}

	if t.engine == "" && plan.Engine != "" {
		t.engine = plan.Engine
	}
	if !t.touchedAppData && plan.AppData != "" {
		t.appData = plan.AppData
	}
	if !t.touchedName && plan.Name != "" {
		t.name = plan.Name
	}
	if resetManifest {
		t.train = t.defaultTrain()
	}

	newPicks := map[string]string{}
	for _, ch := range m.Choices {
		newPicks[ch.ID] = ch.Default
	}
	for k, v := range plan.Choices {
		newPicks[k] = v
	}
	if !resetManifest {
		for k, v := range t.picks {
			if _, ok := newPicks[k]; ok {
				if ch := findChoiceByID(m.Choices, k); ch != nil {
					if opt := ch.Option(v); opt != nil && !t.optionUnsupportedOnEngine(*opt) {
						newPicks[k] = v
					}
				}
			}
		}
	}
	t.picks = newPicks

	newVals := maps.Clone(plan.Values)
	if newVals == nil {
		newVals = map[string]string{}
	}
	newPaths := clonePathLists(plan.Paths)
	for k := range t.touchedVars {
		if val, ok := t.values[k]; ok {
			newVals[k] = val
		}
		if pl, ok := t.paths[k]; ok {
			newPaths[k] = slices.Clone(pl)
		}
	}
	t.values = newVals
	t.paths = newPaths

	for _, v := range m.Variables {
		if v.Type == "public_url" && !t.touchedVars[v.Name] {
			t.suggestedURL[v.Name] = t.values[v.Name]
		}
	}
	t.seededSlug = t.folderOf(plan.Name)
	t.seededBase = t.effectiveStorageBase()
	t.reseedUntouchedPaths()

	if !t.touchedRestart && plan.Restart != nil && plan.Restart.Policy != "" {
		t.restart = *plan.Restart
	}
	if !t.touchedAutoUpdate && plan.KeepUpToDate != nil {
		t.keepUpToDate = *plan.KeepUpToDate
	}
	if !t.wantNameSet && !t.touchedGivenName {
		if plan.GivenName != "" {
			t.wantName = true
			t.givenName = plan.GivenName
		}
	}

	if !t.touchedNet {
		t.interfaces = clonePlanIfaces(plan.Interfaces)
		t.stackNet = plan.Network
		t.stackIP = plan.IP
		t.stackMAC = plan.MAC
	} else if len(plan.Interfaces) > 0 {
		t.interfaces = keepAttachablePlanIfaces(prevIfaces, plan.Interfaces, t.networks)
	}

	t.syncTagVariables()
	t.syncDerivedState(ctx, false)
	t.refreshEnrichment(ctx)
	return nil
}

func findChoiceByID(choices []manifest.Choice, id string) *manifest.Choice {
	for i := range choices {
		if choices[i].ID == id {
			return &choices[i]
		}
	}
	return nil
}

func keepAttachablePlanIfaces(edits, fresh map[string][]planIface, nets []engine.Network) map[string][]planIface {
	okNet := func(name string) bool {
		if composepkg.BuiltIn(name) || name == manifest.NetworkPrivate {
			return true
		}
		for _, n := range nets {
			if n.Name == name {
				return true
			}
		}
		return false
	}
	out := make(map[string][]planIface, len(fresh))
	for svc, defRows := range fresh {
		var kept []planIface
		for _, r := range edits[svc] {
			if okNet(r.Network) {
				kept = append(kept, r)
			}
		}
		if len(kept) > 0 {
			out[svc] = kept
		} else {
			out[svc] = slices.Clone(defRows)
		}
	}
	return out
}

func (t *installTUI) reseedUntouchedPaths() {
	if t.manifest == nil {
		return
	}
	slug := t.folderOf(t.name)
	base := t.effectiveStorageBase()
	if slug == t.seededSlug && base == t.seededBase {
		return
	}
	for _, v := range t.manifest.Variables {
		if v.Type != "path" || t.touchedVars[v.Name] || t.defaultedFrom[v.Name] != "" {
			continue
		}
		hint := pathHintFor(v.Name, base, slug)
		p := defaultPathFor(v.Default, t.appID, t.appDataLocations, base, slug, hint)
		t.paths[v.Name] = []string{p}
		t.values[v.Name] = p
	}
	t.seededSlug = slug
	t.seededBase = base
}

func (t *installTUI) syncTagVariables() {
	if t.manifest == nil {
		return
	}
	repo := t.primaryImageRepo()
	effTag := t.effectiveTag()
	for _, v := range t.manifest.Variables {
		if v.Type != "image_tag" || t.touchedVars[v.Name] {
			continue
		}
		if repo != "" && v.Image == repo {
			t.values[v.Name] = effTag
		} else if t.isStackClass() && v.Image == "" {
			t.values[v.Name] = effTag
		}
	}
}

func (t *installTUI) syncDerivedState(_ context.Context, initial bool) {
	if t.manifest == nil {
		return
	}
	t.reseedUntouchedPaths()

	if t.offerName() && !t.touchedGivenName && !t.wantNameSet {
		t.givenName = freeNameFor(nameLabel(t.folderOf(t.name)), t.names)
	}

	named := t.namedURL()
	hasProxy := named != ""
	var behindVars []manifest.Var
	for _, v := range t.manifest.Variables {
		if v.BehindProxy != nil {
			behindVars = append(behindVars, v)
		}
	}
	if len(behindVars) > 0 && (t.proxiedFor == nil || *t.proxiedFor != hasProxy) {
		val := hasProxy
		t.proxiedFor = &val
		for _, v := range behindVars {
			if !t.touchedVars[v.Name] {
				if hasProxy {
					t.values[v.Name] = *v.BehindProxy
				} else {
					t.values[v.Name] = v.Default
				}
			}
		}
	}

	webNet, webOwn, webIP := t.webNetworkState()
	_ = webNet
	for _, v := range t.manifest.Variables {
		if v.Type != "public_url" || t.touchedVars[v.Name] {
			continue
		}
		cur := t.values[v.Name]
		prevSug, hadSug := t.suggestedURL[v.Name]
		if hadSug && cur != prevSug && cur != v.Default {
			continue
		}
		var next string
		if named != "" {
			next = named
		} else if !v.NeedsDomain {
			next = suggestedPublicURL(t.manifest.WebPort, t.manifest.WebHTTPS, t.values, "localhost", webOwn, webIP, t.manifestRaw)
		}
		t.suggestedURL[v.Name] = next
		t.values[v.Name] = next
	}

	kd := t.findKeptDataCurrent()
	if kd != nil && !t.touchedFreshData {
		t.freshData = isOlderVersion(t.installingVersionString(), kd.Version)
	}

	chosenSvcs := t.manifest.ChosenServices(t.picks)
	offHost := computeOffHostServices(t.interfaces, t.stackNet, chosenSvcs)
	t.capabilities = detectHostCapabilities(capabilityCheckInput{
		Compose:          t.manifest.Compose(),
		Choices:          t.manifest.Choices,
		Picks:            t.picks,
		Variables:        t.manifest.Variables,
		Values:           t.values,
		Paths:            t.paths,
		UserVars:         t.touchedVars,
		AppDataLocations: t.appDataLocations,
		StorageBase:      t.effectiveStorageBase(),
		FolderSets:       t.folderSets,
		OffHost:          offHost,
	})
	if t.gpu != nil && *t.gpu && t.gpuPlan != nil && t.gpuPlan.Available {
		t.capabilities = append(t.capabilities, "Host GPU device access (/dev/dri)")
	}
	capKey := strings.Join(t.capabilities, "|")
	if capKey != t.lastCapKey {
		t.lastCapKey = capKey
		if !initial {
			t.allowCaps = false
		}
	}
}

func (t *installTUI) perServiceNetworking() bool {
	return len(t.interfaces) > 0 && t.stackNet == ""
}

func (t *installTUI) webNetworkState() (webNet string, ownAddr bool, webIP string) {
	if t.manifest == nil {
		return "", false, ""
	}
	chosenSvcs := t.manifest.ChosenServices(t.picks)
	if t.perServiceNetworking() {
		netPlan := map[string]string{}
		for _, svc := range chosenSvcs {
			spec := t.manifest.Networking[svc]
			if spec == "" {
				spec = t.manifest.Networking["*"]
			}
			if spec != "" {
				netPlan[svc] = spec
			}
		}
		webNet = exposedNetwork(chosenSvcs, netPlan, t.interfaces)
		for _, svc := range chosenSvcs {
			if netPlan[svc] == manifest.NetworkDefault && len(t.interfaces[svc]) > 0 {
				webIP = t.interfaces[svc][0].IP
				break
			}
		}
		if webIP == "" && len(chosenSvcs) > 0 && len(t.interfaces[chosenSvcs[0]]) > 0 {
			webIP = t.interfaces[chosenSvcs[0]][0].IP
		}
	} else {
		webNet = t.shownStackNetwork()
		webIP = t.stackIP
	}
	ownAddr = isOwnAddressNetwork(webNet, t.networks)
	return webNet, ownAddr, webIP
}

func (t *installTUI) shownStackNetwork() string {
	if t.stackNet != "" {
		return t.stackNet
	}
	if hostNetworkedManifest(t.manifestRaw) && !t.usesDirector() {
		return composepkg.Host
	}
	return composepkg.Bridge
}

func (t *installTUI) ownPortsWhenUnpublished() []string {
	if t.manifest == nil {
		return nil
	}
	webNet, webOwn, _ := t.webNetworkState()
	if !webOwn && webNet != composepkg.Host {
		return nil
	}
	var out []string
	for _, v := range t.manifest.Variables {
		if v.Type != "port" {
			continue
		}
		if p := insidePort(t.manifestRaw, v.Name); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func (t *installTUI) mustTypeVar(v manifest.Var) bool {
	if v.Type != "public_url" || v.Optional {
		return false
	}
	_, webOwn, webIP := t.webNetworkState()
	named := t.namedURL()
	return (webOwn && webIP == "" && named == "") || (v.NeedsDomain && named == "")
}

func (t *installTUI) splitVarsByLevel() (primary, options, advanced []manifest.Var) {
	if t.manifest == nil {
		return nil, nil, nil
	}
	byChoice := choiceOwnedVarNames(t.manifest.Choices)
	fills := fjordFilledVarNames(t.manifest)
	for _, v := range t.manifest.Variables {
		if byChoice[v.Name] || fills[v.Name] {
			continue
		}
		lvl := varLevelOf(v)
		if t.mustTypeVar(v) || lvl == "primary" {
			primary = append(primary, v)
		} else if lvl == "options" {
			options = append(options, v)
		} else {
			advanced = append(advanced, v)
		}
	}
	return primary, options, advanced
}

func (t *installTUI) pinChoices() []tuiVersionPin {
	pins := t.trains[t.train]
	out := []tuiVersionPin{{Version: "", Tag: ""}}
	out = append(out, pins...)
	return out
}

func (t *installTUI) summaryLine() string {
	ver := t.installingVersionString()
	trainLabel := t.train
	if trainLabel == "" {
		trainLabel = "latest"
	}
	var verPart string
	switch {
	case strings.TrimSpace(t.customTag) != "":
		verPart = strings.TrimSpace(t.customTag)
	case t.versionPin != "":
		verPart = t.versionPin
	case ver != "":
		if !strings.HasPrefix(ver, "v") {
			ver = "v" + ver
		}
		if len(t.trainIDs()) > 1 {
			verPart = fmt.Sprintf("%s (%s)", ver, trainLabel)
		} else {
			verPart = ver
		}
	default:
		verPart = ":" + trainLabel
	}

	parts := []string{verPart}
	if t.engine != "" {
		parts = append(parts, t.engine)
	}

	if t.manifest != nil {
		var pickedLabels []string
		for _, ch := range t.manifest.Choices {
			pickID := t.picks[ch.ID]
			if pickID == "" {
				pickID = ch.Default
			}
			if opt := ch.Option(pickID); opt != nil {
				lbl := opt.Label
				if lbl == "" {
					lbl = opt.ID
				}
				pickedLabels = append(pickedLabels, lbl)
			}
		}
		if len(pickedLabels) > 0 {
			parts = append(parts, "with "+strings.Join(pickedLabels, ", "))
		}
	}

	hasData := false
	if t.manifest != nil {
		for _, v := range t.manifest.Variables {
			if v.Type == "path" || v.Type == "zfs_dataset" {
				hasData = true
				break
			}
		}
	}
	if hasData {
		parts = append(parts, strings.TrimRight(t.effectiveStorageBase(), "/")+"/"+t.folderOf(t.name))
	}
	if t.downloadLabel != "" {
		parts = append(parts, t.downloadLabel)
	}
	sep := " · "
	if t.dumbTerm {
		sep = " | "
	}
	return strings.Join(parts, sep)
}

func typedVarValidationProblem(v manifest.Var, raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if v.IsBool() {
		return ""
	}
	switch v.Type {
	case "int":
		if !intVarRe.MatchString(s) {
			return "must be a whole number"
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return "must be a whole number"
		}
		if v.Min != nil && n < *v.Min {
			return fmt.Sprintf("must be at least %d", *v.Min)
		}
		if v.Max != nil && n > *v.Max {
			return fmt.Sprintf("must be at most %d", *v.Max)
		}
	case "choice":
		if len(v.Options) > 0 && !v.HasOption(s) {
			return "pick one of " + varChoiceValuesLabel(v)
		}
	case "size":
		if !sizeVarRe.MatchString(s) {
			return "enter a positive whole number and unit (e.g. 50g or 512m)"
		}
	}
	return ""
}

func varChoiceValuesLabel(v manifest.Var) string {
	vals := make([]string, len(v.Options))
	for i, o := range v.Options {
		vals[i] = o.Value
	}
	return strings.Join(vals, ", ")
}

func ipv4AddressProblem(addr string, netObj *engine.Network) string {
	a := strings.TrimSpace(addr)
	if a == "" {
		return ""
	}
	ip := net.ParseIP(a)
	if ip == nil || ip.To4() == nil || strings.Count(a, ".") != 3 {
		return fmt.Sprintf("%s is not an IPv4 address", a)
	}
	ip4 := ip.To4()
	if netObj == nil || netObj.Subnet == "" {
		return ""
	}
	_, ipNet, err := net.ParseCIDR(netObj.Subnet)
	if err != nil || ipNet.IP.To4() == nil {
		return ""
	}
	if !ipNet.Contains(ip4) {
		return fmt.Sprintf("%s is not in %s", a, netObj.Subnet)
	}
	ones, bits := ipNet.Mask.Size()
	if bits == 32 && ones < 32 {
		netAddr := ipNet.IP.To4()
		if ip4.Equal(netAddr) {
			return fmt.Sprintf("%s is the network address of %s", a, netObj.Subnet)
		}
		bcast := make(net.IP, 4)
		binary.BigEndian.PutUint32(bcast, binary.BigEndian.Uint32(netAddr)|^binary.BigEndian.Uint32(net.IP(ipNet.Mask).To4()))
		if ip4.Equal(bcast) {
			return fmt.Sprintf("%s is the broadcast address of %s", a, netObj.Subnet)
		}
	}
	if netObj.AddressSource != "engine" && netObj.Gateway != "" {
		if gw := net.ParseIP(netObj.Gateway); gw != nil && gw.To4() != nil && ip4.Equal(gw.To4()) {
			return fmt.Sprintf("%s is the gateway for %s", a, netObj.Subnet)
		}
	}
	return ""
}

func (t *installTUI) findNetwork(name string) *engine.Network {
	for i := range t.networks {
		if t.networks[i].Name == name {
			return &t.networks[i]
		}
	}
	return nil
}

func (t *installTUI) directorMissingJails() []string {
	if !t.usesDirector() || t.manifest == nil || t.manifest.Appjail() == nil {
		return nil
	}
	cp, err := manifest.Parse(t.manifestRaw)
	if err != nil {
		return nil
	}
	vals := maps.Clone(t.values)
	if vals == nil {
		vals = map[string]string{}
	}
	for _, ch := range cp.Choices {
		pickID := t.picks[ch.ID]
		if pickID == "" {
			pickID = ch.Default
		}
		if opt := ch.Option(pickID); opt != nil {
			for _, a := range opt.Ask {
				if vals[a.Name] == "" {
					vals[a.Name] = "-"
				}
			}
		}
	}
	if _, err := cp.ApplyChoices(t.picks, vals); err != nil {
		return nil
	}
	return appjailShort(cp.Appjail(), cp.Picked(), cp.Compose())
}

func (t *installTUI) blockReason() string {
	if !stack.ValidDisplayName(strings.TrimSpace(t.name)) {
		return "enter a valid stack name"
	}
	if prob := t.nameTakenProblem(); prob != "" {
		return prob
	}
	if noJail := t.directorMissingJails(); len(noJail) > 0 {
		return fmt.Sprintf("%s has no bundle jail for %s on %s", t.appID, strings.Join(noJail, ", "), t.engine)
	}
	if len(t.missingRequires) > 0 {
		return formatMissingRequiresError(t.missingRequires)
	}
	if t.manifest == nil {
		return "manifest not loaded"
	}

	req := t.buildInstallRequest()
	missing, _ := checkInstallMissing(t.manifest, t.picks, req)
	if len(missing) > 0 {
		return "fill in " + strings.Join(missing, ", ")
	}

	byChoice := choiceOwnedVarNames(t.manifest.Choices)
	fills := fjordFilledVarNames(t.manifest)
	var badURLs []string
	var badTyped []string
	for _, v := range t.manifest.Variables {
		if byChoice[v.Name] || fills[v.Name] {
			continue
		}
		val := t.values[v.Name]
		if v.Type == "public_url" {
			if prob := publicURLProblem(val, v.NeedsDomain); prob != "" {
				badURLs = append(badURLs, v.Name)
			}
		} else if prob := strings.TrimSpace(val); prob != "" {
			if v.Type == "choice" && len(v.Options) > 0 && !v.HasOption(prob) {
				badTyped = append(badTyped, v.Name)
			} else if v.Type != "choice" && typedVarValidationProblem(v, prob) != "" {
				badTyped = append(badTyped, v.Name)
			}
		}
	}
	if len(badURLs) > 0 {
		return "fix the address in " + strings.Join(badURLs, ", ")
	}
	if len(badTyped) > 0 {
		return "fix " + strings.Join(badTyped, ", ")
	}

	usesDir := t.usesDirector()
	if t.perServiceNetworking() {
		chosenSvcs := t.manifest.ChosenServices(t.picks)
		var needAddr []string
		for _, svc := range chosenSvcs {
			for _, r := range t.interfaces[svc] {
				n := t.findNetwork(r.Network)
				if prob := ipv4AddressProblem(r.IP, n); prob != "" {
					return prob
				}
				if n != nil && strings.TrimSpace(r.IP) == "" {
					if n.AddressSource == "static" || (usesDir && n.AddressSource == "pool") {
						needAddr = append(needAddr, svc+" on "+r.Network)
					}
				}
			}
		}
		if len(needAddr) > 0 {
			return "give an address: " + strings.Join(needAddr, ", ")
		}
	} else if t.stackNet != "" && !composepkg.BuiltIn(t.stackNet) {
		n := t.findNetwork(t.stackNet)
		if prob := ipv4AddressProblem(t.stackIP, n); prob != "" {
			return prob
		}
		if n != nil && strings.TrimSpace(t.stackIP) == "" {
			if n.AddressSource == "static" || (usesDir && n.AddressSource == "pool") {
				return fmt.Sprintf("%s allocates nothing: give this app an IP address", t.stackNet)
			}
		}
	}

	if len(t.capabilities) > 0 && !t.allowCaps {
		return "confirm host capabilities above"
	}
	return ""
}

func (t *installTUI) buildRows() []tuiRow {
	var rows []tuiRow
	foldClosed := "▸"
	foldOpen := "▾"
	if t.dumbTerm {
		foldClosed = ">"
		foldOpen = "v"
	}

	nameNote := fmt.Sprintf("Change it to run another copy, e.g. %s-2", t.appID)
	nameWarn := false
	if !stack.ValidDisplayName(strings.TrimSpace(t.name)) {
		nameNote = "Letters, digits, spaces, dots, dashes and underscores; up to 64 chars"
		nameWarn = true
	} else if slices.Contains(t.stackIDs, t.appID) {
		nameNote = fmt.Sprintf("%s is already installed; this is another copy", t.appID)
	}
	rows = append(rows, tuiRow{
		kind:       rowName,
		label:      "Name",
		value:      t.name,
		note:       nameNote,
		warnNote:   nameWarn,
		selectable: true,
	})

	if kd := t.findKeptDataCurrent(); kd != nil {
		verdict := "Reuse existing data"
		if t.freshData {
			verdict = "Set aside (start fresh)"
		}
		var meta []string
		if kd.Bytes > 0 {
			meta = append(meta, formatHumanBytes(kd.Bytes))
		}
		if kd.DeletedAt != nil {
			last := "last used " + kd.DeletedAt.UTC().Format("2006-01-02")
			if kd.Version != "" {
				last += " by " + kd.Version
			}
			meta = append(meta, last)
		} else if kd.Version != "" {
			meta = append(meta, "v"+kd.Version)
		}
		val := verdict
		if len(meta) > 0 {
			val += " (" + strings.Join(meta, ", ") + ")"
		}
		note := kd.Path
		warn := false
		if isOlderVersion(t.installingVersionString(), kd.Version) && !t.freshData {
			note = "Last used by a newer version; Space sets it aside to start fresh"
			warn = true
		}
		rows = append(rows, tuiRow{
			kind:       rowKeptData,
			label:      "Kept data",
			value:      val,
			note:       note,
			warnNote:   warn,
			selectable: true,
		})
	}

	if t.offerName() {
		lbl := nameLabel(t.givenName)
		val := "Off (address only)"
		note := "Space toggles HTTPS name; Enter edits subdomain"
		warn := false
		if t.wantName {
			val = fmt.Sprintf("https://%s.%s", lbl, t.names.Domain)
			if prob := t.nameTakenProblem(); prob != "" {
				note = prob
				warn = true
			}
		}
		rows = append(rows, tuiRow{
			kind:       rowOpenAt,
			label:      "Open it at",
			value:      val,
			note:       note,
			warnNote:   warn,
			selectable: true,
		})
	}

	if t.manifest != nil {
		for _, ch := range t.manifest.Choices {
			pickID := t.picks[ch.ID]
			if pickID == "" {
				pickID = ch.Default
			}
			var parts []string
			for _, o := range ch.Options {
				lbl := o.Label
				if lbl == "" {
					lbl = o.ID
				}
				switch {
				case o.ID == pickID:
					parts = append(parts, "(*) "+lbl)
				case t.optionUnsupportedOnEngine(o):
					parts = append(parts, "(x) "+lbl)
				default:
					parts = append(parts, "( ) "+lbl)
				}
			}
			chLabel := ch.Label
			if chLabel == "" {
				chLabel = ch.ID
			}
			rows = append(rows, tuiRow{
				kind:       rowChoice,
				key:        ch.ID,
				label:      chLabel,
				value:      strings.Join(parts, "  "),
				note:       ch.Doc,
				selectable: true,
			})
			if opt := ch.Option(pickID); opt != nil {
				for _, a := range opt.Ask {
					rawVal := t.values[a.Name]
					shown := rawVal
					if a.Type == "secret" && shown != "" {
						shown = "********"
					}
					if strings.TrimSpace(rawVal) == "" {
						shown = "<required>"
					}
					rows = append(rows, tuiRow{
						kind:       rowAsk,
						key:        ch.ID,
						subKey:     a.Name,
						label:      "  " + a.Name + " *",
						value:      shown,
						note:       a.Label,
						warnNote:   strings.TrimSpace(rawVal) == "",
						selectable: true,
					})
				}
			}
		}
	}

	primaryVars, optionVars, advancedVars := t.splitVarsByLevel()
	for _, v := range primaryVars {
		rows = append(rows, t.renderVarRow(v, ""))
	}

	rows = append(rows, tuiRow{
		kind:       rowSummary,
		label:      "Defaults",
		value:      t.summaryLine(),
		selectable: false,
	})

	optArrow := foldClosed
	if t.showOptions {
		optArrow = foldOpen
	}
	rows = append(rows, tuiRow{
		kind:       rowFoldOptions,
		label:      optArrow + " Options",
		value:      "version, folders, ports, networking, updates",
		selectable: true,
	})

	if t.showOptions {
		if len(t.sources) > 1 {
			src := t.activeSource()
			val := t.catalogID
			if src != nil && src.catalogName != "" {
				val = src.catalogName
			}
			rows = append(rows, tuiRow{
				kind:       rowRepo,
				label:      "  Repository",
				value:      val,
				selectable: true,
			})
		}

		trains := t.trainIDs()
		if len(trains) > 1 {
			rows = append(rows, tuiRow{
				kind:       rowTrain,
				label:      "  Version",
				value:      t.train,
				selectable: true,
			})
		}

		pins := t.pinChoices()
		if len(pins) > 1 || len(trains) > 0 {
			pinVal := "Keep up to date"
			if ver := t.installingVersionString(); ver != "" && t.versionPin == "" {
				pinVal += fmt.Sprintf(" (now %s)", strings.TrimPrefix(ver, "v"))
			}
			if t.versionPin != "" {
				pinVal = "Stay on " + t.versionPin
				for _, p := range pins {
					if p.Tag == t.versionPin && p.Version != "" {
						pinVal = "Stay on " + p.Version
						break
					}
				}
			}
			rows = append(rows, tuiRow{
				kind:       rowPin,
				label:      "  Updates",
				value:      pinVal,
				selectable: len(pins) > 1,
			})
		}

		if len(t.appDataLocations) > 1 {
			rows = append(rows, tuiRow{
				kind:       rowAppData,
				label:      "  App data",
				value:      t.effectiveStorageBase(),
				selectable: true,
			})
		}

		ownPorts := t.ownPortsWhenUnpublished()
		hidePortFields := len(ownPorts) > 0
		for _, v := range optionVars {
			if v.Type == "path" {
				rows = append(rows, t.renderPathRow(v, "  "))
				continue
			}
			if v.Type == "port" && hidePortFields {
				continue
			}
			rows = append(rows, t.renderVarRow(v, "  "))
		}
		if hidePortFields {
			webNet, _, _ := t.webNetworkState()
			var msg string
			if webNet == composepkg.Host {
				msg = fmt.Sprintf("Answers on this host's port %s (nothing published)", strings.Join(ownPorts, ", "))
			} else {
				msg = fmt.Sprintf("Answers on its own port %s on %s (nothing published)", strings.Join(ownPorts, ", "), webNet)
			}
			rows = append(rows, tuiRow{
				kind:       rowInfo,
				label:      "  Ports",
				value:      msg,
				selectable: false,
			})
		}

		rows = append(rows, t.renderNetworkRows()...)

		engInfo := t.currentEngineInfo()
		if engInfo == nil || len(engInfo.RestartPolicies) > 0 {
			rows = append(rows, tuiRow{
				kind:       rowRestart,
				label:      "  Restart",
				value:      t.restart.String(),
				note:       "Space/Left/Right cycles policy; Enter sets on-failure retries",
				selectable: true,
			})
		}

		if engInfo == nil || engInfo.KeepsUpToDate {
			auVal := "[ ] Off (updates wait for you)"
			if t.keepUpToDate {
				auVal = "[x] On (nightly + auto-rollback)"
			}
			rows = append(rows, tuiRow{
				kind:       rowAutoUpdate,
				label:      "  Keep up to date",
				value:      auVal,
				selectable: true,
			})
		}

		advArrow := foldClosed
		if t.showAdvanced {
			advArrow = foldOpen
		}
		rows = append(rows, tuiRow{
			kind:       rowFoldAdvanced,
			label:      "  " + advArrow + " Advanced",
			value:      "engine, custom tag, start after install, TZ/PUID",
			selectable: true,
		})

		if t.showAdvanced {
			if len(t.enabledEngines()) > 1 {
				note := "Fixed once installed"
				warn := false
				if engInfo != nil && engInfo.Warning != "" {
					note = engInfo.Warning
					warn = true
				}
				rows = append(rows, tuiRow{
					kind:       rowEngine,
					label:      "    Engine",
					value:      t.engine,
					note:       note,
					warnNote:   warn,
					selectable: true,
				})
			}

			ctShown := "<none>"
			if strings.TrimSpace(t.customTag) != "" {
				ctShown = strings.TrimSpace(t.customTag)
			}
			rows = append(rows, tuiRow{
				kind:       rowCustomTag,
				label:      "    Custom tag",
				value:      fmt.Sprintf("%s (-> :%s)", ctShown, t.effectiveTag()),
				selectable: true,
			})

			startVal := "[x] On (start containers right away)"
			if t.noStart {
				startVal = "[ ] Off (create only; edit .env or compose first)"
			}
			rows = append(rows, tuiRow{
				kind:       rowStartAfter,
				label:      "    Start after install",
				value:      startVal,
				selectable: true,
			})

			for _, v := range advancedVars {
				if v.Type == "path" {
					rows = append(rows, t.renderPathRow(v, "    "))
				} else {
					rows = append(rows, t.renderVarRow(v, "    "))
				}
			}
		}
	}

	if len(t.capabilities) > 0 {
		box := "[ ]"
		if t.allowCaps {
			box = "[x]"
		}
		rows = append(rows, tuiRow{
			kind:       rowCaps,
			label:      "Capabilities",
			value:      fmt.Sprintf("%s Allow host capabilities: %s", box, strings.Join(t.capabilities, ", ")),
			selectable: true,
		})
	}

	btnLabel := "[ Install ]"
	if t.noStart {
		btnLabel = "[ Create ]"
	}
	block := t.blockReason()
	blockText := ""
	if block != "" {
		blockText = "Blocked: " + block
	}
	rows = append(rows, tuiRow{
		kind:       rowSubmit,
		label:      btnLabel,
		value:      blockText,
		blocked:    block != "",
		selectable: true,
	})

	return rows
}

func (t *installTUI) renderPathRow(v manifest.Var, indent string) tuiRow {
	list := t.paths[v.Name]
	var nonEmpty []string
	for _, p := range list {
		if tp := strings.TrimSpace(p); tp != "" {
			nonEmpty = append(nonEmpty, tp)
		}
	}
	shown := strings.Join(nonEmpty, ", ")
	if shown == "" {
		shown = "<required>"
	}
	var notes []string
	if src := t.defaultedFrom[v.Name]; src != "" {
		notes = append(notes, fmt.Sprintf("Defaults from your %s folder set", src))
	}
	hintParts := []string{"Enter edit (Tab completes)", "+ add"}
	if len(nonEmpty) > 1 {
		hintParts = append(hintParts, "- remove")
	}
	if len(t.folderSets) > 0 {
		hintParts = append(hintParts, "f folder set")
	}
	notes = append(notes, strings.Join(hintParts, ", "))
	lbl := indent + v.Name
	if !v.Optional && indent == "" {
		lbl += " *"
	}
	return tuiRow{
		kind:       rowPath,
		key:        v.Name,
		label:      lbl,
		value:      shown,
		note:       strings.Join(notes, "; "),
		warnNote:   !v.Optional && len(nonEmpty) == 0,
		selectable: true,
	}
}

func (t *installTUI) renderVarRow(v manifest.Var, indent string) tuiRow {
	lbl := indent + v.Name
	if !v.Optional && !v.MadeUp() && !v.IsBool() && indent == "" {
		lbl += " *"
	}
	raw := t.values[v.Name]
	var val string
	var note string
	warn := false

	switch {
	case v.IsBool():
		on, _ := v.BoolValues()
		checked := strings.EqualFold(strings.TrimSpace(raw), on) || strings.EqualFold(strings.TrimSpace(raw), "true")
		if checked {
			val = "[x] on"
		} else {
			val = "[ ] off"
		}
		note = v.Label
	case v.MadeUp():
		if strings.TrimSpace(raw) == "" {
			val = "<made up at install, or type your own>"
		} else {
			val = "********"
		}
		note = v.Label
	case v.Type == "secret":
		if strings.TrimSpace(raw) == "" {
			if v.Optional {
				val = "<optional>"
			} else {
				val = "<required>"
				warn = true
			}
		} else {
			val = "********"
		}
		note = v.Label
	default:
		val = raw
		if strings.TrimSpace(val) == "" {
			if v.Optional {
				val = "<optional>"
			} else {
				val = "<required>"
				warn = true
			}
		}
		if pn := t.portNotes[v.Name]; pn != "" {
			note = pn
			warn = true
		} else if v.Type == "public_url" {
			if prob := publicURLProblem(raw, v.NeedsDomain); prob != "" {
				note = prob
				warn = true
			} else if v.NeedsDomain && t.namedURL() == "" && strings.TrimSpace(raw) == "" {
				note = fmt.Sprintf("%s needs an https:// address with a domain name.", t.title)
				warn = true
			} else if v.Label != "" {
				note = v.Label
			}
		} else if prob := typedVarValidationProblem(v, raw); prob != "" {
			note = prob
			warn = true
		} else if v.Type == "choice" && len(v.Options) > 0 && strings.TrimSpace(raw) != "" && !v.HasOption(strings.TrimSpace(raw)) {
			note = "pick one of " + varChoiceValuesLabel(v)
			warn = true
		} else if v.Label != "" {
			note = v.Label
		}
	}

	return tuiRow{
		kind:       rowVar,
		key:        v.Name,
		label:      lbl,
		value:      val,
		note:       note,
		warnNote:   warn,
		selectable: true,
	}
}

func (t *installTUI) renderNetworkRows() []tuiRow {
	if t.manifest == nil {
		return nil
	}
	var rows []tuiRow
	usesDir := t.usesDirector()
	if t.perServiceNetworking() {
		chosenSvcs := t.manifest.ChosenServices(t.picks)
		for _, svc := range chosenSvcs {
			ifaces := t.interfaces[svc]
			if len(ifaces) == 0 {
				continue
			}
			primary := ifaces[0]
			if len(ifaces) == 1 && primary.Network == manifest.NetworkPrivate && t.manifest.Networking[svc] == manifest.NetworkPrivate {
				rows = append(rows, tuiRow{
					kind:       rowInfo,
					label:      "  Net: " + svc,
					value:      "private (a network of its own, not reachable from your LAN)",
					selectable: false,
				})
				continue
			}
			var valParts []string
			valParts = append(valParts, primary.Network)
			if n := t.findNetwork(primary.Network); n != nil && n.AddressSource != "" && n.AddressSource != "engine" {
				valParts[0] += " (" + n.AddressSource + ")"
			}
			if primary.IP != "" {
				valParts = append(valParts, "ip="+primary.IP)
			}
			if primary.MAC != "" {
				valParts = append(valParts, "mac="+primary.MAC)
			}
			if len(ifaces) > 1 {
				var extra []string
				for _, r := range ifaces[1:] {
					extra = append(extra, r.Network)
				}
				valParts = append(valParts, "+ "+strings.Join(extra, ", "))
			}
			note := "Left/Right network, Enter IP, m MAC, g random MAC"
			warn := false
			if n := t.findNetwork(primary.Network); n != nil {
				if prob := ipv4AddressProblem(primary.IP, n); prob != "" {
					note = prob
					warn = true
				} else if strings.TrimSpace(primary.IP) == "" && (n.AddressSource == "static" || (usesDir && n.AddressSource == "pool")) {
					note = "IP address required on this network (press Enter)"
					warn = true
				}
			}
			rows = append(rows, tuiRow{
				kind:       rowSvcNet,
				key:        svc,
				label:      "  Net: " + svc,
				value:      strings.Join(valParts, " "),
				note:       note,
				warnNote:   warn,
				selectable: true,
			})
		}
		return rows
	}

	shown := t.shownStackNetwork()
	val := shown
	if t.stackIP != "" {
		val += " ip=" + t.stackIP
	}
	if t.stackMAC != "" {
		val += " mac=" + t.stackMAC
	}
	note := "Left/Right network, Enter IP, m MAC, g random MAC"
	warn := false
	if !composepkg.BuiltIn(shown) {
		if n := t.findNetwork(shown); n != nil {
			if prob := ipv4AddressProblem(t.stackIP, n); prob != "" {
				note = prob
				warn = true
			} else if strings.TrimSpace(t.stackIP) == "" && (n.AddressSource == "static" || (usesDir && n.AddressSource == "pool")) {
				note = "IP address required on this network (press Enter)"
				warn = true
			}
		}
	}
	rows = append(rows, tuiRow{
		kind:       rowStackNet,
		label:      "  Network",
		value:      val,
		note:       note,
		warnNote:   warn,
		selectable: true,
	})
	return rows
}

func (t *installTUI) selectableIndices(rows []tuiRow) []int {
	var out []int
	for i, r := range rows {
		if r.selectable {
			out = append(out, i)
		}
	}
	return out
}

func (t *installTUI) clampCursor(rows []tuiRow) {
	sel := t.selectableIndices(rows)
	if len(sel) == 0 {
		t.cursor = 0
		return
	}
	if slices.Contains(sel, t.cursor) {
		return
	}
	for _, idx := range sel {
		if idx >= t.cursor {
			t.cursor = idx
			return
		}
	}
	t.cursor = sel[len(sel)-1]
}

func (t *installTUI) style(code, s string) string {
	if t.noColor || code == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func truncateRunes(s string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxCols {
		return s
	}
	if maxCols <= 1 {
		return string(runes[:maxCols])
	}
	return string(runes[:maxCols-1]) + "~"
}

func (t *installTUI) render(cols, rows int) string {
	if cols < 40 {
		cols = 40
	}
	if rows < 12 {
		rows = 12
	}

	modelRows := t.buildRows()
	t.clampCursor(modelRows)

	var b bytes.Buffer
	if !t.dumbTerm {
		b.WriteString("\x1b[H\x1b[2J")
	}

	nl := "\r\n"
	selMark := "▸ "
	if t.dumbTerm {
		selMark = "> "
	}

	header := truncateRunes(fmt.Sprintf("Install %s  (fjord install %s)", t.title, t.appID), cols-4)
	b.WriteString("  " + t.style("1;36", header) + nl)
	ruleChar := "─"
	if t.dumbTerm {
		ruleChar = "-"
	}
	ruleLen := min(cols-4, 76)
	b.WriteString("  " + t.style("2", strings.Repeat(ruleChar, ruleLen)) + nl)

	type renderedItem struct {
		rowIdx int
		lines  []string
	}
	items := make([]renderedItem, 0, len(modelRows))
	cursorLineStart := 0
	cursorLineEnd := 0
	totalLines := 0

	for idx, r := range modelRows {
		isSel := idx == t.cursor && r.selectable
		if isSel {
			cursorLineStart = totalLines
		}
		var itemLines []string
		prefix := "  "
		if isSel {
			prefix = selMark
		}

		switch r.kind {
		case rowSummary:
			line := truncateRunes(fmt.Sprintf("  %-20s %s", r.label, r.value), cols-2)
			itemLines = append(itemLines, t.style("32", line))
		case rowSubmit:
			itemLines = append(itemLines, "")
			btn := prefix + r.label
			var styledBtn string
			switch {
			case r.blocked && isSel:
				styledBtn = t.style("1;31", btn)
			case r.blocked:
				styledBtn = t.style("31", btn)
			case isSel:
				styledBtn = t.style("1;30;46", btn)
			default:
				styledBtn = t.style("1;32", btn)
			}
			line := styledBtn
			if r.value != "" {
				rem := cols - utf8.RuneCountInString(btn) - 4
				if rem > 4 {
					line += "  " + t.style("33", truncateRunes(r.value, rem))
				}
			}
			itemLines = append(itemLines, "  "+line)
		default:
			rawLine := truncateRunes(fmt.Sprintf("%s%-24s %s", prefix, r.label, r.value), cols-2)
			if isSel {
				itemLines = append(itemLines, "  "+t.style("1;36", rawLine))
			} else if r.kind == rowInfo {
				itemLines = append(itemLines, "  "+t.style("2", rawLine))
			} else {
				itemLines = append(itemLines, "  "+rawLine)
			}
			if isSel && t.dropdown != nil {
				itemLines = append(itemLines, t.renderDropdownLines(cols)...)
			} else if r.note != "" && (isSel || r.warnNote) {
				noteLine := truncateRunes("      "+r.note, cols-2)
				if r.warnNote {
					itemLines = append(itemLines, t.style("33", noteLine))
				} else {
					itemLines = append(itemLines, t.style("2", noteLine))
				}
			}
		}

		items = append(items, renderedItem{rowIdx: idx, lines: itemLines})
		totalLines += len(itemLines)
		if isSel {
			cursorLineEnd = totalLines
		}
	}

	allLines := make([]string, 0, totalLines)
	for _, it := range items {
		allLines = append(allLines, it.lines...)
	}

	reservedBottom := 2
	if t.edit != nil || t.statusNote != "" {
		reservedBottom = 3
	}
	bodyBudget := max(rows-2-reservedBottom, 4)

	if cursorLineStart < t.scrollOffset {
		t.scrollOffset = cursorLineStart
	}
	if cursorLineEnd > t.scrollOffset+bodyBudget {
		t.scrollOffset = cursorLineEnd - bodyBudget
		if cursorLineStart < t.scrollOffset {
			t.scrollOffset = cursorLineStart
		}
	}
	if cursorLineStart+2 > t.scrollOffset+bodyBudget {
		t.scrollOffset = cursorLineStart + 2 - bodyBudget
	}
	if t.scrollOffset > max(0, len(allLines)-bodyBudget) {
		t.scrollOffset = max(0, len(allLines)-bodyBudget)
	}
	if t.scrollOffset < 0 {
		t.scrollOffset = 0
	}

	end := min(len(allLines), t.scrollOffset+bodyBudget)
	visible := allLines[t.scrollOffset:end]
	for i, l := range visible {
		if i == 0 && t.scrollOffset > 0 {
			b.WriteString("  " + t.style("2", "(more above)") + nl)
			continue
		}
		if i == len(visible)-1 && end < len(allLines) {
			b.WriteString("  " + t.style("2", "(more below)") + nl)
			continue
		}
		b.WriteString(l + nl)
	}

	used := 2 + len(visible)
	for used < rows-reservedBottom {
		b.WriteString(nl)
		used++
	}

	if t.edit != nil {
		shownBuf := string(t.edit.buf)
		if t.edit.secret {
			shownBuf = strings.Repeat("*", len(t.edit.buf))
		}
		editLine := truncateRunes(fmt.Sprintf("> %s%s_", t.edit.prompt, shownBuf), cols-2)
		b.WriteString("  " + t.style("1;33", editLine) + nl)
		hint := "Enter save · Esc cancel"
		if t.edit.hint != "" {
			hint = t.edit.hint
		}
		b.WriteString("  " + t.style("2", truncateRunes(hint, cols-2)) + nl)
	} else if t.dropdown != nil {
		footer := "Up/Down choose · Enter select · Esc cancel"
		if t.dumbTerm {
			footer = "j/k choose | Enter select | Esc cancel"
		}
		b.WriteString("  " + t.style("2", truncateRunes(footer, cols-2)) + nl)
	} else {
		if t.statusNote != "" {
			b.WriteString("  " + t.style("33", truncateRunes(t.statusNote, cols-2)) + nl)
		}
		footer := "Up/Down move · Enter choose/edit · Space/Left/Right cycle · q/Esc cancel"
		if t.dumbTerm {
			footer = "j/k move | Enter choose/edit | Space/Left/Right cycle | q/Esc cancel"
		}
		b.WriteString("  " + t.style("2", truncateRunes(footer, cols-2)) + nl)
	}

	return b.String()
}

func (t *installTUI) handleKey(ctx context.Context, k tuiKey) (bool, installRequest, error) {
	if k.kind == keyCtrlC {
		return false, installRequest{}, errInstallCancelled
	}

	if t.edit != nil {
		switch k.kind {
		case keyEsc:
			t.edit = nil
			return false, installRequest{}, nil
		case keyEnter:
			ed := t.edit
			t.edit = nil
			val := string(ed.buf)
			if ed.commit != nil {
				ed.commit(val)
			}
			t.syncDerivedState(ctx, false)
			return false, installRequest{}, nil
		case keyBackspace:
			if len(t.edit.buf) > 0 {
				t.edit.buf = t.edit.buf[:len(t.edit.buf)-1]
			}
			t.edit.hint = ""
			return false, installRequest{}, nil
		case keyClearLine:
			t.edit.buf = nil
			t.edit.hint = ""
			return false, installRequest{}, nil
		case keyTab:
			if t.edit.complete != nil {
				comp, hint := t.edit.complete(string(t.edit.buf))
				t.edit.buf = []rune(comp)
				t.edit.hint = hint
			}
			return false, installRequest{}, nil
		case keyRune:
			t.edit.buf = append(t.edit.buf, k.ch)
			t.edit.hint = ""
			return false, installRequest{}, nil
		default:
			return false, installRequest{}, nil
		}
	}

	if t.dropdown != nil {
		dd := t.dropdown
		switch {
		case k.kind == keyEsc || (k.kind == keyRune && k.ch == 'q'):
			t.dropdown = nil
			return false, installRequest{}, nil
		case k.kind == keyDown || (k.kind == keyRune && k.ch == 'j'):
			if len(dd.options) > 0 {
				dd.cursor = (dd.cursor + 1) % len(dd.options)
			}
			return false, installRequest{}, nil
		case k.kind == keyUp || (k.kind == keyRune && k.ch == 'k'):
			if len(dd.options) > 0 {
				dd.cursor = (dd.cursor - 1 + len(dd.options)) % len(dd.options)
			}
			return false, installRequest{}, nil
		case k.kind == keyEnter || (k.kind == keyRune && k.ch == ' '):
			t.dropdown = nil
			if dd.cursor >= 0 && dd.cursor < len(dd.options) && dd.onSelect != nil {
				dd.onSelect(ctx, dd.options[dd.cursor].value)
			}
			return false, installRequest{}, nil
		default:
			return false, installRequest{}, nil
		}
	}

	t.statusNote = ""
	rows := t.buildRows()
	t.clampCursor(rows)
	sel := t.selectableIndices(rows)

	if k.kind == keyEsc || (k.kind == keyRune && k.ch == 'q') {
		return false, installRequest{}, errInstallCancelled
	}
	if k.kind == keyDown || (k.kind == keyRune && k.ch == 'j') {
		if len(sel) > 0 {
			pos := slices.Index(sel, t.cursor)
			t.cursor = sel[(pos+1)%len(sel)]
		}
		return false, installRequest{}, nil
	}
	if k.kind == keyUp || (k.kind == keyRune && k.ch == 'k') {
		if len(sel) > 0 {
			pos := slices.Index(sel, t.cursor)
			t.cursor = sel[(pos-1+len(sel))%len(sel)]
		}
		return false, installRequest{}, nil
	}

	if t.cursor < 0 || t.cursor >= len(rows) {
		return false, installRequest{}, nil
	}
	r := rows[t.cursor]
	isToggleOrCycle := k.kind == keyLeft || k.kind == keyRight || (k.kind == keyRune && k.ch == ' ')
	step := 1
	if k.kind == keyLeft {
		step = -1
	}

	switch r.kind {
	case rowFoldOptions:
		if k.kind == keyEnter || isToggleOrCycle {
			t.showOptions = !t.showOptions
			if t.showOptions {
				t.loadRegistryVersions(ctx)
			}
		}

	case rowFoldAdvanced:
		if k.kind == keyEnter || isToggleOrCycle {
			t.showAdvanced = !t.showAdvanced
		}

	case rowName:
		if k.kind == keyEnter {
			t.startEdit("Name: ", t.name, false, nil, func(val string) {
				trimmed := strings.TrimSpace(val)
				if trimmed != "" {
					t.name = trimmed
					t.touchedName = true
				}
			})
		}

	case rowKeptData:
		if k.kind == keyEnter || isToggleOrCycle {
			t.freshData = !t.freshData
			t.touchedFreshData = true
			t.syncDerivedState(ctx, false)
		}

	case rowOpenAt:
		if isToggleOrCycle {
			t.wantName = !t.wantName
			t.wantNameSet = true
			t.syncDerivedState(ctx, false)
		} else if k.kind == keyEnter {
			if !t.wantName {
				t.wantName = true
				t.wantNameSet = true
			}
			t.startEdit("Subdomain: ", t.givenName, false, nil, func(val string) {
				lbl := nameLabel(val)
				if lbl == "" {
					t.wantName = false
					t.wantNameSet = true
				} else {
					t.givenName = lbl
					t.touchedGivenName = true
					t.wantName = true
					t.wantNameSet = true
				}
			})
		}

	case rowChoice:
		if k.kind == keyEnter {
			t.openChoiceDropdown(r.key)
		} else if isToggleOrCycle {
			t.cycleChoice(ctx, r.key, step)
		}

	case rowAsk:
		if t.manifest != nil {
			if ch := findChoiceByID(t.manifest.Choices, r.key); ch != nil {
				pickID := t.picks[ch.ID]
				if pickID == "" {
					pickID = ch.Default
				}
				if opt := ch.Option(pickID); opt != nil {
					for _, a := range opt.Ask {
						if a.Name == r.subKey {
							if len(a.Values) > 0 && k.kind == keyEnter {
								keys := make([]string, 0, len(a.Values))
								for ak := range a.Values {
									keys = append(keys, ak)
								}
								slices.Sort(keys)
								opts := make([]tuiDropdownOption, len(keys))
								for i, ak := range keys {
									lbl := a.Values[ak]
									if lbl == "" || lbl == ak {
										lbl = ak
									} else {
										lbl = fmt.Sprintf("%s (%s)", ak, lbl)
									}
									opts[i] = tuiDropdownOption{value: ak, label: lbl}
								}
								aName := a.Name
								t.openDropdown(t.values[aName], opts, func(ctx context.Context, val string) {
									t.values[aName] = val
									t.touchedVars[aName] = true
									t.syncDerivedState(ctx, false)
								})
							} else if len(a.Values) > 0 && isToggleOrCycle {
								keys := make([]string, 0, len(a.Values))
								for ak := range a.Values {
									keys = append(keys, ak)
								}
								slices.Sort(keys)
								curIdx := max(0, slices.Index(keys, t.values[a.Name]))
								nextIdx := (curIdx + step + len(keys)) % len(keys)
								t.values[a.Name] = keys[nextIdx]
								t.touchedVars[a.Name] = true
								t.syncDerivedState(ctx, false)
							} else if k.kind == keyEnter {
								aName := a.Name
								isSec := a.Type == "secret"
								t.startEdit(aName+": ", t.values[aName], isSec, nil, func(val string) {
									t.values[aName] = val
									t.touchedVars[aName] = true
								})
							}
							break
						}
					}
				}
			}
		}

	case rowRepo:
		if k.kind == keyEnter && len(t.sources) > 1 {
			opts := make([]tuiDropdownOption, len(t.sources))
			for i, src := range t.sources {
				lbl := src.catalogName
				if lbl == "" {
					lbl = src.catalogID
				}
				opts[i] = tuiDropdownOption{value: src.catalogID, label: lbl}
			}
			t.openDropdown(t.catalogID, opts, func(ctx context.Context, val string) {
				for i, src := range t.sources {
					if src.catalogID == val {
						t.srcIdx = i
						t.catalogID = src.catalogID
						if src.title != "" {
							t.title = src.title
						}
						t.touchedCatalog = true
						if err := t.replan(ctx, true); err != nil {
							t.statusNote = err.Error()
						}
						break
					}
				}
			})
		} else if isToggleOrCycle && len(t.sources) > 1 {
			t.srcIdx = (t.srcIdx + step + len(t.sources)) % len(t.sources)
			t.catalogID = t.sources[t.srcIdx].catalogID
			if t.sources[t.srcIdx].title != "" {
				t.title = t.sources[t.srcIdx].title
			}
			t.touchedCatalog = true
			if err := t.replan(ctx, true); err != nil {
				t.statusNote = err.Error()
			}
		}

	case rowTrain:
		trains := t.trainIDs()
		if k.kind == keyEnter && len(trains) > 1 {
			opts := make([]tuiDropdownOption, len(trains))
			for i, tr := range trains {
				opts[i] = tuiDropdownOption{value: tr, label: tr}
			}
			t.openDropdown(t.train, opts, func(ctx context.Context, val string) {
				t.train = val
				t.versionPin = ""
				t.touchedTag = true
				t.syncTagVariables()
				t.refreshEnrichment(ctx)
				t.syncDerivedState(ctx, false)
			})
		} else if isToggleOrCycle && len(trains) > 1 {
			curIdx := max(0, slices.Index(trains, t.train))
			t.train = trains[(curIdx+step+len(trains))%len(trains)]
			t.versionPin = ""
			t.touchedTag = true
			t.syncTagVariables()
			t.refreshEnrichment(ctx)
			t.syncDerivedState(ctx, false)
		}

	case rowPin:
		pins := t.pinChoices()
		if k.kind == keyEnter && len(pins) > 1 {
			opts := make([]tuiDropdownOption, len(pins))
			for i, p := range pins {
				if p.Tag == "" {
					lbl := "Keep up to date"
					if t.rollingVersion != "" {
						lbl = fmt.Sprintf("Keep up to date (now %s)", t.rollingVersion)
					}
					opts[i] = tuiDropdownOption{value: "", label: lbl}
				} else {
					lbl := p.Version
					if lbl == "" {
						lbl = p.Tag
					} else if p.Tag != lbl {
						lbl = fmt.Sprintf("%s (%s)", lbl, p.Tag)
					}
					opts[i] = tuiDropdownOption{value: p.Tag, label: lbl}
				}
			}
			t.openDropdown(t.versionPin, opts, func(ctx context.Context, val string) {
				t.versionPin = val
				t.touchedTag = true
				t.syncTagVariables()
				t.refreshEnrichment(ctx)
				t.syncDerivedState(ctx, false)
			})
		} else if isToggleOrCycle && len(pins) > 1 {
			curIdx := 0
			for i, p := range pins {
				if p.Tag == t.versionPin {
					curIdx = i
					break
				}
			}
			next := pins[(curIdx+step+len(pins))%len(pins)]
			t.versionPin = next.Tag
			t.touchedTag = true
			t.syncTagVariables()
			t.refreshEnrichment(ctx)
			t.syncDerivedState(ctx, false)
		}

	case rowAppData:
		if k.kind == keyEnter && len(t.appDataLocations) > 1 {
			opts := make([]tuiDropdownOption, len(t.appDataLocations))
			for i, loc := range t.appDataLocations {
				opts[i] = tuiDropdownOption{value: loc, label: loc}
			}
			t.openDropdown(t.effectiveStorageBase(), opts, func(ctx context.Context, val string) {
				t.appData = val
				t.touchedAppData = true
				if err := t.replan(ctx, false); err != nil {
					t.statusNote = err.Error()
				}
			})
		} else if isToggleOrCycle && len(t.appDataLocations) > 1 {
			curIdx := max(0, slices.Index(t.appDataLocations, t.effectiveStorageBase()))
			t.appData = t.appDataLocations[(curIdx+step+len(t.appDataLocations))%len(t.appDataLocations)]
			t.touchedAppData = true
			if err := t.replan(ctx, false); err != nil {
				t.statusNote = err.Error()
			}
		}

	case rowPath:
		t.handlePathKey(ctx, r.key, k)

	case rowVar:
		if t.manifest != nil {
			if v, ok := findManifestVar(t.manifest, r.key); ok {
				t.handleVarKey(ctx, v, k, isToggleOrCycle, step)
			}
		}

	case rowSvcNet:
		t.handleSvcNetKey(ctx, r.key, k, isToggleOrCycle, step)

	case rowStackNet:
		t.handleStackNetKey(ctx, k, isToggleOrCycle, step)

	case rowRestart:
		t.handleRestartKey(ctx, k, isToggleOrCycle, step)

	case rowAutoUpdate:
		if k.kind == keyEnter || isToggleOrCycle {
			t.keepUpToDate = !t.keepUpToDate
			t.touchedAutoUpdate = true
		}

	case rowEngine:
		avail := t.enabledEngines()
		if k.kind == keyEnter && len(avail) > 1 {
			opts := make([]tuiDropdownOption, len(avail))
			for i, e := range avail {
				opts[i] = tuiDropdownOption{value: e.Name, label: e.Name}
			}
			t.openDropdown(t.engine, opts, func(ctx context.Context, val string) {
				t.engine = val
				t.touchedEngine = true
				t.loadNetworksForEngine(ctx)
				if err := t.replan(ctx, false); err != nil {
					t.statusNote = err.Error()
				}
			})
		} else if isToggleOrCycle && len(avail) > 1 {
			curIdx := 0
			for i, e := range avail {
				if e.Name == t.engine {
					curIdx = i
					break
				}
			}
			t.engine = avail[(curIdx+step+len(avail))%len(avail)].Name
			t.touchedEngine = true
			t.loadNetworksForEngine(ctx)
			if err := t.replan(ctx, false); err != nil {
				t.statusNote = err.Error()
			}
		}

	case rowCustomTag:
		if k.kind == keyEnter {
			t.startEdit("Custom tag (blank clears): ", t.customTag, false, nil, func(val string) {
				t.customTag = strings.TrimSpace(val)
				t.touchedTag = true
				t.syncTagVariables()
				t.refreshEnrichment(ctx)
			})
		}

	case rowStartAfter:
		if k.kind == keyEnter || isToggleOrCycle {
			t.noStart = !t.noStart
			t.touchedNoStart = true
		}

	case rowCaps:
		if k.kind == keyEnter || isToggleOrCycle {
			t.allowCaps = !t.allowCaps
		}

	case rowSubmit:
		if k.kind == keyEnter {
			if reason := t.blockReason(); reason != "" {
				t.statusNote = "Blocked: " + reason
				return false, installRequest{}, nil
			}
			return true, t.buildInstallRequest(), nil
		}
	}

	return false, installRequest{}, nil
}

func (t *installTUI) startEdit(prompt, current string, secret bool, complete func(string) (string, string), commit func(string)) {
	t.edit = &inlineEditState{
		prompt:   prompt,
		buf:      []rune(current),
		secret:   secret,
		complete: complete,
		commit:   commit,
	}
}

func (t *installTUI) openDropdown(current string, options []tuiDropdownOption, onSelect func(context.Context, string)) {
	if len(options) == 0 {
		return
	}
	curIdx := 0
	for i, o := range options {
		if o.value == current {
			curIdx = i
			break
		}
	}
	t.dropdown = &tuiDropdownState{
		options:  options,
		cursor:   curIdx,
		current:  current,
		onSelect: onSelect,
	}
}

func (t *installTUI) renderDropdownLines(cols int) []string {
	dd := t.dropdown
	if dd == nil || len(dd.options) == 0 {
		return nil
	}
	const maxVisible = 8
	total := len(dd.options)
	start := 0
	end := total
	if total > maxVisible {
		start = dd.cursor - maxVisible/2
		if start < 0 {
			start = 0
		}
		if start+maxVisible > total {
			start = total - maxVisible
		}
		end = start + maxVisible
	}

	indent := strings.Repeat(" ", 27)
	if cols < 56 {
		indent = "    "
	}
	maxInner := max(cols-len(indent)-4, 16)
	innerWidth := 18
	for _, o := range dd.options {
		w := utf8.RuneCountInString(o.label) + 6
		if w > innerWidth {
			innerWidth = w
		}
	}
	if innerWidth > maxInner {
		innerWidth = maxInner
	}

	tl, tr, bl, br, h, v := "┌", "┐", "└", "┘", "─", "│"
	selMark, curMark := "▸ ", " ✓"
	if t.dumbTerm {
		tl, tr, bl, br, h, v = "+", "+", "+", "+", "-", "|"
		selMark, curMark = "> ", " *"
	}

	lines := make([]string, 0, (end-start)+4)
	lines = append(lines, indent+t.style("2", tl+strings.Repeat(h, innerWidth)+tr))
	if start > 0 {
		more := padRightRunes("  (more above)", innerWidth)
		lines = append(lines, indent+t.style("2", v+more+v))
	}
	for i := start; i < end; i++ {
		opt := dd.options[i]
		mark := "  "
		if i == dd.cursor {
			mark = selMark
		}
		suffix := ""
		if opt.value == dd.current {
			suffix = curMark
		}
		availLabel := max(innerWidth-utf8.RuneCountInString(mark)-utf8.RuneCountInString(suffix)-1, 4)
		body := " " + mark + truncateRunes(opt.label, availLabel) + suffix
		padded := padRightRunes(body, innerWidth)
		if i == dd.cursor {
			lines = append(lines, indent+t.style("2", v)+t.style("1;36", padded)+t.style("2", v))
		} else {
			lines = append(lines, indent+t.style("2", v)+padded+t.style("2", v))
		}
	}
	if end < total {
		more := padRightRunes("  (more below)", innerWidth)
		lines = append(lines, indent+t.style("2", v+more+v))
	}
	lines = append(lines, indent+t.style("2", bl+strings.Repeat(h, innerWidth)+br))
	return lines
}

func padRightRunes(s string, width int) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return truncateRunes(s, width)
	}
	return s + strings.Repeat(" ", width-n)
}

func (t *installTUI) openChoiceDropdown(choiceID string) {
	if t.manifest == nil {
		return
	}
	ch := findChoiceByID(t.manifest.Choices, choiceID)
	if ch == nil || len(ch.Options) == 0 {
		return
	}
	var opts []tuiDropdownOption
	for _, o := range ch.Options {
		if !t.optionUnsupportedOnEngine(o) {
			lbl := o.Label
			if lbl == "" {
				lbl = o.ID
			}
			opts = append(opts, tuiDropdownOption{value: o.ID, label: lbl})
		}
	}
	if len(opts) <= 1 {
		if len(opts) < len(ch.Options) {
			t.statusNote = fmt.Sprintf("Other %s options have no bundle for %s", ch.Label, t.engine)
		}
		return
	}
	cur := t.picks[ch.ID]
	if cur == "" {
		cur = ch.Default
	}
	t.openDropdown(cur, opts, func(ctx context.Context, val string) {
		t.picks[ch.ID] = val
		t.touchedChoices[ch.ID] = true
		if err := t.replan(ctx, false); err != nil {
			t.statusNote = err.Error()
		}
	})
}

func (t *installTUI) cycleChoice(ctx context.Context, choiceID string, step int) {
	if t.manifest == nil {
		return
	}
	ch := findChoiceByID(t.manifest.Choices, choiceID)
	if ch == nil || len(ch.Options) == 0 {
		return
	}
	var allowed []string
	for _, o := range ch.Options {
		if !t.optionUnsupportedOnEngine(o) {
			allowed = append(allowed, o.ID)
		}
	}
	if len(allowed) <= 1 {
		if len(allowed) < len(ch.Options) {
			t.statusNote = fmt.Sprintf("Other %s options have no bundle for %s", ch.Label, t.engine)
		}
		return
	}
	cur := t.picks[ch.ID]
	if cur == "" {
		cur = ch.Default
	}
	curIdx := max(0, slices.Index(allowed, cur))
	nextID := allowed[(curIdx+step+len(allowed))%len(allowed)]
	t.picks[ch.ID] = nextID
	t.touchedChoices[ch.ID] = true
	if err := t.replan(ctx, false); err != nil {
		t.statusNote = err.Error()
	}
}

func (t *installTUI) handleVarKey(ctx context.Context, v manifest.Var, k tuiKey, isToggleOrCycle bool, step int) {
	if v.IsBool() {
		if k.kind == keyEnter || isToggleOrCycle {
			on, off := v.BoolValues()
			cur := strings.TrimSpace(t.values[v.Name])
			checked := strings.EqualFold(cur, on) || strings.EqualFold(cur, "true")
			if checked {
				t.values[v.Name] = off
			} else {
				t.values[v.Name] = on
			}
			t.touchedVars[v.Name] = true
			t.syncDerivedState(ctx, false)
		}
		return
	}
	if v.Type == "choice" && len(v.Options) > 0 && k.kind == keyEnter {
		opts := make([]tuiDropdownOption, len(v.Options))
		for i, o := range v.Options {
			lbl := o.Label
			if lbl == "" {
				lbl = o.Value
			}
			opts[i] = tuiDropdownOption{value: o.Value, label: lbl}
		}
		vName := v.Name
		t.openDropdown(t.values[vName], opts, func(ctx context.Context, val string) {
			t.values[vName] = val
			t.touchedVars[vName] = true
			t.syncDerivedState(ctx, false)
		})
		return
	}
	if v.Type == "choice" && len(v.Options) > 0 && isToggleOrCycle {
		opts := make([]string, len(v.Options))
		for i, o := range v.Options {
			opts[i] = o.Value
		}
		curIdx := max(0, slices.Index(opts, t.values[v.Name]))
		t.values[v.Name] = opts[(curIdx+step+len(opts))%len(opts)]
		t.touchedVars[v.Name] = true
		t.syncDerivedState(ctx, false)
		return
	}
	if k.kind == keyEnter {
		vName := v.Name
		isSec := v.Type == "secret"
		prompt := vName + ": "
		if v.MadeUp() {
			prompt = vName + " (blank = made up at install): "
		}
		t.startEdit(prompt, t.values[vName], isSec, nil, func(val string) {
			t.values[vName] = val
			t.touchedVars[vName] = true
		})
	}
}

func (t *installTUI) handlePathKey(ctx context.Context, varName string, k tuiKey) {
	completeFn := func(cur string) (string, string) {
		return t.completeDirectory(ctx, cur)
	}
	switch {
	case k.kind == keyEnter:
		joined := strings.Join(t.paths[varName], ", ")
		t.startEdit(varName+" (Tab completes): ", joined, false, completeFn, func(val string) {
			var list []string
			for _, part := range strings.Split(val, ",") {
				if tp := strings.TrimSpace(part); tp != "" {
					list = append(list, tp)
				}
			}
			if len(list) > 0 {
				t.paths[varName] = list
				t.values[varName] = list[0]
				t.touchedVars[varName] = true
				delete(t.defaultedFrom, varName)
			}
		})
	case k.kind == keyRune && k.ch == '+':
		t.startEdit("Add folder to "+varName+": ", "", false, completeFn, func(val string) {
			tp := strings.TrimSpace(val)
			if tp == "" {
				return
			}
			t.paths[varName] = append(t.paths[varName], tp)
			if len(t.paths[varName]) == 1 {
				t.values[varName] = tp
			}
			t.touchedVars[varName] = true
			delete(t.defaultedFrom, varName)
		})
	case k.kind == keyRune && k.ch == '-':
		if len(t.paths[varName]) > 1 {
			t.paths[varName] = t.paths[varName][:len(t.paths[varName])-1]
			t.values[varName] = t.paths[varName][0]
			t.touchedVars[varName] = true
			delete(t.defaultedFrom, varName)
			t.syncDerivedState(ctx, false)
		}
	case k.kind == keyRune && k.ch == 'f':
		if len(t.folderSets) == 0 {
			t.statusNote = "No folder sets configured in Settings"
			return
		}
		curJoined := strings.Join(t.paths[varName], "\x00")
		pickIdx := 0
		for i, fs := range t.folderSets {
			if strings.Join(fs.Folders, "\x00") == curJoined {
				pickIdx = (i + 1) % len(t.folderSets)
				break
			}
		}
		fs := t.folderSets[pickIdx]
		if len(fs.Folders) > 0 {
			t.paths[varName] = slices.Clone(fs.Folders)
			t.values[varName] = fs.Folders[0]
			t.touchedVars[varName] = true
			t.defaultedFrom[varName] = fs.Name
			t.syncDerivedState(ctx, false)
		}
	}
}

func (t *installTUI) completeDirectory(ctx context.Context, raw string) (string, string) {
	prefixPart := raw
	leadParts := ""
	if idx := strings.LastIndex(raw, ","); idx >= 0 {
		leadParts = raw[:idx+1] + " "
		prefixPart = strings.TrimSpace(raw[idx+1:])
	}
	if !strings.HasPrefix(prefixPart, "/") {
		return raw, "Start an absolute path with / to complete folders"
	}

	var dir, basePrefix string
	if strings.HasSuffix(prefixPart, "/") {
		dir = filepath.Clean(prefixPart)
		basePrefix = ""
	} else {
		dir = filepath.Dir(prefixPart)
		basePrefix = filepath.Base(prefixPart)
	}

	var names []string
	bctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var browseResp struct {
		Path    string        `json:"path"`
		Entries []browseEntry `json:"entries"`
	}
	if err := t.client.doJSON(bctx, http.MethodGet, "/api/browse?path="+url.QueryEscape(dir), nil, &browseResp); err == nil && filepath.Clean(browseResp.Path) == filepath.Clean(dir) {
		for _, e := range browseResp.Entries {
			if e.IsDir && strings.HasPrefix(e.Name, basePrefix) {
				names = append(names, e.Name)
			}
		}
	} else if t.client.baseURL == "http://localhost" {
		if items, err := os.ReadDir(dir); err == nil {
			for _, it := range items {
				if it.IsDir() && strings.HasPrefix(it.Name(), basePrefix) {
					names = append(names, it.Name())
				}
			}
		}
	}
	slices.Sort(names)

	if len(names) == 0 {
		return raw, "No matching folders under " + dir
	}
	if len(names) == 1 {
		full := filepath.Join(dir, names[0]) + "/"
		return leadParts + full, ""
	}
	lcp := longestCommonPrefix(names)
	full := filepath.Join(dir, lcp)
	shown := names
	if len(shown) > 6 {
		shown = shown[:6]
	}
	return leadParts + full, "Matches: " + strings.Join(shown, "  ")
}

func longestCommonPrefix(strs []string) string {
	if len(strs) == 0 {
		return ""
	}
	p := strs[0]
	for _, s := range strs[1:] {
		i := 0
		for i < len(p) && i < len(s) && p[i] == s[i] {
			i++
		}
		p = p[:i]
	}
	return p
}

func (t *installTUI) selectableNetworkNames(allowPrivate bool) []string {
	out := []string{composepkg.Bridge}
	for _, n := range joinableNetworks(t.networks) {
		if !slices.Contains(out, n.Name) {
			out = append(out, n.Name)
		}
	}
	if allowPrivate {
		out = append(out, manifest.NetworkPrivate)
	}
	out = append(out, composepkg.Host, composepkg.None)
	return out
}

func (t *installTUI) handleSvcNetKey(ctx context.Context, svc string, k tuiKey, isToggleOrCycle bool, step int) {
	rows := t.interfaces[svc]
	if len(rows) == 0 {
		return
	}
	multiSvc := t.manifest != nil && len(t.manifest.ChosenServices(t.picks)) > 1
	switch {
	case isToggleOrCycle:
		choices := t.selectableNetworkNames(multiSvc)
		curIdx := max(0, slices.Index(choices, rows[0].Network))
		nextNet := choices[(curIdx+step+len(choices))%len(choices)]
		if nextNet == composepkg.Host || nextNet == composepkg.None || nextNet == manifest.NetworkPrivate {
			t.interfaces[svc] = []planIface{{Network: nextNet}}
		} else if composepkg.BuiltIn(nextNet) {
			t.interfaces[svc] = []planIface{{Network: nextNet}}
		} else if multiSvc && t.anyPrivateInPlan(svc) {
			t.interfaces[svc] = []planIface{
				{Network: nextNet},
				{Network: manifest.NetworkPrivate},
			}
		} else {
			t.interfaces[svc] = []planIface{{Network: nextNet}}
		}
		t.touchedNet = true
		t.syncDerivedState(ctx, false)

	case k.kind == keyEnter:
		choices := t.selectableNetworkNames(multiSvc)
		opts := make([]tuiDropdownOption, 0, len(choices)+1)
		for _, ch := range choices {
			opts = append(opts, tuiDropdownOption{value: ch, label: ch})
		}
		isLAN := !composepkg.BuiltIn(rows[0].Network) && rows[0].Network != manifest.NetworkPrivate
		if isLAN {
			opts = append(opts, tuiDropdownOption{value: "__edit_ip__", label: "Set static IP..."})
		}
		t.openDropdown(rows[0].Network, opts, func(ctx context.Context, val string) {
			if val == "__edit_ip__" {
				cur := t.interfaces[svc]
				if len(cur) == 0 {
					return
				}
				t.startEdit(fmt.Sprintf("Static IP for %s on %s (blank=auto): ", svc, cur[0].Network), cur[0].IP, false, nil, func(ipVal string) {
					cur := t.interfaces[svc]
					if len(cur) > 0 {
						ipStr := strings.TrimSpace(ipVal)
						if strings.Contains(ipStr, "/") {
							if parsed, _, err := net.ParseCIDR(ipStr); err == nil && parsed.To4() != nil {
								ipStr = parsed.String()
							}
						}
						cur[0].IP = ipStr
						t.interfaces[svc] = cur
						t.touchedNet = true
					}
				})
				return
			}
			if val == composepkg.Host || val == composepkg.None || val == manifest.NetworkPrivate || composepkg.BuiltIn(val) {
				t.interfaces[svc] = []planIface{{Network: val}}
			} else if multiSvc && t.anyPrivateInPlan(svc) {
				t.interfaces[svc] = []planIface{
					{Network: val},
					{Network: manifest.NetworkPrivate},
				}
			} else {
				t.interfaces[svc] = []planIface{{Network: val}}
			}
			t.touchedNet = true
			t.syncDerivedState(ctx, false)
		})

	case k.kind == keyRune && k.ch == 'i':
		if composepkg.BuiltIn(rows[0].Network) || rows[0].Network == manifest.NetworkPrivate {
			t.statusNote = fmt.Sprintf("%s takes no static IP; switch to a LAN network first", rows[0].Network)
			return
		}
		t.startEdit(fmt.Sprintf("Static IP for %s on %s (blank=auto): ", svc, rows[0].Network), rows[0].IP, false, nil, func(val string) {
			cur := t.interfaces[svc]
			if len(cur) > 0 {
				ipStr := strings.TrimSpace(val)
				if strings.Contains(ipStr, "/") {
					if parsed, _, err := net.ParseCIDR(ipStr); err == nil && parsed.To4() != nil {
						ipStr = parsed.String()
					}
				}
				cur[0].IP = ipStr
				t.interfaces[svc] = cur
				t.touchedNet = true
			}
		})

	case k.kind == keyRune && k.ch == 'm':
		if composepkg.BuiltIn(rows[0].Network) || rows[0].Network == manifest.NetworkPrivate {
			t.statusNote = fmt.Sprintf("%s takes no pinned MAC", rows[0].Network)
			return
		}
		t.startEdit(fmt.Sprintf("MAC for %s on %s (blank=auto): ", svc, rows[0].Network), rows[0].MAC, false, nil, func(val string) {
			cur := t.interfaces[svc]
			if len(cur) > 0 {
				cur[0].MAC = strings.TrimSpace(val)
				t.interfaces[svc] = cur
				t.touchedNet = true
			}
		})

	case k.kind == keyRune && k.ch == 'g':
		if composepkg.BuiltIn(rows[0].Network) || rows[0].Network == manifest.NetworkPrivate {
			t.statusNote = fmt.Sprintf("%s takes no pinned MAC", rows[0].Network)
			return
		}
		if strings.TrimSpace(rows[0].MAC) != "" {
			t.statusNote = "Clear MAC first (press m) before generating a new one"
			return
		}
		rows[0].MAC = generateLocalMAC()
		t.interfaces[svc] = rows
		t.touchedNet = true
	}
}

func (t *installTUI) anyPrivateInPlan(excludeSvc string) bool {
	if t.manifest == nil {
		return false
	}
	for _, svc := range t.manifest.ChosenServices(t.picks) {
		if svc == excludeSvc {
			continue
		}
		for _, r := range t.interfaces[svc] {
			if r.Network == manifest.NetworkPrivate {
				return true
			}
		}
	}
	return false
}

func (t *installTUI) handleStackNetKey(ctx context.Context, k tuiKey, isToggleOrCycle bool, step int) {
	shown := t.shownStackNetwork()
	switch {
	case isToggleOrCycle:
		choices := t.selectableNetworkNames(false)
		curIdx := max(0, slices.Index(choices, shown))
		nextNet := choices[(curIdx+step+len(choices))%len(choices)]
		t.stackNet = nextNet
		t.stackIP = ""
		if composepkg.BuiltIn(nextNet) {
			t.stackMAC = ""
		}
		t.touchedNet = true
		t.syncDerivedState(ctx, false)

	case k.kind == keyEnter:
		choices := t.selectableNetworkNames(false)
		opts := make([]tuiDropdownOption, 0, len(choices)+1)
		for _, ch := range choices {
			opts = append(opts, tuiDropdownOption{value: ch, label: ch})
		}
		if !composepkg.BuiltIn(shown) {
			opts = append(opts, tuiDropdownOption{value: "__edit_ip__", label: "Set static IP..."})
		}
		t.openDropdown(shown, opts, func(ctx context.Context, val string) {
			if val == "__edit_ip__" {
				t.startEdit("Static IP on "+shown+" (blank=auto): ", t.stackIP, false, nil, func(ipVal string) {
					ipStr := strings.TrimSpace(ipVal)
					if strings.Contains(ipStr, "/") {
						if parsed, _, err := net.ParseCIDR(ipStr); err == nil && parsed.To4() != nil {
							ipStr = parsed.String()
						}
					}
					t.stackIP = ipStr
					t.touchedNet = true
				})
				return
			}
			t.stackNet = val
			t.stackIP = ""
			if composepkg.BuiltIn(val) {
				t.stackMAC = ""
			}
			t.touchedNet = true
			t.syncDerivedState(ctx, false)
		})

	case k.kind == keyRune && k.ch == 'i':
		if composepkg.BuiltIn(shown) {
			t.statusNote = fmt.Sprintf("%s takes no static IP; switch to a LAN network first", shown)
			return
		}
		t.startEdit("Static IP on "+shown+" (blank=auto): ", t.stackIP, false, nil, func(val string) {
			ipStr := strings.TrimSpace(val)
			if strings.Contains(ipStr, "/") {
				if parsed, _, err := net.ParseCIDR(ipStr); err == nil && parsed.To4() != nil {
					ipStr = parsed.String()
				}
			}
			t.stackIP = ipStr
			t.touchedNet = true
		})

	case k.kind == keyRune && k.ch == 'm':
		if composepkg.BuiltIn(shown) {
			t.statusNote = fmt.Sprintf("%s takes no pinned MAC", shown)
			return
		}
		t.startEdit("MAC on "+shown+" (blank=auto): ", t.stackMAC, false, nil, func(val string) {
			t.stackMAC = strings.TrimSpace(val)
			t.touchedNet = true
		})

	case k.kind == keyRune && k.ch == 'g':
		if composepkg.BuiltIn(shown) {
			t.statusNote = fmt.Sprintf("%s takes no pinned MAC", shown)
			return
		}
		if strings.TrimSpace(t.stackMAC) != "" {
			t.statusNote = "Clear MAC first (press m) before generating a new one"
			return
		}
		t.stackMAC = generateLocalMAC()
		t.touchedNet = true
	}
}

func (t *installTUI) handleRestartKey(_ context.Context, k tuiKey, isToggleOrCycle bool, step int) {
	policies := []string{"unless-stopped", "always", "on-failure", "no"}
	if info := t.currentEngineInfo(); info != nil && len(info.RestartPolicies) > 0 {
		policies = info.RestartPolicies
	}
	if isToggleOrCycle {
		curIdx := max(0, slices.Index(policies, t.restart.Policy))
		nextPol := policies[(curIdx+step+len(policies))%len(policies)]
		retries := 0
		if nextPol == composepkg.RestartOnFailure {
			retries = 5
		}
		t.restart = composepkg.Restart{Policy: nextPol, Retries: retries}
		t.touchedRestart = true
		return
	}
	if k.kind == keyEnter {
		opts := make([]tuiDropdownOption, 0, len(policies)+1)
		for _, pol := range policies {
			opts = append(opts, tuiDropdownOption{value: pol, label: pol})
		}
		if t.restart.Policy == composepkg.RestartOnFailure {
			opts = append(opts, tuiDropdownOption{value: "__edit_retries__", label: "Set max retries..."})
		}
		t.openDropdown(t.restart.Policy, opts, func(_ context.Context, val string) {
			if val == "__edit_retries__" {
				curRetries := strconv.Itoa(max(1, t.restart.Retries))
				t.startEdit("Max on-failure retries: ", curRetries, false, nil, func(rVal string) {
					if n, err := strconv.Atoi(strings.TrimSpace(rVal)); err == nil && n > 0 {
						t.restart.Retries = n
						t.touchedRestart = true
					}
				})
				return
			}
			retries := 0
			if val == composepkg.RestartOnFailure {
				retries = 5
			}
			t.restart = composepkg.Restart{Policy: val, Retries: retries}
			t.touchedRestart = true
		})
	}
}

func (t *installTUI) buildInstallRequest() installRequest {
	vals := maps.Clone(t.values)
	if vals == nil {
		vals = map[string]string{}
	}
	pathLists := map[string][]string{}
	if t.manifest != nil {
		for _, v := range t.manifest.Variables {
			if v.Type != "path" {
				continue
			}
			var cleaned []string
			for _, p := range t.paths[v.Name] {
				if tp := strings.TrimSpace(p); tp != "" {
					cleaned = append(cleaned, tp)
				}
			}
			pathLists[v.Name] = cleaned
			if len(cleaned) > 0 {
				vals[v.Name] = cleaned[0]
			} else {
				vals[v.Name] = ""
			}
		}
	}

	var nets []composepkg.Attachment
	var modes map[string]string
	stackNet := ""
	stackIP := ""
	stackMAC := ""
	if t.perServiceNetworking() && t.manifest != nil {
		chosenSvcs := t.manifest.ChosenServices(t.picks)
		nets, modes = splitPlanInterfaces(t.interfaces, chosenSvcs)
	} else {
		stackNet = t.stackNet
		stackIP = strings.TrimSpace(t.stackIP)
		stackMAC = strings.TrimSpace(t.stackMAC)
	}

	var choicesOut map[string]string
	if len(t.picks) > 0 {
		choicesOut = maps.Clone(t.picks)
	}

	given := ""
	if t.offerName() && t.wantName && t.nameTakenProblem() == "" {
		given = nameLabel(t.givenName)
	}

	var rp *composepkg.Restart
	if info := t.currentEngineInfo(); info == nil || len(info.RestartPolicies) > 0 {
		if t.restart.Policy != "" {
			rCopy := t.restart
			if rCopy.Policy != composepkg.RestartOnFailure {
				rCopy.Retries = 0
			}
			rp = &rCopy
		}
	}

	var keepUp *bool
	if info := t.currentEngineInfo(); info == nil || info.KeepsUpToDate {
		v := t.keepUpToDate
		keepUp = &v
	}

	fresh := false
	if t.findKeptDataCurrent() != nil && t.freshData {
		fresh = true
	}

	var startPtr *bool
	if t.noStart {
		f := false
		startPtr = &f
	}

	return installRequest{
		Name:         strings.TrimSpace(t.name),
		AppID:        t.appID,
		Catalog:      t.catalogID,
		Manifest:     t.manifestRaw,
		Values:       vals,
		Paths:        pathLists,
		AppData:      t.effectiveStorageBase(),
		Tag:          t.effectiveGlobalTag(),
		Engine:       t.engine,
		Network:      stackNet,
		IP:           stackIP,
		MAC:          stackMAC,
		Networks:     nets,
		NetworkModes: modes,
		Choices:      choicesOut,
		GivenName:    given,
		Restart:      rp,
		KeepUpToDate: keepUp,
		FreshData:    fresh,
		Start:        startPtr,
		GPU:          cloneBoolPtr(t.gpu),
	}
}

func cloneBoolPtr(in *bool) *bool {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneGPUPlan(in *gpuPlan) *gpuPlan {
	if in == nil {
		return nil
	}
	cp := *in
	cp.Devices = slices.Clone(in.Devices)
	cp.Services = slices.Clone(in.Services)
	cp.Vendors = slices.Clone(in.Vendors)
	return &cp
}

func clonePathLists(in map[string][]string) map[string][]string {
	if in == nil {
		return map[string][]string{}
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

func clonePlanIfaces(in map[string][]planIface) map[string][]planIface {
	if in == nil {
		return nil
	}
	out := make(map[string][]planIface, len(in))
	for k, v := range in {
		out[k] = slices.Clone(v)
	}
	return out
}

func generateLocalMAC() string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "02:00:00:00:00:01"
	}
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4])
}

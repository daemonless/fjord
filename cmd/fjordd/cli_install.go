package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/daemonless/fjord/pkg/catalog"
	composepkg "github.com/daemonless/fjord/pkg/compose"
	"github.com/daemonless/fjord/pkg/manifest"
)

type kvFlag []string

func (f *kvFlag) String() string { return strings.Join(*f, ",") }
func (f *kvFlag) Set(v string) error {
	if !strings.Contains(v, "=") {
		return fmt.Errorf("expected KEY=VAL, got %q", v)
	}
	*f = append(*f, v)
	return nil
}

type optBoolFlag struct {
	set bool
	val bool
}

func (f *optBoolFlag) String() string { return strconv.FormatBool(f.val) }
func (f *optBoolFlag) Set(s string) error {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	f.set = true
	f.val = b
	return nil
}
func (f *optBoolFlag) IsBoolFlag() bool { return true }

type cliPlanOutput struct {
	AppID           string                 `json:"app_id"`
	Catalog         string                 `json:"catalog,omitempty"`
	Request         installRequest         `json:"request"`
	DefaultedFrom   map[string]string      `json:"defaultedFrom,omitempty"`
	PortNotes       map[string]string      `json:"portNotes,omitempty"`
	Interfaces      map[string][]planIface `json:"interfaces,omitempty"`
	Choices         []cliPlanChoice        `json:"choices,omitempty"`
	Variables       []cliPlanVariable      `json:"variables,omitempty"`
	Capabilities    []string               `json:"capabilities"`
	KeptData        *leftoverDir           `json:"keptData,omitempty"`
	MissingRequires []missingRequire       `json:"missingRequires,omitempty"`
	Missing         []string               `json:"missing"`
	Invalid         []string               `json:"invalid,omitempty"`
}

type cliPlanChoice struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind,omitempty"`
	Label    string          `json:"label,omitempty"`
	Default  string          `json:"default,omitempty"`
	Selected string          `json:"selected"`
	Options  []cliPlanOption `json:"options"`
}

type cliPlanOption struct {
	ID    string       `json:"id"`
	Label string       `json:"label,omitempty"`
	Ask   []cliPlanAsk `json:"ask,omitempty"`
}

type cliPlanAsk struct {
	Name    string `json:"name"`
	Label   string `json:"label,omitempty"`
	Default string `json:"default,omitempty"`
	Type    string `json:"type,omitempty"`
}

type cliPlanVariable struct {
	Name        string   `json:"name"`
	Type        string   `json:"type,omitempty"`
	Label       string   `json:"label,omitempty"`
	Level       string   `json:"level"`
	Required    bool     `json:"required"`
	Optional    bool     `json:"optional,omitempty"`
	Default     string   `json:"default,omitempty"`
	Value       string   `json:"value,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	MadeUp      bool     `json:"madeUp,omitempty"`
	NeedsDomain bool     `json:"needsDomain,omitempty"`
}

type cliTUISeed struct {
	appID             string
	req               installRequest
	plan              installPlan
	manifest          *manifest.Manifest
	picks             map[string]string
	userVars          map[string]bool
	touchedChoices    map[string]bool
	touchedName       bool
	touchedEngine     bool
	touchedCatalog    bool
	touchedAppData    bool
	touchedTag        bool
	rawTagFlag        string
	touchedGivenName  bool
	wantNameSet       bool
	wantName          bool
	touchedNet        bool
	touchedRestart    bool
	touchedAutoUpdate bool
	touchedFreshData  bool
	touchedNoStart    bool
	touchedGPU        bool
	allowCaps         bool
	storageLocs       []string
	storageBase       string
	folderSets        []FolderSet
	keptData          *leftoverDir
	caps              []string
}

func isTTYReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func isTTYWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func (c *cliClient) shouldOpenInstallTUI() bool {
	if c.tuiIO != nil {
		return true
	}
	return isTTYReader(c.stdin) && isTTYWriter(c.stdout)
}

func (c *cliClient) cmdInstall(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	showPlan := fs.Bool("plan", false, "preview the install plan without deploying")
	asJSON := fs.Bool("json", false, "output --plan as JSON")
	yes := fs.Bool("yes", false, "skip confirmation and approve host capabilities")
	yesShort := fs.Bool("y", false, "skip confirmation and approve host capabilities (shorthand)")
	allowCaps := fs.Bool("allow-capabilities", false, "approve requested host capabilities")
	name := fs.String("name", "", "display/stack name")
	eng := fs.String("engine", "", "runtime engine (podman|appjail)")
	catalogID := fs.String("catalog", "", "catalog source id")
	appData := fs.String("app-data", "", "App data root folder")
	tag := fs.String("tag", "", "image tag or train to deploy")
	netName := fs.String("network", "", "network to attach to (or host|bridge|none)")
	ipAddr := fs.String("ip", "", "pinned IPv4 address or CIDR on --network")
	ip6Addr := fs.String("ip6", "", "pinned IPv6 address on --network")
	macAddr := fs.String("mac", "", "pinned MAC address on --network")
	givenName := fs.String("given-name", "", "local DNS name to assign (or 'none' to skip)")
	restartRaw := fs.String("restart", "", "restart policy (unless-stopped|always|no|on-failure[:N])")
	freshData := fs.Bool("fresh-data", false, "set aside leftover data instead of reusing it")
	noStart := fs.Bool("no-start", false, "create and provision the stack without starting containers")
	var autoUpdate optBoolFlag
	fs.Var(&autoUpdate, "auto-update", "keep stack up to date automatically (true|false)")
	var gpuFlag optBoolFlag
	fs.Var(&gpuFlag, "gpu", "use host GPU render node when available (true|false)")
	var sets kvFlag
	var paths kvFlag
	var choices kvFlag
	var svcNets kvFlag
	fs.Var(&sets, "set", "override variable KEY=VAL (repeatable)")
	fs.Var(&paths, "path", "override path variable KEY=DIR (repeatable)")
	fs.Var(&choices, "choice", "select choice ID=OPTION (repeatable)")
	fs.Var(&svcNets, "service-net", "override service network SVC=SPEC (repeatable)")

	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if *asJSON && !*showPlan {
		return errors.New("use --plan --json to inspect the install plan as JSON")
	}
	if len(pos) != 1 {
		return errors.New("usage: fjord install <app> [--plan [--json]] [-y] [--name NAME] [--engine ENGINE] [--set KEY=VAL...] [--path KEY=DIR...] [--choice ID=OPT...] [--service-net SVC=SPEC...] [--no-start]")
	}
	appID := pos[0]

	var parsedRestart *composepkg.Restart
	if *restartRaw != "" {
		rp, err := parseCLIRestart(*restartRaw)
		if err != nil {
			return err
		}
		parsedRestart = &rp
	}

	normIP := strings.TrimSpace(*ipAddr)
	if normIP != "" && strings.Contains(normIP, "/") {
		parsed, _, err := net.ParseCIDR(normIP)
		if err != nil || parsed.To4() == nil {
			return fmt.Errorf("invalid IPv4 address or CIDR %q", *ipAddr)
		}
		normIP = parsed.String()
	}

	baseQ := url.Values{}
	if *eng != "" {
		baseQ.Set("engine", *eng)
	}
	if *catalogID != "" {
		baseQ.Set("catalog", *catalogID)
	}
	if *name != "" {
		baseQ.Set("name", *name)
	}
	if *appData != "" {
		baseQ.Set("appData", *appData)
	}

	touchedChoices := map[string]bool{}
	var plan installPlan
	if len(choices) > 0 {
		for _, ch := range choices {
			id, optID, _ := strings.Cut(ch, "=")
			if strings.TrimSpace(id) == "" || strings.TrimSpace(optID) == "" {
				return fmt.Errorf("invalid --choice %q: expected ID=OPTION", ch)
			}
			touchedChoices[strings.TrimSpace(id)] = true
		}
		var basePlan installPlan
		if err := c.doJSON(ctx, http.MethodGet, appPlanURL(appID, baseQ), nil, &basePlan); err != nil {
			return err
		}
		baseManifest, err := manifest.Parse(basePlan.Manifest)
		if err != nil {
			return err
		}
		targetEng := basePlan.Engine
		if targetEng == "" {
			targetEng = *eng
		}
		usesDirector := c.engineUsesDirectorBundles(ctx, targetEng)
		if err := validateCLIChoices(appID, baseManifest, choices, targetEng, usesDirector); err != nil {
			return err
		}
		for _, ch := range choices {
			baseQ.Add("choice", ch)
		}
	}
	if err := c.doJSON(ctx, http.MethodGet, appPlanURL(appID, baseQ), nil, &plan); err != nil {
		return err
	}

	m, err := manifest.Parse(plan.Manifest)
	if err != nil {
		return err
	}

	req := plan.installRequest
	if gpuFlag.set {
		if gpuFlag.val {
			if plan.GPU == nil {
				return fmt.Errorf("app %s does not declare GPU support", appID)
			}
			if !plan.GPU.Available {
				if plan.GPU.Mismatch != "" {
					return fmt.Errorf("--gpu: %s", plan.GPU.Mismatch)
				}
				return fmt.Errorf("--gpu: no compatible host GPU is available")
			}
		} else if plan.GPU != nil && plan.GPU.Mode == "required" {
			return fmt.Errorf("app %s requires a host GPU", appID)
		}
		v := gpuFlag.val
		req.GPU = &v
	} else if plan.GPU != nil && plan.GPU.Available {
		v := plan.GPU.Enabled
		req.GPU = &v
	}
	if *noStart {
		f := false
		req.Start = &f
	}
	if *catalogID != "" {
		req.Catalog = *catalogID
	}
	if req.Values == nil {
		req.Values = map[string]string{}
	}

	picks := map[string]string{}
	for _, ch := range m.Choices {
		picks[ch.ID] = ch.Default
	}
	for k, v := range req.Choices {
		picks[k] = v
	}
	chosenServices := m.ChosenServices(picks)

	userVars := map[string]bool{}
	pathFlagUsed := map[string]bool{}
	for _, kv := range paths {
		k, dir, _ := strings.Cut(kv, "=")
		v, ok := findManifestVar(m, k)
		if !ok {
			return fmt.Errorf("--path %s: unknown variable %q", k, k)
		}
		if v.Type != "path" {
			return fmt.Errorf("--path %s: %q is type %q, not path", k, k, v.Type)
		}
		userVars[k] = true
		if req.Paths == nil {
			req.Paths = map[string][]string{}
		}
		if !pathFlagUsed[k] {
			req.Paths[k] = []string{dir}
			pathFlagUsed[k] = true
		} else {
			req.Paths[k] = append(req.Paths[k], dir)
		}
		req.Values[k] = req.Paths[k][0]
	}

	for _, kv := range sets {
		k, val, _ := strings.Cut(kv, "=")
		userVars[k] = true
		req.Values[k] = val
		if !pathFlagUsed[k] {
			v, ok := findManifestVar(m, k)
			if (ok && v.Type == "path") || (req.Paths != nil && len(req.Paths[k]) > 0) {
				if req.Paths == nil {
					req.Paths = map[string][]string{}
				}
				req.Paths[k] = []string{val}
			}
		}
	}

	if *tag != "" {
		applyCLITagOverride(c, ctx, appID, *catalogID, m, &req, userVars, *tag)
	}

	wantNameSet := false
	wantNameVal := false
	if *givenName != "" {
		wantNameSet = true
		if *givenName == "none" {
			req.GivenName = ""
			wantNameVal = false
		} else {
			req.GivenName = *givenName
			wantNameVal = true
		}
	}
	if parsedRestart != nil {
		req.Restart = parsedRestart
	}
	if autoUpdate.set {
		val := autoUpdate.val
		req.KeepUpToDate = &val
	}
	if *freshData {
		req.FreshData = true
	}

	touchedNet := false
	if *netName != "" || normIP != "" || *ip6Addr != "" || *macAddr != "" {
		touchedNet = true
		applyInstallCLIOverride(&req, plan.Interfaces, chosenServices, *netName, normIP, *ip6Addr, *macAddr)
	}

	if len(svcNets) > 0 {
		touchedNet = true
		if plan.Interfaces == nil {
			plan.Interfaces = map[string][]planIface{}
			defNet := req.Network
			if defNet == "" {
				if hostNetworkedManifest(plan.Manifest) {
					defNet = composepkg.Host
				} else {
					defNet = composepkg.Bridge
				}
			}
			for _, svc := range chosenServices {
				plan.Interfaces[svc] = []planIface{{Network: defNet}}
			}
		}
		svcNetSeen := map[string]bool{}
		for _, kv := range svcNets {
			svc, spec, _ := strings.Cut(kv, "=")
			svc = strings.TrimSpace(svc)
			spec = strings.TrimSpace(spec)
			if !slices.Contains(chosenServices, svc) {
				return fmt.Errorf("unknown service %q in --service-net (available: %s)", svc, strings.Join(chosenServices, ", "))
			}
			iface, err := parseServiceNetSpec(spec)
			if err != nil {
				return fmt.Errorf("--service-net %s: %w", svc, err)
			}
			if !svcNetSeen[svc] || composepkg.BuiltIn(iface.Network) || iface.Network == manifest.NetworkPrivate {
				plan.Interfaces[svc] = []planIface{iface}
				svcNetSeen[svc] = true
			} else {
				plan.Interfaces[svc] = append(plan.Interfaces[svc], iface)
			}
		}
		req.Networks, req.NetworkModes = splitPlanInterfaces(plan.Interfaces, chosenServices)
		req.Network = ""
	}

	storageLocs, storageBase := c.fetchStorageSettings(ctx, req.AppData)
	folderSets := c.fetchFolderSets(ctx)
	keptData := c.findKeptData(ctx, storageBase, req.Name, appID)

	missing, domainIssues := checkInstallMissing(m, picks, req)
	offHost := computeOffHostServices(plan.Interfaces, req.Network, chosenServices)
	caps := detectHostCapabilities(capabilityCheckInput{
		Compose:          m.Compose(),
		Choices:          m.Choices,
		Picks:            picks,
		Variables:        m.Variables,
		Values:           req.Values,
		Paths:            req.Paths,
		UserVars:         userVars,
		AppDataLocations: storageLocs,
		StorageBase:      storageBase,
		FolderSets:       folderSets,
		OffHost:          offHost,
	})
	if req.GPU != nil && *req.GPU && plan.GPU != nil && plan.GPU.Available {
		caps = append(caps, "Host GPU device access (/dev/dri)")
	}

	if *showPlan {
		if missing == nil {
			missing = []string{}
		}
		if caps == nil {
			caps = []string{}
		}
		out := buildCLIPlanOutput(appID, req, plan, m, picks, caps, keptData, missing, domainIssues)
		if *asJSON {
			enc := json.NewEncoder(c.stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		c.printInstallPlan(out)
		return nil
	}

	if !*yes && !*yesShort && c.shouldOpenInstallTUI() {
		seed := cliTUISeed{
			appID:             appID,
			req:               req,
			plan:              plan,
			manifest:          m,
			picks:             picks,
			userVars:          userVars,
			touchedChoices:    touchedChoices,
			touchedName:       *name != "",
			touchedEngine:     *eng != "",
			touchedCatalog:    *catalogID != "",
			touchedAppData:    *appData != "",
			touchedTag:        *tag != "",
			rawTagFlag:        *tag,
			touchedGivenName:  *givenName != "" && *givenName != "none",
			wantNameSet:       wantNameSet,
			wantName:          wantNameVal,
			touchedNet:        touchedNet,
			touchedRestart:    parsedRestart != nil,
			touchedAutoUpdate: autoUpdate.set,
			touchedFreshData:  *freshData,
			touchedGPU:        gpuFlag.set,
			touchedNoStart:    *noStart,
			allowCaps:         *allowCaps,
			storageLocs:       storageLocs,
			storageBase:       storageBase,
			folderSets:        folderSets,
			keptData:          keptData,
			caps:              caps,
		}
		finalReq, err := c.runInstallTUI(ctx, seed)
		if err != nil {
			return err
		}
		return c.doActionStream(ctx, http.MethodPost, "/api/apps/install", finalReq)
	}

	if len(plan.MissingRequires) > 0 {
		return errors.New(formatMissingRequiresError(plan.MissingRequires))
	}
	unapprovedCaps := len(caps) > 0 && !*yes && !*yesShort && !*allowCaps
	if len(missing) > 0 {
		hints := make([]string, len(missing))
		for i, k := range missing {
			hints[i] = "--set " + k + "=..."
		}
		msg := fmt.Sprintf("missing required settings: %s (pass %s)", strings.Join(missing, ", "), strings.Join(hints, ", "))
		if unapprovedCaps {
			msg += fmt.Sprintf(", host capabilities %s (pass --allow-capabilities or --yes)", strings.Join(caps, ", "))
		}
		return errors.New(msg)
	}
	if len(domainIssues) > 0 {
		return errors.New(strings.Join(domainIssues, "; "))
	}
	if unapprovedCaps {
		return fmt.Errorf("app requests host capabilities: %s (pass --allow-capabilities or --yes)", strings.Join(caps, ", "))
	}

	return c.doActionStream(ctx, http.MethodPost, "/api/apps/install", req)
}

func applyCLITagOverride(c *cliClient, ctx context.Context, appID, catalogID string, m *manifest.Manifest, req *installRequest, userVars map[string]bool, tagVal string) {
	primaryRepo := c.lookupAppImageRepo(ctx, appID, catalogID)
	if m.Class == "stack" {
		req.Tag = ""
		matched := false
		for _, v := range m.Variables {
			if v.Type == "image_tag" && primaryRepo != "" && v.Image == primaryRepo {
				matched = true
				if !userVars[v.Name] {
					req.Values[v.Name] = tagVal
				}
			}
		}
		if !matched {
			for _, v := range m.Variables {
				if v.Type == "image_tag" {
					if !userVars[v.Name] {
						req.Values[v.Name] = tagVal
					}
					break
				}
			}
		}
		return
	}
	req.Tag = tagVal
	if primaryRepo != "" {
		for _, v := range m.Variables {
			if v.Type == "image_tag" && v.Image == primaryRepo && !userVars[v.Name] {
				req.Values[v.Name] = tagVal
			}
		}
	}
}

func appPlanURL(appID string, q url.Values) string {
	p := "/api/apps/" + url.PathEscape(appID) + "/plan"
	if enc := q.Encode(); enc != "" {
		p += "?" + enc
	}
	return p
}

func parseCLIRestart(raw string) (composepkg.Restart, error) {
	trimmed := strings.TrimSpace(raw)
	r, ok := composepkg.ParseRestart(trimmed)
	if !ok {
		return composepkg.Restart{}, fmt.Errorf("invalid restart policy %q (expected unless-stopped, always, no, or on-failure[:N])", raw)
	}
	if r.Policy == composepkg.RestartOnFailure && !strings.Contains(trimmed, ":") {
		r.Retries = 5
	}
	return r, nil
}

func parseServiceNetSpec(spec string) (planIface, error) {
	if spec == "" {
		return planIface{}, errors.New("empty network specification")
	}
	if composepkg.BuiltIn(spec) || spec == manifest.NetworkPrivate {
		return planIface{Network: spec}, nil
	}
	netName, addrPart, hasColon := strings.Cut(spec, ":")
	netName = strings.TrimSpace(netName)
	if netName == "" {
		return planIface{}, fmt.Errorf("missing network name in %q", spec)
	}
	if !hasColon {
		return planIface{Network: netName}, nil
	}
	addrPart = strings.TrimSpace(addrPart)
	if addrPart == "" {
		return planIface{}, fmt.Errorf("empty address after ':' in %q", spec)
	}
	ip4, ip6, hasComma := strings.Cut(addrPart, ",")
	ip4 = strings.TrimSpace(ip4)
	ip6 = strings.TrimSpace(ip6)
	if !hasComma && strings.Contains(ip4, ":") {
		if strings.Contains(ip4, "/") {
			if parsed, _, err := net.ParseCIDR(ip4); err == nil && parsed.To4() == nil {
				ip6 = parsed.String()
				ip4 = ""
			}
		} else if parsed := net.ParseIP(ip4); parsed != nil && parsed.To4() == nil {
			ip6 = ip4
			ip4 = ""
		}
	}
	if ip4 != "" {
		if strings.Contains(ip4, "/") {
			parsed, _, err := net.ParseCIDR(ip4)
			if err != nil || parsed.To4() == nil {
				return planIface{}, fmt.Errorf("invalid IPv4 address %q", ip4)
			}
			ip4 = parsed.String()
		} else {
			parsed := net.ParseIP(ip4)
			if parsed == nil || parsed.To4() == nil {
				return planIface{}, fmt.Errorf("invalid IPv4 address %q", ip4)
			}
		}
	}
	if ip6 != "" {
		if strings.Contains(ip6, "/") {
			parsed, _, err := net.ParseCIDR(ip6)
			if err != nil || parsed.To4() != nil {
				return planIface{}, fmt.Errorf("invalid IPv6 address %q", ip6)
			}
			ip6 = parsed.String()
		} else {
			parsed := net.ParseIP(ip6)
			if parsed == nil || parsed.To4() != nil {
				return planIface{}, fmt.Errorf("invalid IPv6 address %q", ip6)
			}
		}
	}
	return planIface{Network: netName, IP: ip4, IP6: ip6}, nil
}

func findManifestVar(m *manifest.Manifest, name string) (manifest.Var, bool) {
	for _, v := range m.Variables {
		if v.Name == name {
			return v, true
		}
	}
	return manifest.Var{}, false
}

func validateCLIChoices(appID string, m *manifest.Manifest, choices []string, targetEng string, usesDirector bool) error {
	for _, kv := range choices {
		id, optID, _ := strings.Cut(kv, "=")
		var found *manifest.Choice
		validIDs := make([]string, 0, len(m.Choices))
		for i := range m.Choices {
			validIDs = append(validIDs, m.Choices[i].ID)
			if m.Choices[i].ID == id {
				found = &m.Choices[i]
			}
		}
		if found == nil {
			if len(validIDs) == 0 {
				return fmt.Errorf("app %s has no choices (unknown --choice %q)", appID, id)
			}
			return fmt.Errorf("unknown choice %q (valid choices: %s)", id, strings.Join(validIDs, ", "))
		}
		opt := found.Option(optID)
		if opt == nil {
			validOpts := make([]string, 0, len(found.Options))
			for _, o := range found.Options {
				validOpts = append(validOpts, o.ID)
			}
			return fmt.Errorf("choice %q has no option %q (valid options: %s)", id, optID, strings.Join(validOpts, ", "))
		}
		if usesDirector && strings.TrimSpace(opt.Services) != "" && opt.Appjail == nil {
			return fmt.Errorf("choice %q option %q is not supported on %s (no AppJail bundle)", id, optID, targetEng)
		}
	}
	return nil
}

func (c *cliClient) engineUsesDirectorBundles(ctx context.Context, eng string) bool {
	if eng == "" {
		return false
	}
	var resp struct {
		Engines []engineInfo `json:"engines"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/engine", nil, &resp); err == nil {
		for _, e := range resp.Engines {
			if e.Name == eng {
				return e.DirectorBundles
			}
		}
	}
	if d, ok := descriptor(eng); ok && d.DirectorBundles {
		return true
	}
	return eng != "podman"
}

func (c *cliClient) lookupAppImageRepo(ctx context.Context, appID, catalogID string) string {
	var doc struct {
		Apps []struct {
			catalog.Entry
			Catalog string `json:"catalog"`
		} `json:"apps"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/catalog/catalog.json", nil, &doc); err != nil {
		return ""
	}
	for _, a := range doc.Apps {
		if a.ID != appID {
			continue
		}
		if catalogID != "" && a.Catalog != "" && a.Catalog != catalogID {
			continue
		}
		if repo := entryImageRepo(a.Entry); repo != "" {
			return repo
		}
		if a.Image != "" {
			slash := strings.LastIndex(a.Image, "/")
			colon := strings.LastIndex(a.Image, ":")
			if colon > slash {
				return a.Image[:colon]
			}
			return a.Image
		}
	}
	return ""
}

func (c *cliClient) fetchStorageSettings(ctx context.Context, reqAppData string) ([]string, string) {
	var resp struct {
		Locations []string `json:"locations"`
		Base      string   `json:"base"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/settings/storage", nil, &resp); err == nil {
		base := resp.Base
		if reqAppData != "" {
			base = reqAppData
		} else if base == "" && len(resp.Locations) > 0 {
			base = resp.Locations[0]
		}
		locs := resp.Locations
		if len(locs) == 0 && base != "" {
			locs = []string{base}
		}
		return locs, base
	}
	if reqAppData != "" {
		return []string{reqAppData}, reqAppData
	}
	return nil, ""
}

func (c *cliClient) fetchFolderSets(ctx context.Context) []FolderSet {
	var resp struct {
		Sets []FolderSet `json:"sets"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/folder-sets", nil, &resp); err != nil {
		return nil
	}
	return resp.Sets
}

func (c *cliClient) findKeptData(ctx context.Context, base, stackName, appID string) *leftoverDir {
	if base == "" {
		return nil
	}
	slug := storageSlug(stackName, appID)
	if slug == "" {
		return nil
	}
	want := strings.TrimRight(base, "/") + "/" + slug
	var resp leftovers
	if err := c.doJSON(ctx, http.MethodGet, "/api/maintenance/leftovers", nil, &resp); err != nil {
		return nil
	}
	for i := range resp.Folders {
		f := &resp.Folders[i]
		if !f.SetAside && f.Path == want {
			return f
		}
	}
	return nil
}

func choiceOwnedVarNames(choices []manifest.Choice) map[string]bool {
	out := map[string]bool{}
	for _, ch := range choices {
		for _, o := range ch.Options {
			for k := range o.Env {
				out[k] = true
			}
			for k := range o.Defaults {
				out[k] = true
			}
			for _, k := range o.Secrets {
				out[k] = true
			}
			for _, a := range o.Ask {
				out[a.Name] = true
			}
		}
	}
	return out
}

func fjordFilledVarNames(m *manifest.Manifest) map[string]bool {
	out := map[string]bool{}
	if m != nil && m.Names != nil {
		for _, ref := range []string{m.Names.ClientURL, m.Names.ClientID, m.Names.ClientName, m.Names.Key, m.Names.SetupToken} {
			if strings.HasPrefix(ref, "${") && strings.HasSuffix(ref, "}") {
				out[ref[2:len(ref)-1]] = true
			}
		}
	}
	return out
}

func checkInstallMissing(m *manifest.Manifest, picks map[string]string, req installRequest) ([]string, []string) {
	choiceEnvVars := choiceOwnedVarNames(m.Choices)
	fjordFills := fjordFilledVarNames(m)

	var missing []string
	var domainIssues []string
	seenMissing := map[string]bool{}
	addMissing := func(name string) {
		if name != "" && !seenMissing[name] {
			seenMissing[name] = true
			missing = append(missing, name)
		}
	}

	for _, v := range m.Variables {
		if choiceEnvVars[v.Name] || fjordFills[v.Name] {
			continue
		}
		if v.Type == "public_url" && v.NeedsDomain {
			val := strings.TrimSpace(req.Values[v.Name])
			if val == "" {
				if !v.Optional {
					addMissing(v.Name)
				}
				continue
			}
			if prob := needsDomainProblem(val); prob != "" {
				domainIssues = append(domainIssues, fmt.Sprintf("%s: %s (pass --set %s=https://...)", v.Name, prob, v.Name))
			}
			continue
		}
		if v.Optional || v.IsBool() || v.MadeUp() {
			continue
		}
		if v.Type == "path" {
			hasPath := strings.TrimSpace(req.Values[v.Name]) != ""
			if !hasPath {
				for _, p := range req.Paths[v.Name] {
					if strings.TrimSpace(p) != "" {
						hasPath = true
						break
					}
				}
			}
			if !hasPath {
				addMissing(v.Name)
			}
			continue
		}
		if strings.TrimSpace(req.Values[v.Name]) == "" {
			addMissing(v.Name)
		}
	}

	for _, ch := range m.Choices {
		pickID := picks[ch.ID]
		if pickID == "" {
			pickID = ch.Default
		}
		opt := ch.Option(pickID)
		if opt == nil {
			continue
		}
		for _, a := range opt.Ask {
			if strings.TrimSpace(req.Values[a.Name]) == "" {
				addMissing(a.Name)
			}
		}
	}

	return missing, domainIssues
}

func needsDomainProblem(val string) string {
	u, err := url.Parse(val)
	if err != nil {
		return "not a valid address"
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "needs https://"
	}
	host := u.Hostname()
	if host == "" {
		return "needs a domain name"
	}
	if net.ParseIP(host) != nil {
		return "needs a domain name, not an IP address"
	}
	if strings.EqualFold(host, "localhost") || !strings.Contains(host, ".") {
		return "needs a full domain name"
	}
	return ""
}

func publicURLProblem(val string, needsDomain bool) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return ""
	}
	if needsDomain {
		return needsDomainProblem(trimmed)
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "needs an http:// or https:// address"
	}
	return ""
}

func computeOffHostServices(interfaces map[string][]planIface, stackNet string, chosenServices []string) []string {
	if len(interfaces) > 0 && stackNet == "" {
		_, modes := splitPlanInterfaces(interfaces, chosenServices)
		var out []string
		for _, svc := range chosenServices {
			if _, exists := interfaces[svc]; exists && modes[svc] != composepkg.Host {
				out = append(out, svc)
			}
		}
		return out
	}
	if stackNet != "" && stackNet != composepkg.Host {
		return slices.Clone(chosenServices)
	}
	return nil
}

func varLevelOf(v manifest.Var) string {
	if v.Level == "primary" || v.Level == "options" || v.Level == "advanced" {
		return v.Level
	}
	if v.MadeUp() {
		return "options"
	}
	if v.Given && !v.Optional {
		return "primary"
	}
	if !v.Optional && v.Default == "" && v.Type != "path" && v.Type != "zfs_dataset" {
		return "primary"
	}
	if v.Type == "path" || v.Type == "port" || v.Type == "image_tag" {
		return "options"
	}
	return "advanced"
}

func buildCLIPlanOutput(
	appID string,
	req installRequest,
	plan installPlan,
	m *manifest.Manifest,
	picks map[string]string,
	caps []string,
	keptData *leftoverDir,
	missing []string,
	invalid []string,
) cliPlanOutput {
	secretNames := map[string]bool{}
	for _, v := range m.Variables {
		if v.Type == "secret" {
			secretNames[v.Name] = true
		}
	}
	choicesOut := make([]cliPlanChoice, 0, len(m.Choices))
	for _, ch := range m.Choices {
		optsOut := make([]cliPlanOption, 0, len(ch.Options))
		for _, o := range ch.Options {
			asksOut := make([]cliPlanAsk, 0, len(o.Ask))
			for _, a := range o.Ask {
				if a.Type == "secret" {
					secretNames[a.Name] = true
				}
				asksOut = append(asksOut, cliPlanAsk{
					Name:    a.Name,
					Label:   a.Label,
					Default: a.Default,
					Type:    a.Type,
				})
			}
			optsOut = append(optsOut, cliPlanOption{
				ID:    o.ID,
				Label: o.Label,
				Ask:   asksOut,
			})
		}
		sel := picks[ch.ID]
		if sel == "" {
			sel = ch.Default
		}
		choicesOut = append(choicesOut, cliPlanChoice{
			ID:       ch.ID,
			Kind:     ch.Kind,
			Label:    ch.Label,
			Default:  ch.Default,
			Selected: sel,
			Options:  optsOut,
		})
	}

	outReq := req
	if req.Values != nil {
		outReq.Values = make(map[string]string, len(req.Values))
		for k, v := range req.Values {
			if secretNames[k] && v != "" {
				outReq.Values[k] = "<redacted>"
			} else {
				outReq.Values[k] = v
			}
		}
	}

	varsOut := make([]cliPlanVariable, 0, len(m.Variables))
	for _, v := range m.Variables {
		val := req.Values[v.Name]
		if secretNames[v.Name] && val != "" {
			val = "<redacted>"
		}
		var pathList []string
		if v.Type == "path" && len(req.Paths[v.Name]) > 0 {
			pathList = slices.Clone(req.Paths[v.Name])
		}
		varsOut = append(varsOut, cliPlanVariable{
			Name:        v.Name,
			Type:        v.Type,
			Label:       v.Label,
			Level:       varLevelOf(v),
			Required:    !v.Optional,
			Optional:    v.Optional,
			Default:     v.Default,
			Value:       val,
			Paths:       pathList,
			MadeUp:      v.MadeUp(),
			NeedsDomain: v.NeedsDomain,
		})
	}

	return cliPlanOutput{
		AppID:           appID,
		Catalog:         outReq.Catalog,
		Request:         outReq,
		DefaultedFrom:   plan.DefaultedFrom,
		PortNotes:       plan.PortNotes,
		Interfaces:      plan.Interfaces,
		Choices:         choicesOut,
		Variables:       varsOut,
		Capabilities:    caps,
		KeptData:        keptData,
		MissingRequires: plan.MissingRequires,
		Missing:         missing,
		Invalid:         invalid,
	}
}

func (c *cliClient) printInstallPlan(out cliPlanOutput) {
	req := out.Request
	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "App:\t%s\n", out.AppID)
	if out.Catalog != "" {
		fmt.Fprintf(tw, "Catalog:\t%s\n", out.Catalog)
	}
	fmt.Fprintf(tw, "Name:\t%s\n", req.Name)
	fmt.Fprintf(tw, "Engine:\t%s\n", req.Engine)
	if req.AppData != "" {
		fmt.Fprintf(tw, "App data:\t%s\n", req.AppData)
	}
	if req.Tag != "" {
		fmt.Fprintf(tw, "Tag:\t%s\n", req.Tag)
	}
	if req.Restart != nil && req.Restart.Policy != "" {
		fmt.Fprintf(tw, "Restart:\t%s\n", req.Restart.String())
	}
	if req.KeepUpToDate != nil {
		fmt.Fprintf(tw, "Auto-update:\t%t\n", *req.KeepUpToDate)
	}
	if req.Start != nil && !*req.Start {
		fmt.Fprintf(tw, "Start:\tfalse (--no-start)\n")
	}
	if req.GivenName != "" {
		fmt.Fprintf(tw, "Given name:\t%s\n", req.GivenName)
	}
	if out.KeptData != nil {
		note := out.KeptData.Path
		if req.FreshData {
			note += " (fresh-data: will set aside)"
		} else if out.KeptData.Version != "" {
			note += fmt.Sprintf(" (reusing v%s)", out.KeptData.Version)
		}
		fmt.Fprintf(tw, "Kept data:\t%s\n", note)
	}
	tw.Flush()

	if len(out.Choices) > 0 {
		fmt.Fprintln(c.stdout, "\nChoices:")
		ctw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(ctw, "  CHOICE\tSELECTED\tLABEL")
		for _, ch := range out.Choices {
			lbl := ch.Label
			if lbl == "" {
				lbl = ch.ID
			}
			fmt.Fprintf(ctw, "  %s\t%s\t%s\n", ch.ID, ch.Selected, lbl)
		}
		ctw.Flush()
	}

	if len(out.Interfaces) > 0 {
		fmt.Fprintln(c.stdout, "\nNetworking:")
		ntw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(ntw, "  SERVICE\tNETWORK\tADDRESS")
		svcs := make([]string, 0, len(out.Interfaces))
		for svc := range out.Interfaces {
			svcs = append(svcs, svc)
		}
		slices.Sort(svcs)
		for _, svc := range svcs {
			for _, r := range out.Interfaces[svc] {
				var addrs []string
				if r.IP != "" {
					addrs = append(addrs, r.IP)
				}
				if r.IP6 != "" {
					addrs = append(addrs, r.IP6)
				}
				if r.MAC != "" {
					addrs = append(addrs, "mac="+r.MAC)
				}
				addr := "-"
				if len(addrs) > 0 {
					addr = strings.Join(addrs, ", ")
				}
				fmt.Fprintf(ntw, "  %s\t%s\t%s\n", svc, r.Network, addr)
			}
		}
		ntw.Flush()
	} else if req.Network != "" {
		addr := req.Network
		if req.IP != "" {
			addr += " (" + req.IP + ")"
		}
		fmt.Fprintf(c.stdout, "\nNetwork:\t%s\n", addr)
	}

	if len(out.Variables) > 0 {
		fmt.Fprintln(c.stdout, "\nVariables:")
		vtw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(vtw, "  NAME\tLEVEL\tVALUE\tNOTE")
		for _, v := range out.Variables {
			val := v.Value
			if len(v.Paths) > 0 {
				val = strings.Join(v.Paths, ", ")
			} else if val == "" && v.MadeUp {
				val = "<generated>"
			} else if val == "" {
				val = "-"
			}
			var notes []string
			if src := out.DefaultedFrom[v.Name]; src != "" {
				notes = append(notes, "folder set: "+src)
			}
			if pn := out.PortNotes[v.Name]; pn != "" {
				notes = append(notes, pn)
			}
			note := strings.Join(notes, "; ")
			fmt.Fprintf(vtw, "  %s\t%s\t%s\t%s\n", v.Name, v.Level, val, note)
		}
		vtw.Flush()
	}

	if len(out.MissingRequires) > 0 {
		fmt.Fprintln(c.stdout, "\nMissing prerequisites:")
		for _, r := range out.MissingRequires {
			line := fmt.Sprintf("  %s (%s)", r.Name, r.ID)
			if r.Detail != "" {
				line += ": " + singleLine(r.Detail)
			}
			if r.CanInstall {
				line += fmt.Sprintf(" -- run: fjord checks --fix %s", r.ID)
			} else if r.Fix != "" {
				line += " -- fix: " + singleLine(r.Fix)
			}
			fmt.Fprintln(c.stdout, line)
		}
	}
	if len(out.Missing) > 0 {
		fmt.Fprintf(c.stdout, "\nMissing: %s\n", strings.Join(out.Missing, ", "))
	}
	if len(out.Invalid) > 0 {
		fmt.Fprintf(c.stdout, "\nInvalid: %s\n", strings.Join(out.Invalid, "; "))
	}
	if len(out.Capabilities) > 0 {
		fmt.Fprintf(c.stdout, "\nCapabilities: %s\n", strings.Join(out.Capabilities, ", "))
	}
}

// applyInstallCLIOverride applies --network / --ip / --ip6 / --mac overrides to
// the daemon's install plan.
func applyInstallCLIOverride(req *installRequest, planIfaces map[string][]planIface, chosenServices []string, netName, ipAddr, ip6Addr, macAddr string) {
	if composepkg.BuiltIn(netName) {
		req.Network = netName
		req.IP = ""
		req.MAC = ""
		req.Networks = nil
		req.NetworkModes = nil
		for svc := range planIfaces {
			planIfaces[svc] = []planIface{{Network: netName}}
		}
		return
	}
	if len(req.Networks) == 0 && len(req.NetworkModes) == 0 {
		if netName != "" {
			req.Network = netName
		}
		if ipAddr != "" {
			req.IP = ipAddr
		}
		if macAddr != "" {
			req.MAC = macAddr
		}
		if ip6Addr != "" && req.Network != "" {
			req.Networks = []composepkg.Attachment{{
				Network: req.Network,
				IP:      req.IP,
				IP6:     ip6Addr,
				MAC:     req.MAC,
			}}
			req.Network = ""
			req.IP = ""
			req.MAC = ""
		}
		return
	}
	// Per-service plan: update the primary service's first non-private interface
	// (or its single built-in mode row when switching to a named network).
	svcs := chosenServices
	if len(svcs) == 0 {
		for svc := range planIfaces {
			svcs = append(svcs, svc)
		}
		slices.Sort(svcs)
	}
	updated := false
	for _, svc := range svcs {
		rows := planIfaces[svc]
		for i := range rows {
			if rows[i].Network != "private" && !updated {
				if netName != "" {
					rows[i].Network = netName
				}
				if ipAddr != "" {
					rows[i].IP = ipAddr
				}
				if ip6Addr != "" {
					rows[i].IP6 = ip6Addr
				}
				if macAddr != "" {
					rows[i].MAC = macAddr
				}
				planIfaces[svc] = rows
				updated = true
				break
			}
		}
		if updated {
			break
		}
	}
	req.Networks, req.NetworkModes = splitPlanInterfaces(planIfaces, svcs)
	req.Network = ""
}

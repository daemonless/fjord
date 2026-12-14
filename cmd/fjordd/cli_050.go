package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"github.com/daemonless/fjord/pkg/doctor"
	"github.com/daemonless/fjord/pkg/history"
	"github.com/daemonless/fjord/pkg/schema"
)

// errSilent signals a non-zero CLI exit after structured output (such as
// --json validation results) was already written to stdout.
var errSilent = errors.New("")

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (c *cliClient) inputIsTTY() bool {
	if c.isTTY != nil {
		return c.isTTY()
	}
	f, ok := c.stdin.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func (c *cliClient) cmdHistory(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	limit := fs.Int("limit", 100, "maximum number of entries to show")
	asJSON := fs.Bool("json", false, "output JSON")
	fs.Usage = func() {
		fmt.Fprintln(c.stdout, "Usage: fjord history [<stack>] [--limit N] [--json]")
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		fs.SetOutput(c.stderr)
	}
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("usage: fjord history [<stack>] [--limit N] [--json]")
	}
	if *limit < 1 {
		return errors.New("--limit must be at least 1")
	}

	var stackName string
	path := "/api/history?limit=" + strconv.Itoa(*limit)
	if len(pos) == 1 {
		stackName = pos[0]
		// Fall back to the literal name when resolveStack fails so deleted
		// stacks' preserved history remains queryable.
		if st, rerr := c.resolveStack(ctx, pos[0]); rerr == nil {
			stackName = st.Name
		}
		path = "/api/stacks/" + url.PathEscape(stackName) + "/history?limit=" + strconv.Itoa(*limit)
	}

	var entries []history.Entry
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &entries); err != nil {
		return err
	}
	if entries == nil {
		entries = []history.Entry{}
	}
	if *asJSON {
		return writeJSON(c.stdout, entries)
	}
	if len(entries) == 0 {
		if stackName != "" {
			fmt.Fprintf(c.stdout, "No history entries for %s.\n", stackName)
		} else {
			fmt.Fprintln(c.stdout, "No history entries.")
		}
		return nil
	}

	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tSTACK\tACTION\tTRIGGER\tOUTCOME\tSUMMARY")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			e.At.Local().Format("2006-01-02 15:04:05"),
			e.Stack,
			e.Action,
			e.Trigger,
			e.Result,
			historySummary(e),
		)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if stackName != "" {
		for _, e := range entries {
			if e.Result == history.Failed {
				if strings.TrimSpace(e.Excerpt) != "" {
					fmt.Fprintf(c.stdout, "\nLatest failure excerpt (%s at %s):\n%s\n",
						e.Action,
						e.At.Local().Format("2006-01-02 15:04:05"),
						strings.TrimRight(e.Excerpt, "\n"),
					)
				}
				break
			}
		}
	}
	return nil
}

func historySummary(e history.Entry) string {
	if msg := singleLine(e.Message); msg != "" {
		return msg
	}
	if len(e.Changes) > 0 {
		parts := make([]string, 0, len(e.Changes))
		for _, ch := range e.Changes {
			switch {
			case ch.From != nil && ch.To != nil && ch.From.Ref != "" && ch.To.Ref != "":
				parts = append(parts, fmt.Sprintf("%s: %s -> %s", ch.Service, ch.From.Ref, ch.To.Ref))
			case ch.To != nil && ch.To.Ref != "":
				parts = append(parts, fmt.Sprintf("%s: %s", ch.Service, ch.To.Ref))
			default:
				parts = append(parts, ch.Service)
			}
		}
		return strings.Join(parts, ", ")
	}
	if len(e.Services) > 0 {
		return strings.Join(e.Services, ", ")
	}
	return "-"
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (c *cliClient) cmdChecks(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("checks", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fixID := fs.String("fix", "", "run the installer for a check id")
	asJSON := fs.Bool("json", false, "output JSON")
	fs.Usage = func() {
		fmt.Fprintln(c.stdout, "Usage: fjord checks [--fix <id>] [--json]")
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		fs.SetOutput(c.stderr)
	}
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(pos, " "))
	}
	if *fixID != "" {
		if *asJSON {
			return errors.New("--json cannot be combined with --fix")
		}
		return c.doActionStream(ctx, http.MethodPost, "/api/setup/install?stream=1", map[string]string{"id": *fixID})
	}

	var resp struct {
		doctor.Report
		Muted []string `json:"muted"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/api/setup", nil, &resp); err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(c.stdout, resp)
	}

	tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tID\tCHECK\tDETAIL")
	var fixes []doctor.Result
	for _, chk := range resp.Checks {
		detail := singleLine(chk.Detail)
		if detail == "" {
			detail = "-"
		}
		if chk.Status != doctor.OK {
			if chk.Installable {
				detail += fmt.Sprintf(" (fix: fjord checks --fix %s)", chk.ID)
				fixes = append(fixes, chk)
			} else if strings.TrimSpace(chk.Fix) != "" {
				fixes = append(fixes, chk)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", chk.Status, chk.ID, chk.Name, detail)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(fixes) > 0 {
		fmt.Fprintln(c.stdout, "\nRemediation:")
		for _, chk := range fixes {
			if chk.Installable {
				fmt.Fprintf(c.stdout, "  [%s] fjord checks --fix %s\n", chk.ID, chk.ID)
				continue
			}
			fmt.Fprintf(c.stdout, "  [%s] Run manually:\n", chk.ID)
			for _, line := range strings.Split(strings.TrimSpace(chk.Fix), "\n") {
				fmt.Fprintf(c.stdout, "    %s\n", line)
			}
		}
	}
	return nil
}

func (c *cliClient) cmdSnapshot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	note := fs.String("note", "", "note for saved restore point")
	keepForever := fs.Bool("keep-forever", false, "mark saved restore point to keep forever")
	appOnly := fs.Bool("app-only", false, "roll back only the app image (pre-update snapshots only)")
	yes := fs.Bool("yes", false, "skip confirmation prompt on restore")
	yesShort := fs.Bool("y", false, "skip confirmation prompt on restore (shorthand)")
	asJSON := fs.Bool("json", false, "output JSON")
	fs.Usage = func() {
		fmt.Fprintln(c.stdout, "Usage: fjord snapshot <stack> [list|save|restore <snap>] [flags]")
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		fs.SetOutput(c.stderr)
	}
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 {
		return errors.New("usage: fjord snapshot <stack> [list|save|restore <snap>] [flags]")
	}

	stackArg := pos[0]
	sub := "list"
	if len(pos) >= 2 {
		sub = pos[1]
	}
	switch sub {
	case "list":
		if len(pos) > 2 {
			return errors.New("usage: fjord snapshot <stack> list [--json]")
		}
	case "save":
		if len(pos) > 2 {
			return errors.New("usage: fjord snapshot <stack> save [--note TEXT] [--keep-forever] [--json]")
		}
	case "restore":
		if len(pos) != 3 {
			return errors.New("usage: fjord snapshot <stack> restore <snap> [--app-only] [--yes] [--json]")
		}
	default:
		return fmt.Errorf("unknown snapshot subcommand %q (expected list, save, or restore)", sub)
	}

	st, err := c.resolveStack(ctx, stackArg)
	if err != nil {
		return err
	}

	switch sub {
	case "list":
		return c.snapshotList(ctx, st.Name, *asJSON)
	case "save":
		return c.snapshotSave(ctx, st.Name, *note, *keepForever, *asJSON)
	case "restore":
		return c.snapshotRestore(ctx, st.Name, pos[2], *appOnly, *yes || *yesShort, *asJSON)
	default:
		return nil
	}
}

func noZFSDatasetError(stackName string, hasZFS bool) error {
	if !hasZFS {
		return fmt.Errorf("%s has no ZFS dataset (ZFS is not available on this host)", stackName)
	}
	return fmt.Errorf("%s does not have its own ZFS dataset", stackName)
}

func (c *cliClient) snapshotList(ctx context.Context, stackName string, asJSON bool) error {
	var rp restorePointsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/stacks/"+url.PathEscape(stackName)+"/restore-points", nil, &rp); err != nil {
		return err
	}
	if asJSON {
		return writeJSON(c.stdout, rp)
	}
	if rp.Dataset == "" {
		return noZFSDatasetError(stackName, rp.HasZFS)
	}
	if len(rp.Snapshots) == 0 && len(rp.KeptCopies) == 0 {
		fmt.Fprintf(c.stdout, "No restore points for %s (dataset %s).\n", stackName, rp.Dataset)
		return nil
	}
	if len(rp.Snapshots) > 0 {
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SNAPSHOT\tKIND\tCREATED\tKEEP\tNOTE")
		for _, sn := range rp.Snapshots {
			keep := "no"
			if sn.KeepForever {
				keep = "yes"
			}
			kind := sn.Kind
			if kind == "" {
				kind = "-"
			}
			note := singleLine(sn.Note)
			if note == "" {
				note = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				sn.Name,
				kind,
				sn.CreatedAt.Local().Format("2006-01-02 15:04:05"),
				keep,
				note,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(rp.KeptCopies) > 0 {
		if len(rp.Snapshots) > 0 {
			fmt.Fprintln(c.stdout)
		}
		fmt.Fprintln(c.stdout, "Kept copies:")
		tw := tabwriter.NewWriter(c.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "DATASET\tKIND\tCREATED\tUNTIL\tVERSION")
		for _, kc := range rp.KeptCopies {
			until := kc.Until
			if until == "" {
				until = "forever"
			}
			ver := kc.Version
			if ver == "" {
				ver = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				kc.Dataset,
				kc.Kind,
				kc.CreatedAt.Local().Format("2006-01-02 15:04:05"),
				until,
				ver,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func (c *cliClient) snapshotSave(ctx context.Context, stackName, note string, keepForever, asJSON bool) error {
	var created struct {
		Snapshot string `json:"snapshot"`
	}
	path := "/api/stacks/" + url.PathEscape(stackName) + "/snapshots"
	if err := c.doJSON(ctx, http.MethodPost, path, map[string]string{"note": note}, &created); err != nil {
		return err
	}
	if keepForever {
		if err := c.doJSON(ctx, http.MethodPatch, path, map[string]any{
			"snapshot": created.Snapshot,
			"forever":  true,
		}, nil); err != nil {
			return fmt.Errorf("saved %s, but failed to mark keep-forever: %w", created.Snapshot, err)
		}
	}
	if asJSON {
		return writeJSON(c.stdout, map[string]any{
			"snapshot":    created.Snapshot,
			"note":        note,
			"keepForever": keepForever,
		})
	}
	if keepForever {
		fmt.Fprintf(c.stdout, "Saved restore point %s (kept forever)\n", created.Snapshot)
	} else {
		fmt.Fprintf(c.stdout, "Saved restore point %s\n", created.Snapshot)
	}
	return nil
}

func (c *cliClient) snapshotRestore(ctx context.Context, stackName, snap string, appOnly, yes, asJSON bool) error {
	var rp restorePointsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/stacks/"+url.PathEscape(stackName)+"/restore-points", nil, &rp); err != nil {
		return err
	}
	if rp.Dataset == "" {
		return noZFSDatasetError(stackName, rp.HasZFS)
	}
	if !strings.Contains(snap, "@") {
		snap = rp.Dataset + "@" + snap
	}

	if !yes {
		if !c.inputIsTTY() {
			return errors.New("restore requires --yes when stdin is not a terminal")
		}
		modeLabel := "app and data"
		if appOnly {
			modeLabel = "app only"
		}
		fmt.Fprintf(c.stdout, "Restore %s from %s (%s)? [y/N]: ", stackName, snap, modeLabel)
		line, _ := bufio.NewReader(c.stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			return errors.New("aborted")
		}
	}

	restorePath := "/api/stacks/" + url.PathEscape(stackName) + "/restore"
	if appOnly {
		payload := map[string]any{
			"mode":     "app",
			"snapshot": snap,
		}
		if asJSON {
			out, err := c.captureActionStream(ctx, http.MethodPost, restorePath, payload)
			if err != nil {
				_ = writeJSON(c.stdout, map[string]any{
					"ok":       false,
					"mode":     "app",
					"snapshot": snap,
					"output":   out,
					"error":    err.Error(),
				})
				return errSilent
			}
			return writeJSON(c.stdout, map[string]any{
				"ok":       true,
				"mode":     "app",
				"snapshot": snap,
				"output":   out,
			})
		}
		return c.doActionStream(ctx, http.MethodPost, restorePath, payload)
	}

	payload := map[string]any{
		"mode":     "both",
		"snapshot": snap,
		"keepCopy": true,
	}
	var res struct {
		OK          bool   `json:"ok"`
		KeptDataset string `json:"keptDataset"`
	}
	if err := c.doJSON(ctx, http.MethodPost, restorePath, payload, &res); err != nil {
		return err
	}

	after, afterErr := c.resolveStack(ctx, stackName)
	var histEntries []history.Entry
	_ = c.doJSON(ctx, http.MethodGet, "/api/stacks/"+url.PathEscape(stackName)+"/history?limit=1", nil, &histEntries)

	// POST /restore returns 200 once ZFS rollback finishes even if the
	// subsequent restart failed, recording the failure in History and State.
	restartErr := ""
	if len(histEntries) > 0 && histEntries[0].Action == history.Rollback && histEntries[0].Result == history.Failed {
		restartErr = histEntries[0].Message
	} else if afterErr == nil && after.State != nil && after.State.DesiredState == "running" && after.Status.State != "running" {
		if after.State.LastFailure != nil && after.State.LastFailure.Message != "" {
			restartErr = after.State.LastFailure.Message
		} else {
			restartErr = fmt.Sprintf("stack is %s after restore", after.Status.State)
		}
	}

	if asJSON {
		stateStr := ""
		if afterErr == nil {
			stateStr = after.Status.State
		}
		out := map[string]any{
			"ok":          restartErr == "",
			"mode":        "both",
			"snapshot":    snap,
			"keptDataset": res.KeptDataset,
			"state":       stateStr,
		}
		if restartErr != "" {
			out["error"] = restartErr
			_ = writeJSON(c.stdout, out)
			return errSilent
		}
		return writeJSON(c.stdout, out)
	}

	if res.KeptDataset != "" {
		fmt.Fprintf(c.stdout, "Restored %s from %s (kept previous data in %s)\n", stackName, snap, res.KeptDataset)
	} else {
		fmt.Fprintf(c.stdout, "Restored %s from %s\n", stackName, snap)
	}
	if restartErr != "" {
		return errors.New(restartErr)
	}
	if afterErr == nil {
		fmt.Fprintf(c.stdout, "Stack state: %s\n", after.Status.State)
	}
	return nil
}

func (c *cliClient) captureActionStream(ctx context.Context, method, path string, body any) (string, error) {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", readHTTPError(resp)
	}
	var buf bytes.Buffer
	watch := &errorWatch{}
	_, copyErr := io.Copy(io.MultiWriter(&buf, watch), resp.Body)
	if watch.seen {
		msg := watch.Message()
		if msg == "" {
			msg = "operation failed"
		}
		return buf.String(), errors.New(msg)
	}
	return buf.String(), copyErr
}

type validateResult struct {
	File  string `json:"file"`
	Kind  string `json:"kind,omitempty"`
	Valid bool   `json:"valid"`
	Error string `json:"error,omitempty"`
}

func (c *cliClient) cmdValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	fs.Usage = func() {
		fmt.Fprintln(c.stdout, "Usage: fjord validate <file> [--json]")
		fs.SetOutput(c.stdout)
		fs.PrintDefaults()
		fs.SetOutput(c.stderr)
	}
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: fjord validate <file> [--json]")
	}
	filePath := pos[0]

	raw, err := os.ReadFile(filePath)
	if err != nil {
		if *asJSON {
			_ = writeJSON(c.stdout, validateResult{File: filePath, Valid: false, Error: err.Error()})
			return errSilent
		}
		return err
	}

	jsonBytes, err := toJSONBytes(raw)
	if err != nil {
		if *asJSON {
			_ = writeJSON(c.stdout, validateResult{File: filePath, Valid: false, Error: err.Error()})
			return errSilent
		}
		return fmt.Errorf("%s: %w", filePath, err)
	}

	kind := detectSchemaKind(filePath, jsonBytes)
	switch kind {
	case "catalog":
		err = schema.ValidateCatalog(jsonBytes)
	default:
		err = schema.ValidateManifest(jsonBytes)
	}
	if err != nil {
		if *asJSON {
			_ = writeJSON(c.stdout, validateResult{File: filePath, Kind: kind, Valid: false, Error: err.Error()})
			return errSilent
		}
		return fmt.Errorf("%s (%s): %w", filePath, kind, err)
	}

	if *asJSON {
		return writeJSON(c.stdout, validateResult{File: filePath, Kind: kind, Valid: true})
	}
	fmt.Fprintf(c.stdout, "%s: valid %s\n", filePath, kind)
	return nil
}

func toJSONBytes(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty file")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return trimmed, nil
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("invalid yaml: %w", err)
	}
	if doc == nil {
		return nil, errors.New("empty yaml document")
	}
	norm := normalizeYAMLValue(doc)
	b, err := json.Marshal(norm)
	if err != nil {
		return nil, fmt.Errorf("convert yaml to json: %w", err)
	}
	return b, nil
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAMLValue(val)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLValue(val)
		}
		return out
	default:
		return v
	}
}

func detectSchemaKind(filePath string, jsonBytes []byte) string {
	var top map[string]any
	if json.Unmarshal(jsonBytes, &top) == nil && top != nil {
		if _, ok := top["x-fjord"]; ok {
			return "manifest"
		}
		if _, ok := top["services"]; ok {
			return "manifest"
		}
		if _, ok := top["apps"]; ok {
			return "catalog"
		}
		if _, ok := top["catalog_name"]; ok {
			return "catalog"
		}
		if _, ok := top["fjord_version"]; ok {
			return "catalog"
		}
	}
	if strings.Contains(strings.ToLower(filepath.Base(filePath)), "catalog") {
		return "catalog"
	}
	return "manifest"
}

package stack

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// stateSchemaVersion is written into every state.json we persist.
const stateSchemaVersion = 1

// validName matches safe stack names: must start with an ASCII letter or
// digit (no leading "-" CLI flag injection) and stay within 63 characters
// (RFC 1123, interface, and jail limits).
var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// ErrInvalidName is returned when a stack name fails ValidName.
var ErrInvalidName = fmt.Errorf("invalid stack name")

// ErrDeleting is Replace refusing a stack whose delete has begun.
var ErrDeleting = fmt.Errorf("stack is being deleted")

// ValidName reports whether name is safe to use as a stack directory, route
// segment, or volume path component (no traversal, separators, leading dash,
// overlong names, or reserved route names).
func ValidName(name string) bool {
	return validName.MatchString(name) && !strings.EqualFold(name, "reorder")
}

// validDisplayName is what a human may call a stack: letters, digits, spaces
// and . _ - (no control chars, no slashes), up to 64 runes. Paths never use
// it directly -- they use the storage slug or the numeric id.
var validDisplayName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._-]{0,63}$`)

// ValidDisplayName reports whether name is an acceptable display name.
func ValidDisplayName(name string) bool { return validDisplayName.MatchString(name) }

// OriginInfo tracks where the stack came from.
type OriginInfo struct {
	Type           string `json:"type"` // "catalog" or "byo"
	AppID          string `json:"app_id,omitempty"`
	Variant        string `json:"variant,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	CatalogURL     string `json:"catalog_url,omitempty"`
	// Catalog is the id of the catalog source the app came from: two
	// catalogs can carry the same app id.
	Catalog string `json:"catalog,omitempty"`
}

// GPUConfig stores a stack's x-fjord.hardware.gpu declaration in state.json
// so Day-2 toggles work without re-reading the catalog.
type GPUConfig struct {
	Mode     string            `json:"mode,omitempty"`
	API      []string          `json:"api,omitempty"`
	Vendors  []string          `json:"vendors,omitempty"`
	Reason   string            `json:"reason,omitempty"`
	Hint     string            `json:"hint,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Services []string          `json:"services,omitempty"`
}

// State represents state.json (schema_version 1) inside a stack directory.
type State struct {
	SchemaVersion int               `json:"schema_version"`
	Origin        OriginInfo        `json:"origin"`
	Variables     map[string]string `json:"variables,omitempty"`
	ComposeSHA256 string            `json:"compose_sha256"`
	Modified      bool              `json:"modified"`
	DesiredState  string            `json:"desired_state"`          // "running" | "stopped" | "deleting" (a delete in progress)
	Engine        string            `json:"engine,omitempty"`       // runtime this stack runs on; "" = podman
	DisplayName   string            `json:"display_name,omitempty"` // friendly label; identity stays the dir id
	Group         string            `json:"group,omitempty"`        // optional sidebar grouping label
	Order         int               `json:"order,omitempty"`        // manual sidebar sort position (1-based; 0 = unset, sorts last)
	AppVersion    string            `json:"app_version,omitempty"`
	InstalledAt   string            `json:"installed_at"`
	UpdatedAt     string            `json:"updated_at"`
	// Dataset is the ZFS dataset fjord made for the stack's data at install
	// (tagged fjord:stack); "" when its data is in plain folders.
	Dataset string `json:"dataset,omitempty"`
	// UpdateSnapshot is the most recent pre-update snapshot taken on Dataset.
	UpdateSnapshot string `json:"update_snapshot,omitempty"`
	// PendingDatasetOp records an in-flight ZFS rename/clone/promote so
	// startOnBoot can reconcile or roll back if fjordd dies mid-operation.
	PendingDatasetOp *PendingDatasetOp `json:"pending_dataset_op,omitempty"`
	// Restart is the restart policy of a stack whose engine does not read the
	// compose's `restart:` (AppJail): only start on boot follows it.
	Restart string `json:"restart,omitempty"`
	// Rollback is, per service, the image the last update replaced -- what
	// "Roll back" returns to, and what "Unpin" restores the compose from.
	Rollback map[string]RollbackImage `json:"rollback,omitempty"`
	// AutoHold is, per service, the update auto-update rolled back after it
	// failed (a registry digest, or repo:tag for a version): held on the
	// image before it until a different one comes out, or someone tries it
	// again. Unlike a pin set by Roll back, it lets newer updates through.
	AutoHold map[string]string `json:"auto_hold,omitempty"`
	// AutoRollback is the last automatic update that failed and was rolled
	// back, shown on the stack until someone answers it.
	AutoRollback *AutoRollback `json:"auto_rollback,omitempty"`
	// GPUEnabled tracks whether host GPU render-node passthrough is turned on.
	GPUEnabled bool `json:"gpu_enabled,omitempty"`
	// GPU carries the app's x-fjord.hardware.gpu declaration so Day-2 toggles
	// keep working without re-reading the catalog.
	GPU *GPUConfig `json:"gpu,omitempty"`
	// UpdatePolicy is how far updates apply themselves ("" = off; see
	// updates.Policy), and ServicePolicy overrides it per service -- a
	// database can be stricter than the app in front of it.
	UpdatePolicy  string            `json:"update_policy,omitempty"`
	ServicePolicy map[string]string `json:"service_policy,omitempty"`
	// RestorePointPolicy is how automatic ZFS restore points run for this stack:
	// "" or "updates" = before updates, "daily" = before updates + daily, "off" = manual only.
	RestorePointPolicy string `json:"restore_point_policy,omitempty"`
	// Choices are the stack's answers at install (choice id -> option id),
	// the default included: what the install was told to run with.
	Choices map[string]string `json:"choices,omitempty"`
	// SecretSums are SHA-256 sums of the secrets the stack was set up with
	// (never the secrets): a database keeps the password it was created with,
	// so a Save that changes one is warned about, and one that puts it back
	// is not.
	SecretSums map[string]string `json:"secret_sums,omitempty"`
	// PendingServices were changed by a Save and not yet recreated: the next
	// start or Apply replaces exactly these, and clears them once it is sure
	// it did. On disk, so "not applied yet" survives a reload.
	PendingServices []string `json:"pending_services,omitempty"`
	// LastFailure is the most recent action that ended with an [error], kept
	// until an action on the stack succeeds. An install that died on a full
	// disk left the stack reading "stopped" with the reason in a stream
	// nobody was watching any more.
	LastFailure *Failure `json:"last_failure,omitempty"`
	// Recovery is what fjord does when a background health check finds a
	// stack meant to run is crashed, crash-looping, or down.
	Recovery *RecoveryPolicy `json:"recovery,omitempty"`
	// RecoveryEvents is a bounded record of recent failed health checks and
	// recovery attempts on this stack.
	RecoveryEvents []RecoveryEvent `json:"recovery_events,omitempty"`
	// FailureNotices tracks ongoing unattended failures (one per kind), with
	// count, first/last timestamps, last message, and dismissed state. Cleared
	// automatically when the corresponding unattended task succeeds again.
	FailureNotices []FailureNotice `json:"failure_notices,omitempty"`
	// PendingHints records post-install setup hints (such as "gpu", "login")
	// waiting to be dismissed by the operator. Set on fresh installs or when
	// enabling a feature so existing stacks are never nagged after an upgrade.
	PendingHints []string `json:"pending_hints,omitempty"`
	// PersistentJail marks a first-class persistent OS jail or container
	// (Stop stops in place without destroying; Update runs package upgrades).
	PersistentJail bool `json:"persistent_jail,omitempty"`
}

// Dismissible post-install setup hint IDs.
const (
	HintGPU   = "gpu"
	HintLogin = "login"
)

// ValidHintID reports whether id is a known dismissible setup hint ID.
func ValidHintID(id string) bool {
	return id == HintGPU || id == HintLogin
}

// HasPendingHint reports whether id is currently pending on this stack.
func (s *State) HasPendingHint(id string) bool {
	if s == nil {
		return false
	}
	for _, h := range s.PendingHints {
		if h == id {
			return true
		}
	}
	return false
}

// AddPendingHint marks id as pending and reports whether state changed.
func (s *State) AddPendingHint(id string) bool {
	if s == nil || !ValidHintID(id) || s.HasPendingHint(id) {
		return false
	}
	s.PendingHints = append(s.PendingHints, id)
	return true
}

// DismissPendingHint removes id from PendingHints and reports whether state changed.
func (s *State) DismissPendingHint(id string) bool {
	if s == nil {
		return false
	}
	for i, h := range s.PendingHints {
		if h == id {
			s.PendingHints = append(s.PendingHints[:i], s.PendingHints[i+1:]...)
			return true
		}
	}
	return false
}

// Unattended failure notice kinds.
const (
	NoticeDailyRestorePoint    = "daily-restore-point"
	NoticeAutoUpdate           = "auto-update"
	NoticeAutoUpdateNoSnapshot = "auto-update-no-snapshot"
	NoticeHealthRecovery       = "health-recovery"
)

// FailureNotice represents one ongoing unattended failure on a stack.
// Kept free of UI assumptions so future delivery channels (email, ntfy) can
// read the same model.
type FailureNotice struct {
	Kind      string    `json:"kind"`
	Count     int       `json:"count"`
	FirstAt   time.Time `json:"firstAt"`
	LastAt    time.Time `json:"lastAt"`
	Message   string    `json:"message,omitempty"`
	Dismissed bool      `json:"dismissed,omitempty"`
}

// ValidNoticeKind reports whether kind is a known unattended failure notice kind.
func ValidNoticeKind(kind string) bool {
	switch kind {
	case NoticeDailyRestorePoint, NoticeAutoUpdate, NoticeAutoUpdateNoSnapshot, NoticeHealthRecovery:
		return true
	default:
		return false
	}
}

// HasFailureNotice reports whether s currently has an active notice of kind
// (whether dismissed or not).
func (s *State) HasFailureNotice(kind string) bool {
	if s == nil {
		return false
	}
	for _, n := range s.FailureNotices {
		if n.Kind == kind {
			return true
		}
	}
	return false
}

// RecordFailureNotice opens a new notice for kind or increments the existing
// one. Returns true when the notice was newly opened (first failure in a run)
// and false when an existing notice was incremented. Dismissed stays as set.
func (s *State) RecordFailureNotice(kind, message string, at time.Time) bool {
	if s == nil {
		return false
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	for i := range s.FailureNotices {
		if s.FailureNotices[i].Kind == kind {
			s.FailureNotices[i].Count++
			s.FailureNotices[i].LastAt = at
			s.FailureNotices[i].Message = message
			return false
		}
	}
	s.FailureNotices = append(s.FailureNotices, FailureNotice{
		Kind:    kind,
		Count:   1,
		FirstAt: at,
		LastAt:  at,
		Message: message,
	})
	return true
}

// ClearFailureNotice removes the notice for kind and returns a copy of the
// cleared notice, or nil when no notice of that kind was present.
func (s *State) ClearFailureNotice(kind string) *FailureNotice {
	if s == nil {
		return nil
	}
	for i, n := range s.FailureNotices {
		if n.Kind == kind {
			cleared := n
			s.FailureNotices = append(s.FailureNotices[:i], s.FailureNotices[i+1:]...)
			return &cleared
		}
	}
	return nil
}

// DismissFailureNotice marks the notice for kind as dismissed so the app banner
// and sidebar warning mark stay hidden while the same failure continues.
func (s *State) DismissFailureNotice(kind string) bool {
	if s == nil {
		return false
	}
	for i := range s.FailureNotices {
		if s.FailureNotices[i].Kind == kind {
			s.FailureNotices[i].Dismissed = true
			return true
		}
	}
	return false
}

const (
	RecoveryNone    = "none"
	RecoveryRestart = "restart"
	RecoveryStop    = "stop"

	DefaultRecoveryMaxTries = 3
	DefaultRecoveryCooldown = 60 // seconds
	MaxRecoveryEvents       = 25
)

// RecoveryPolicy configures per-stack automatic recovery on a failed health check.
type RecoveryPolicy struct {
	Action   string `json:"action"`             // "none" (default) | "restart" | "stop"
	MaxTries int    `json:"maxTries,omitempty"` // cap on restart attempts (default 3)
	Cooldown int    `json:"cooldown,omitempty"` // seconds between attempts (default 60)
}

// RecoveryEvent records one failed background health check or recovery attempt.
type RecoveryEvent struct {
	At      time.Time `json:"at"`
	Check   string    `json:"check"`
	Action  string    `json:"action"`            // "none" | "restart" | "stop"
	Attempt int       `json:"attempt,omitempty"` // 1..MaxTries
	Max     int       `json:"max,omitempty"`
	Outcome string    `json:"outcome"` // "detected" | "restarted" | "failed" | "stopped" | "exhausted"
	Message string    `json:"message,omitempty"`
}

// PendingDatasetOp is persisted before the first zfs rename of a restore or
// migration so fjordd can recover a missing live dataset on restart before
// start-on-boot runs.
type PendingDatasetOp struct {
	Kind           string    `json:"kind"` // "restore_keep" | "restore_kept_keep" | "restore_kept_drop" | "migrate_dataset"
	LiveDataset    string    `json:"live_dataset"`
	KeptDataset    string    `json:"kept_dataset,omitempty"`
	NewKeptDataset string    `json:"new_kept_dataset,omitempty"`
	DropDataset    string    `json:"drop_dataset,omitempty"`
	Snapshot       string    `json:"snapshot,omitempty"`
	LocalMP        string    `json:"local_mp,omitempty"`
	SourceDir      string    `json:"source_dir,omitempty"`
	TargetDir      string    `json:"target_dir,omitempty"`
	StartedAt      time.Time `json:"started_at"`
}

// Failure is one action's [error], as the stack page shows it.
type Failure struct {
	Action  string    `json:"action"` // install, up, update, restart, down
	At      time.Time `json:"at"`
	Message string    `json:"message"` // the first [error] line, without the tag
}

// AutoRollback is an automatic update that failed, and what was done.
type AutoRollback struct {
	At       time.Time `json:"at"`
	Services []string  `json:"services"`
	// To is what the update would have installed, From what runs again:
	// versions when known, else tags.
	To   string `json:"to,omitempty"`
	From string `json:"from,omitempty"`
	// Why is the update's failure, in one line.
	Why string `json:"why,omitempty"`
	// Back says whether the rollback itself worked.
	Back bool `json:"back"`
	// BackWhy is why the rollback failed, when it did.
	BackWhy string `json:"backWhy,omitempty"`
	// Tags are the version tags the update moved to, per service: what
	// Try again retags to.
	Tags map[string]string `json:"tags,omitempty"`
}

// RollbackImage is one service's image before an update.
type RollbackImage struct {
	// Compose is the service's image: value as the compose had it, ${VAR}s
	// and all, so an unpin puts back what the operator wrote.
	Compose string `json:"compose"`
	// Ref and Digest are what the container actually ran: the resolved
	// "repo:tag" and the registry digest it was pulled as. Rollback pins to
	// Ref@Digest, fetched from the registry -- the old image itself does not
	// survive `podman image prune -af`, which maintenance runs.
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
	At     string `json:"at"`
}

// Stack represents a parsed directory containing a compose file.
type Stack struct {
	Name        string `json:"name"`        // stable identity: the directory / compose project id
	DisplayName string `json:"displayName"` // friendly label shown in the UI (falls back to Name)
	Dir         string `json:"dir"`
	Compose     string `json:"compose"`
	Env         string `json:"env"`
	// Director is the appjail-director.yml content when this stack runs on the
	// appjail engine via appjail-director (empty otherwise). Its presence tells
	// the UI to show the appjail-native spec instead of the compose.yaml, which
	// on a director stack is kept only for status/log service discovery.
	Director string `json:"director,omitempty"`
	// Makejail is the build recipe director uses per service (image source,
	// jail options); present alongside Director on a director stack.
	Makejail string `json:"makejail,omitempty"`
	// Icon is the file name of the app icon kept in the stack dir ("icon.svg"),
	// copied from the catalog at install so it survives the app leaving the
	// catalog or the catalog being removed. Empty when the stack has none.
	Icon string `json:"icon,omitempty"`
	// IconRev changes whenever the icon file on disk changes (mtime/size), so
	// browsers reload updated icons immediately without a page refresh.
	IconRev string `json:"iconRev,omitempty"`
	State   *State `json:"state,omitempty"`
}

var iconExtOrder = []string{".svg", ".png", ".webp", ".jpg", ".jpeg"}

// IsIconExt reports whether ext (with leading dot) is a recognized stack icon extension.
func IsIconExt(ext string) bool {
	lower := strings.ToLower(ext)
	for _, e := range iconExtOrder {
		if lower == e {
			return true
		}
	}
	return false
}

// IconInfo returns the stack dir's icon file name ("icon.svg") and a revision
// token derived from its mtime and size, or ("", "") when none exists.
func IconInfo(dir string) (string, string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "icon.*"))
	found := map[string]struct {
		name string
		rev  string
	}{}
	for _, m := range matches {
		ext := strings.ToLower(filepath.Ext(m))
		if !IsIconExt(ext) {
			continue
		}
		fi, err := os.Stat(m)
		if err != nil || fi.IsDir() {
			continue
		}
		found[ext] = struct {
			name string
			rev  string
		}{
			name: filepath.Base(m),
			rev:  fmt.Sprintf("%x-%x", fi.ModTime().UnixNano(), fi.Size()),
		}
	}
	for _, ext := range iconExtOrder {
		if hit, ok := found[ext]; ok {
			return hit.name, hit.rev
		}
	}
	return "", ""
}

// IconFile returns the stack dir's icon file name ("icon.svg"), or "".
func IconFile(dir string) string {
	file, _ := IconInfo(dir)
	return file
}

// EngineName is the runtime this stack runs on, as recorded in state.json.
// Empty only for a stack with no state at all (see MigrateEngine); the
// daemon treats that as an unavailable engine rather than guessing.
// LeftStopped reports whether the stack was stopped on purpose: Stop, not a
// crash or an install that failed, which still want to run.
func (s *Stack) LeftStopped() bool {
	return s.State != nil && s.State.DesiredState == "stopped"
}

func (s *Stack) EngineName() string {
	if s.State != nil {
		return s.State.Engine
	}
	return ""
}

// EnvMap parses the stack's .env content into a map: KEY=VALUE lines, blanks
// and #comments skipped, whitespace trimmed. The single parser for everything
// that resolves ${VAR}s against a stack (preflight, update checks).
func (s *Stack) EnvMap() map[string]string {
	env := map[string]string{}
	for _, line := range strings.Split(s.Env, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if eq := strings.IndexByte(line, '='); eq > 0 {
			env[strings.TrimSpace(line[:eq])] = strings.TrimSpace(line[eq+1:])
		}
	}
	return env
}

// Manager handles CRUD operations for stacks on the filesystem.
type Manager struct {
	StacksDir string
	// locks holds a *sync.Mutex per stack, taken across each state.json
	// load-change-save: two changes at once (a rename while an update
	// records its rollback) otherwise both load the old file and the second
	// save drops the first one's field.
	locks sync.Map
	// fileLocks holds a *sync.Mutex per stack, taken across each write of
	// its files, so Update's read-change-write cannot interleave with a Save
	// or a Delete.
	fileLocks sync.Map
	// reserved holds the ids AllocateName has handed out whose stack is not
	// saved yet.
	reserved sync.Map
	// invalidWarned deduplicates one-time warnings for !ValidName directories
	// found in StacksDir during List().
	invalidWarned sync.Map
}

// NewManager initializes a new stack manager.
func NewManager(stacksDir string) *Manager {
	return &Manager{StacksDir: stacksDir}
}

// List scans the StacksDir and returns basic info for all valid stacks.
// A valid stack is a directory that contains a compose.yaml file.
func (m *Manager) List() ([]*Stack, error) {
	entries, err := os.ReadDir(m.StacksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []*Stack{}, nil
		}
		return nil, err
	}

	var stacks []*Stack
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !ValidName(name) {
			if _, seen := m.invalidWarned.LoadOrStore(name, struct{}{}); !seen {
				log.Printf("stack: skipping directory %q in %s: invalid stack name", name, m.StacksDir)
			}
			continue
		}
		composePath := filepath.Join(m.StacksDir, name, "compose.yaml")
		directorPath := filepath.Join(m.StacksDir, name, "appjail-director.yml")

		// A stack is a dir with a compose.yaml, or a native appjail stack with
		// just an appjail-director.yml.
		_, composeErr := os.Stat(composePath)
		_, directorErr := os.Stat(directorPath)
		if composeErr == nil || directorErr == nil {
			st, _ := m.LoadState(name) // absent/unreadable state.json -> nil
			dir := filepath.Join(m.StacksDir, name)
			iconFile, iconRev := IconInfo(dir)
			stacks = append(stacks, &Stack{
				Name:        name,
				DisplayName: displayName(name, st),
				Dir:         dir,
				Icon:        iconFile,
				IconRev:     iconRev,
				State:       st,
			})
		}
	}
	return stacks, nil
}

// Get reads the full compose.yaml and .env content for a specific stack.
func (m *Manager) Get(name string) (*Stack, error) {
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	dir := filepath.Join(m.StacksDir, name)
	composePath := filepath.Join(dir, "compose.yaml")
	envPath := filepath.Join(dir, ".env")

	// appjail-director.yml is present only on a director-backed appjail stack;
	// absent for compose/oci-run stacks. A native appjail stack (hand-written
	// director + Makejail) has no compose.yaml at all.
	directorBytes, _ := os.ReadFile(filepath.Join(dir, "appjail-director.yml"))
	makejailBytes, _ := os.ReadFile(filepath.Join(dir, "Makejail"))

	composeBytes, err := os.ReadFile(composePath)
	if err != nil && len(directorBytes) == 0 {
		return nil, fmt.Errorf("failed to read compose.yaml for stack %s: %w", name, err)
	}

	// .env is optional, so we ignore NotExist errors
	envBytes, _ := os.ReadFile(envPath)

	st, _ := m.LoadState(name) // absent/unreadable state.json -> nil
	iconFile, iconRev := IconInfo(dir)

	return &Stack{
		Name:        name,
		DisplayName: displayName(name, st),
		Dir:         dir,
		Compose:     string(composeBytes),
		Env:         string(envBytes),
		Director:    string(directorBytes),
		Makejail:    string(makejailBytes),
		Icon:        iconFile,
		IconRev:     iconRev,
		State:       st,
	}, nil
}

// Save creates or updates a stack directory, writing compose.yaml and .env.
func (m *Manager) Save(stack *Stack) error {
	if !ValidName(stack.Name) {
		return ErrInvalidName
	}
	defer lockIn(&m.fileLocks, stack.Name)()
	return m.save(stack)
}

// Replace is Save for a stack that is already there: it writes nothing once
// the stack's delete has begun (desired state "deleting", set before the
// teardown) or its directory is gone. Save there brought a deleted stack
// back: a delete stops the stack first, which can take minutes, and an
// editor's save in that time wrote compose.yaml after the delete removed it.
//
// check, when set, gets the stack as it is on disk, under the same lock as
// Update, and refuses with an error: the caller read the stack before slow
// work, and a change made since (a rollback's pin) would be written over.
func (m *Manager) Replace(stack *Stack, check func(cur *Stack) error) error {
	if !ValidName(stack.Name) {
		return ErrInvalidName
	}
	defer lockIn(&m.fileLocks, stack.Name)()
	if _, err := os.Stat(filepath.Join(m.StacksDir, stack.Name)); err != nil {
		return err
	}
	st, err := m.LoadState(stack.Name)
	if err != nil {
		return err
	}
	if st != nil && st.DesiredState == "deleting" {
		return ErrDeleting
	}
	if check != nil {
		cur, err := m.Get(stack.Name)
		if err != nil {
			return err
		}
		if err := check(cur); err != nil {
			return err
		}
	}
	return m.save(stack)
}

// save is Save without the lock, for callers that hold it.
func (m *Manager) save(stack *Stack) error {
	dir := filepath.Join(m.StacksDir, stack.Name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create stack directory: %w", err)
	}

	// A native appjail stack has no compose at all; don't leave an empty one
	// behind that the compose path would then try to run.
	if stack.Compose != "" || stack.Director == "" {
		composePath := filepath.Join(dir, "compose.yaml")
		if err := writeFileAtomic(composePath, []byte(stack.Compose), 0644); err != nil {
			return fmt.Errorf("failed to write compose.yaml: %w", err)
		}
	}

	envPath := filepath.Join(dir, ".env")
	if stack.Env != "" {
		// Write .env tightly locked down (0600) to protect secrets
		if err := writeFileAtomic(envPath, []byte(stack.Env), 0600); err != nil {
			return fmt.Errorf("failed to write .env: %w", err)
		}
	} else {
		// Remove .env if it was cleared out
		os.Remove(envPath)
	}

	// Director-backed stacks: the edited appjail-director.yml is the runtime
	// spec, written verbatim (director reconciles changes on the next up).
	// Empty means "not a director stack"; the file is never removed here.
	if stack.Director != "" {
		body := strings.TrimRight(stack.Director, "\n") + "\n"
		if err := writeFileAtomic(filepath.Join(dir, "appjail-director.yml"), []byte(body), 0644); err != nil {
			return fmt.Errorf("failed to write appjail-director.yml: %w", err)
		}
	}
	if stack.Makejail != "" {
		// Trailing newline is load-bearing: appjail's Makejail parser drops an
		// unterminated final line (an `OPTION from=` lost that way builds an
		// empty jail instead of the OCI container).
		body := strings.TrimRight(stack.Makejail, "\n") + "\n"
		// Only when it changed: director rebuilds every service built from
		// the Makejail when the file is newer than its last run, so a save of
		// anything else (a rollback pinning one sidecar) rebuilt them all.
		path := filepath.Join(dir, "Makejail")
		if old, err := os.ReadFile(path); err != nil || string(old) != body {
			if err := writeFileAtomic(path, []byte(body), 0644); err != nil {
				return fmt.Errorf("failed to write Makejail: %w", err)
			}
		}
	}

	stack.Dir = dir
	return nil
}

// Delete removes a stack's directory and everything in it (compose.yaml,
// .env, state.json). It only ever touches fjord's own stack dir -- container
// data on bind-mounted host paths is never removed. The name is re-validated
// here because this calls os.RemoveAll: a traversal name must not escape
// StacksDir.
func (m *Manager) Delete(name string) error {
	if !validName.MatchString(name) {
		return ErrInvalidName
	}
	defer lockIn(&m.fileLocks, name)()
	dir := filepath.Join(m.StacksDir, name)
	if _, err := os.Stat(dir); err != nil {
		return err // NotExist bubbles up so the handler can 404
	}
	return os.RemoveAll(dir)
}

// Slug turns a display name into a stack id: lowercase, runs of anything but
// [a-z0-9] collapsed to "-", trimmed ("Tautulli 4K" -> "tautulli-4k").
// fallback (the catalog app id) is used when nothing usable is left.
func Slug(name, fallback string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return fallback
	}
	return slug
}

// AllocateName picks the id for a new stack from its name, the way compose
// and Portainer do: the slug itself when free, else "<slug>-2", "-3", ...
// The id is the stack's dir, its compose project, and so the prefix of its
// containers, network and named volumes ("radarr_radarr_1", "radarr_default")
// -- readable where they show up (podman ps, jls). Uniqueness is among
// stacks that exist now; a name whose stack was deleted is free again and,
// like `compose down` then `up`, picks up any named volumes it left (Delete
// keeps data on purpose). Ghost container records can't collide: Down and Up
// sweep the stack's namespace.
//
// The id stays taken until release, which the caller defers past its Save:
// "exists" alone left it free until then, so two installs at once both got
// "radarr" and the second wrote over the first.
func suffixedID(base string, n int) string {
	suffix := fmt.Sprintf("-%d", n)
	prefix := base
	if len(prefix)+len(suffix) > 63 {
		prefix = strings.TrimRight(prefix[:63-len(suffix)], "-_")
	}
	return prefix + suffix
}

func (m *Manager) AllocateName(name, fallback string) (id string, release func()) {
	base := Slug(name, fallback)
	if !ValidName(base) || base == "" {
		base = "stack"
	}
	id = base
	for n := 2; ; n++ {
		if !m.exists(id) {
			if _, taken := m.reserved.LoadOrStore(id, struct{}{}); !taken {
				return id, func() { m.reserved.Delete(id) }
			}
		}
		id = suffixedID(base, n)
	}
}

// NextName is the id AllocateName would give name right now, without reserving
// it (for previewing a default install plan).
func (m *Manager) NextName(name, fallback string) string {
	base := Slug(name, fallback)
	if !ValidName(base) || base == "" {
		base = "stack"
	}
	id := base
	for n := 2; ; n++ {
		if !m.exists(id) {
			if _, taken := m.reserved.Load(id); !taken {
				return id
			}
		}
		id = suffixedID(base, n)
	}
}

func (m *Manager) exists(id string) bool {
	_, err := os.Stat(filepath.Join(m.StacksDir, id))
	return err == nil
}

// MigrateEngine records engine on every stack that has none. Stacks written
// before multi-engine (fjord <= 0.1.1) never recorded one; the daemon passes
// the engine those releases used so the fact lives in each stack's own
// state.json from then on, not in code. Returns the stacks it touched.
func (m *Manager) MigrateEngine(engine string) ([]string, error) {
	stacks, err := m.List()
	if err != nil {
		return nil, err
	}
	var migrated []string
	for _, s := range stacks {
		if s.State != nil && s.State.Engine != "" {
			continue
		}
		err := m.UpdateState(s.Name, func(st *State) *State {
			if st == nil {
				st = &State{SchemaVersion: stateSchemaVersion}
			}
			if st.Engine == "" {
				st.Engine = engine
			}
			return st
		})
		if err != nil {
			return migrated, fmt.Errorf("%s: %w", s.Name, err)
		}
		migrated = append(migrated, s.Name)
	}
	return migrated, nil
}

// SetDisplayName updates a stack's friendly label -- an instant metadata edit
// (state.json only). Identity (dir, compose project, containers, volumes) is
// unchanged, so a rename never stops or recreates anything.
func (m *Manager) SetDisplayName(id, name string) error {
	return m.UpdateState(id, func(st *State) *State {
		if st == nil {
			st = &State{SchemaVersion: stateSchemaVersion}
		}
		st.DisplayName = strings.TrimSpace(name)
		return st
	})
}

// SetUpdatePolicy records a stack's update policy and per-service overrides.
// Validation is the caller's: this package does not know the policy names.
func (m *Manager) SetUpdatePolicy(id, policy string, services map[string]string) error {
	return m.UpdateState(id, func(st *State) *State {
		if st == nil {
			st = &State{SchemaVersion: stateSchemaVersion}
		}
		st.UpdatePolicy = policy
		st.ServicePolicy = services
		if len(services) == 0 {
			st.ServicePolicy = nil
		}
		return st
	})
}

// SetRestorePointPolicy records a stack's automatic restore point policy
// ("off", "updates", or "daily").
func (m *Manager) SetRestorePointPolicy(id, policy string) error {
	return m.UpdateState(id, func(st *State) *State {
		if st == nil {
			st = &State{SchemaVersion: stateSchemaVersion}
		}
		st.RestorePointPolicy = policy
		return st
	})
}

// SetEngine records which runtime a stack runs on (set once at install).
func (m *Manager) SetEngine(id, engine string) error {
	return m.UpdateState(id, func(st *State) *State {
		if st == nil {
			st = &State{SchemaVersion: stateSchemaVersion}
		}
		st.Engine = engine
		return st
	})
}

// SetAppID records the catalog app this stack was installed from, so the UI can
// resolve its icon/links by a stable id (the stack's own name is a numeric id
// and its display name is user-editable, so neither is a reliable icon key).
func (m *Manager) SetAppID(id, appID string) error {
	if appID == "" {
		return nil
	}
	return m.UpdateState(id, func(st *State) *State {
		if st == nil {
			st = &State{SchemaVersion: stateSchemaVersion}
		}
		st.Origin.AppID = appID
		return st
	})
}

// displayName resolves what the UI shows: the stored label, else the id.
func displayName(id string, st *State) string {
	if st != nil && st.DisplayName != "" {
		return st.DisplayName
	}
	return id
}

// statePath returns the state.json path for a stack.
func (m *Manager) statePath(name string) string {
	return filepath.Join(m.StacksDir, name, "state.json")
}

// LoadState reads a stack's state.json. Returns (nil, nil) when the stack has
// no state file yet -- e.g. a BYO stack dropped into StacksDir over ssh.
func (m *Manager) LoadState(name string) (*State, error) {
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	data, err := os.ReadFile(m.statePath(name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse state.json for %s: %w", name, err)
	}
	return &st, nil
}

// SaveState atomically writes a stack's state.json via a temp file in the same
// directory + rename, so a crash mid-write can't leave a truncated file. It
// replaces the whole file: to change a field, use UpdateState.
func (m *Manager) SaveState(name string, st *State) error {
	defer m.lock(name)()
	return m.saveState(name, st)
}

// UpdateState changes a stack's state.json under that stack's lock: change
// gets the state as it is on disk (nil when there is none) and returns the
// state to write, or nil to write nothing.
func (m *Manager) UpdateState(name string, change func(st *State) *State) error {
	if !ValidName(name) {
		return ErrInvalidName
	}
	defer m.lock(name)()
	st, err := m.LoadState(name)
	if err != nil {
		return err
	}
	if st = change(st); st == nil {
		return nil
	}
	return m.saveState(name, st)
}

// Update changes a stack as it is on disk now, under the lock Save and
// Delete take: change gets the stack read inside the lock and edits it in
// place; an error from change writes nothing and is returned as is, and so
// does a change that leaves the files as they were. Every edit to an
// existing stack goes through here rather than Get then Save: a copy loaded
// before a slow step (an install's stay-up watch, a registry call) and saved
// whole afterwards put back whatever was saved meanwhile.
//
// change must not call Save, Update or Delete: the lock is not reentrant.
func (m *Manager) Update(name string, change func(st *Stack) error) (*Stack, error) {
	if !ValidName(name) {
		return nil, ErrInvalidName
	}
	defer lockIn(&m.fileLocks, name)()
	st, err := m.Get(name)
	if err != nil {
		return nil, err
	}
	before := *st
	if err := change(st); err != nil {
		return nil, err
	}
	if st.Compose == before.Compose && st.Env == before.Env && st.Director == before.Director && st.Makejail == before.Makejail {
		return st, nil
	}
	return st, m.save(st)
}

// lock takes the stack's state lock and returns its release.
func (m *Manager) lock(name string) func() { return lockIn(&m.locks, name) }

// lockIn takes name's mutex in locks and returns its release.
func lockIn(locks *sync.Map, name string) func() {
	mu, _ := locks.LoadOrStore(name, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

func (m *Manager) saveState(name string, st *State) error {
	if !ValidName(name) {
		return ErrInvalidName
	}
	st.SchemaVersion = stateSchemaVersion

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	return writeFileAtomic(m.statePath(name), data, 0600)
}

// writeData is the write writeFileAtomic makes; tests swap it to fail.
var writeData = func(f *os.File, b []byte) (int, error) { return f.Write(b) }

// writeFileAtomic replaces path with data, or leaves it exactly as it was.
//
// os.WriteFile truncates first and writes second, so a write that fails in
// between leaves an EMPTY file. On netlab a full disk did exactly that to a
// stack's compose.yaml during a version change: the container kept running,
// and fjord lost every image, port and volume it knew for the stack. Written
// to a temp file in the same directory and renamed over the old one, a failed
// save is an error and nothing else.
// WriteFileAtomic is writeFileAtomic for fjord's own state files outside a
// stack directory.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := writeData(tmp, data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(perm); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// EnsureState creates state.json (desired_state "stopped") the first time a
// stack's compose is saved, otherwise just bumps UpdatedAt. It never changes
// a desired_state already set by up/down.
func (m *Manager) EnsureState(name string) error {
	return m.UpdateState(name, func(st *State) *State {
		now := time.Now().UTC().Format(time.RFC3339)
		if st == nil {
			st = &State{DesiredState: "stopped", InstalledAt: now}
		}
		if st.InstalledAt == "" {
			st.InstalledAt = now
		}
		st.UpdatedAt = now
		return st
	})
}

// SetDesiredState records the operator's intent ("running" after up, "stopped"
// after down) so start-on-boot can restore it. Creates state.json if absent.
func (m *Manager) SetDesiredState(name, desired string) error {
	return m.UpdateState(name, func(st *State) *State {
		now := time.Now().UTC().Format(time.RFC3339)
		if st == nil {
			st = &State{InstalledAt: now}
		}
		if st.InstalledAt == "" {
			st.InstalledAt = now
		}
		st.DesiredState = desired
		st.UpdatedAt = now
		return st
	})
}

// SetGroup sets a stack's optional sidebar grouping label (empty = ungrouped).
func (m *Manager) SetGroup(name, group string) error {
	return m.UpdateState(name, func(st *State) *State {
		if st == nil {
			st = &State{InstalledAt: time.Now().UTC().Format(time.RFC3339)}
		}
		st.Group = group
		st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		return st
	})
}

// OrderItem is one stack's desired sidebar placement: its group and its
// top-to-bottom rank (the caller supplies items already in display order).
type OrderItem struct {
	Name  string `json:"name"`
	Group string `json:"group"`
}

// Reorder persists sidebar placement for a set of stacks in one pass: each
// item's Order becomes its 1-based position in the list, and its Group is set
// (drag-and-drop moves position and group together). Unknown/missing stacks are
// skipped so a stale client list can't error the whole batch.
func (m *Manager) Reorder(items []OrderItem) error {
	for i, it := range items {
		err := m.UpdateState(it.Name, func(st *State) *State {
			if st == nil {
				return nil // stack vanished between the client's read and this write
			}
			st.Order = i + 1
			st.Group = strings.TrimSpace(it.Group)
			st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			return st
		})
		if err != nil {
			return err
		}
	}
	return nil
}

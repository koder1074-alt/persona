// Package standing owns long-lived authorization records and serialized operations.
//
//persona:layer application
package standing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/agentcomm"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/loadadmit"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const Key = "assistant.standing_authorizations"

var ErrConflict = errors.New("standing authorizations changed; read the current revision and try again")

// StandingAuthorization is a user-approved computer/directory grant or explicit message scope.
// Conditions are retained verbatim; only independently verified conditions permit automatic answers.
type StandingAuthorization struct {
	ID         string                    `json:"id"`
	MachineID  string                    `json:"machine_id"`
	Directory  string                    `json:"directory"`
	Actions    []string                  `json:"actions"`
	Conditions []string                  `json:"conditions"`
	Quote      string                    `json:"quote"`
	Source     string                    `json:"source"`
	GrantedAt  time.Time                 `json:"granted_at"`
	Reversible bool                      `json:"reversible"`
	Messages   *MessageAuthorization     `json:"messages,omitempty"`
	Identity   *proto.RepositoryIdentity `json:"identity,omitempty"`
}

// StandingAuthorizations keeps the revision and server-owned revoked scopes even after all grants are revoked.
type StandingAuthorizations struct {
	Revision       int64                     `json:"revision"`
	Authorizations []StandingAuthorization   `json:"authorizations"`
	RevokedScopes  []cardpolicy.RevokedScope `json:"revoked_scopes,omitempty"`
}

type casStore interface {
	CompareSetting(context.Context, string, int64, any) (bool, error)
}

func Read(ctx context.Context, p Source) (StandingAuthorizations, error) {
	return readStore(ctx, p.Store())
}

func readStore(ctx context.Context, st platform.Store) (StandingAuthorizations, error) {
	list := StandingAuthorizations{Authorizations: []StandingAuthorization{}}
	if st == nil {
		return list, nil
	}
	if _, err := st.Setting(ctx, Key, &list); err != nil {
		return list, err
	}
	if list.Authorizations == nil {
		list.Authorizations = []StandingAuthorization{}
	}
	// Interpret the intermediate shape safely in this build while matching the normalized value used by CAS
	// comparisons. The migration rewrites durable JSON so older builds reject the grant instead of widening it.
	normalizeDelegationTargets(&list)
	return list, nil
}

func ForDirectory(ctx context.Context, p Source, machine, cwd string) ([]StandingAuthorization, error) {
	list, err := Read(ctx, p)
	if err != nil {
		return nil, err
	}
	return InDirectory(ctx, p, list, machine, cwd)
}

func InDirectory(ctx context.Context, p Source, list StandingAuthorizations, machine, cwd string) ([]StandingAuthorization, error) {
	out := []StandingAuthorization{}
	if !path.IsAbs(cwd) || strings.Contains(cwd, "\\") {
		return out, nil
	}
	if !strings.Contains(cwd, "/../") && !strings.HasSuffix(cwd, "/..") {
		cwd = path.Clean(cwd)
	}
	for _, grant := range list.Authorizations {
		if grant.Messages != nil || grant.MachineID != machine {
			continue
		}
		if matches, err := scopeMatches(ctx, p, machine, grant.Directory, cwd); err != nil {
			return nil, err
		} else if matches {
			out = append(out, grant)
		}
	}
	return out, nil
}

func checkStandingGrant(grant StandingAuthorization) error {
	if grant.Messages != nil {
		if err := checkMessageAuthorization(grant); err != nil {
			return err
		}
	}
	return cardpolicy.CheckStandingGrantFields(grant.Messages != nil, grant.MachineID, grant.Directory, grant.Actions, grant.Conditions, grant.Quote, grant.Source)
}

// prepareStandingChange never changes an existing grant in place. A changed scope gets a new identity and approval.
func normalizeDelegationTargets(list *StandingAuthorizations) {
	for i := range list.Authorizations {
		m := list.Authorizations[i].Messages
		if m != nil && m.Delegation != nil && m.Target == "" {
			messages := *m
			messages.Target = agentCommunicationLegacyTarget
			list.Authorizations[i].Messages = &messages
		}
	}
}

func grantEqualModuloIdentity(a, b StandingAuthorization) bool {
	a.Identity, b.Identity = nil, nil
	return reflect.DeepEqual(a, b)
}

func prepareStandingChange(before StandingAuthorizations, in StandingAuthorizations, now time.Time) (StandingAuthorizations, error) {
	out, _, err := prepareStandingChangeWith(before, in, now, false, nil, nil)
	return out, err
}

func prepareStandingChangeWith(before, in StandingAuthorizations, now time.Time, clearRevoked bool, removeRevoked []cardpolicy.RevokedScopeSelector, read func(machine, dir string) (proto.RepositoryIdentity, bool)) (StandingAuthorizations, []cardpolicy.RevokedScope, error) {
	if in.Revision != before.Revision {
		return StandingAuthorizations{}, nil, ErrConflict
	}
	normalizeDelegationTargets(&before)
	if len(in.Authorizations) > 64 {
		return StandingAuthorizations{}, nil, errors.New("at most 64 standing authorizations are allowed")
	}
	baseRevoked, removedSelected := cardpolicy.PrepareStandingRevokedBase(before.RevokedScopes, clearRevoked, removeRevoked)
	out := StandingAuthorizations{Revision: before.Revision + 1, Authorizations: []StandingAuthorization{}, RevokedScopes: slices.Clone(baseRevoked)}
	seen := map[string]bool{}
	normalizeDelegationTargets(&in)
	var added, removed []StandingAuthorization
	for _, grant := range in.Authorizations {
		if err := checkStandingGrant(grant); err != nil {
			return StandingAuthorizations{}, nil, err
		}
		if grant.Conditions == nil {
			grant.Conditions = []string{}
		}
		if grant.ID == "" {
			if grant.Messages != nil && grant.Messages.Delegation != nil {
				if err := agentcomm.ValidDeadline(grant.Messages.Delegation.ExpiresAt, now); err != nil {
					return StandingAuthorizations{}, nil, err
				}
			}
			grant.ID, grant.GrantedAt, grant.Identity = "sa_"+randomHex(12), now.UTC(), nil
			if grant.Messages == nil {
				grant.Identity = cardpolicy.CaptureVerifiedIdentity(read, grant.MachineID, grant.Directory)
			}
			added = append(added, grant)
		} else if i := slices.IndexFunc(before.Authorizations, func(old StandingAuthorization) bool { return old.ID == grant.ID }); i < 0 || !grantEqualModuloIdentity(before.Authorizations[i], grant) {
			return StandingAuthorizations{}, nil, errors.New("existing grant IDs cannot be edited; remove the old grant and add a new one without an ID")
		} else {
			grant.Identity = before.Authorizations[i].Identity
		}
		if seen[grant.ID] {
			return StandingAuthorizations{}, nil, errors.New("duplicate authorization ID")
		}
		seen[grant.ID] = true
		out.Authorizations = append(out.Authorizations, grant)
	}
	for _, old := range before.Authorizations {
		if !seen[old.ID] {
			removed = append(removed, old)
		}
	}
	next, err := cardpolicy.ApplyStandingRevocations(baseRevoked, standingRevokedInputs(removed), standingRevokedInputs(added), standingRevokedInputs(out.Authorizations), read)
	if err != nil {
		return StandingAuthorizations{}, nil, err
	}
	out.RevokedScopes = next
	return out, removedSelected, nil
}

func (b *Book) save(ctx context.Context, p Source, expected int64, after StandingAuthorizations) error {
	st, ok := p.Store().(casStore)
	if !ok {
		return errors.New("standing authorizations need a persistent revision-aware database")
	}
	if updated, err := st.CompareSetting(ctx, Key, expected, after); err != nil {
		return err
	} else if !updated {
		return ErrConflict
	}
	return nil
}

func ReadJSON(ctx context.Context, p Source) (string, error) {
	list, err := Read(ctx, p)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(list)
	return string(raw), err
}

func authorizationCard(l i18n.Lang, removed, added []StandingAuthorization, names map[string]string) settings.CardDiffGroup {
	group := settings.CardDiffGroup{
		Title: i18n.T(l, "assistant-settings_tool.title_standing_authorizations"),
		Note:  i18n.T(l, "assistant-standing_authorizations.impact"),
	}
	show := func(grant StandingAuthorization) string {
		if grant.Messages != nil {
			return MessageScopeText(l, *grant.Messages) + "\n" + grant.Quote
		}
		return i18n.T(l, "assistant-standing_authorizations.folder_grant", i18n.Args{
			"computer": names[grant.MachineID], "folder": grant.Directory,
			"actions": strings.Join(grant.Actions, ", "), "conditions": strings.Join(grant.Conditions, ", "),
			"quote": grant.Quote,
		})
	}
	for _, grant := range removed {
		group.Fields = append(group.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "removed"), Before: show(grant)})
	}
	for _, grant := range added {
		group.Fields = append(group.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "added"), Before: show(grant)})
	}
	if len(group.Fields) == 0 {
		group.Note += "\n" + i18n.T(l, "assistant-standing_authorizations.reordered")
	}
	return group
}

func grantDiff(before, after []StandingAuthorization) ([]StandingAuthorization, []StandingAuthorization, []string) {
	return cardpolicy.StandingGrantDiff(before, after, func(g StandingAuthorization) string { return g.ID }, func(g StandingAuthorization) string { return g.MachineID })
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Book is the single owner of the long-lived authorization setting and its lock.
// Records remain in the existing settings row; the book keeps no in-memory copy.
type Book struct {
	mu sync.Mutex
}

// Source is the narrow platform capability needed to read and verify records.
type Source interface {
	Store() platform.Store
	Call(ctx context.Context, device, method string, params, out any) error
}

// Change is a prepared authorization list change.
type Change struct {
	before, after   StandingAuthorizations
	removed, added  []StandingAuthorization
	machines        []string
	clearRevoked    bool
	removeRevoked   []cardpolicy.RevokedScopeSelector
	removedSelected []cardpolicy.RevokedScope
	clearedRevoked  bool
	decisionClass   proto.DecisionClass
}

func identityReader(ctx context.Context, p Source) func(machine, dir string) (proto.RepositoryIdentity, bool) {
	return cardpolicy.CachedIdentityReader(func(m, d string) (proto.RepositoryIdentity, bool) {
		return ReadIdentity(ctx, p, m, d)
	})
}

// ReadIdentity reads the node's verified repository identity for a directory.
func ReadIdentity(ctx context.Context, p Source, machine, dir string) (proto.RepositoryIdentity, bool) {
	var out proto.RepositoryIdentity
	if p.Call(ctx, machine, "git.status", map[string]any{"cwd": dir, "identity_only": true}, &out) != nil || out.Version != 1 || !path.IsAbs(out.Cwd) {
		return proto.RepositoryIdentity{}, false
	}
	return out, true
}

// MappedRepoPath returns the configured checkout path for targetMachine when the source directory's Git remote has a
// mapping. A missing mapping or unreadable identity keeps fallback, normally the source path re-homed for the target.
func MappedRepoPath(ctx context.Context, p Source, cfg map[string]map[string]string, sourceMachine, sourceDir, targetMachine, targetName, fallback string) string {
	paths := loadadmit.RepoPaths(cfg)
	if len(paths) == 0 || sourceDir == "" {
		return fallback
	}
	identity, ok := ReadIdentity(ctx, p, sourceMachine, sourceDir)
	if !ok || identity.Origin == "" {
		return fallback
	}
	if mapped, ok := loadadmit.RepoPathForMachines(paths, identity.Origin, targetMachine, targetName); ok {
		return mapped
	}
	return fallback
}

// Prepare validates a submitted change and computes its diff without writing it.
func Prepare(ctx context.Context, p Source, value json.RawMessage) (*Change, error) {
	var wire struct {
		Revision            *int64                            `json:"revision"`
		Authorizations      *[]StandingAuthorization          `json:"authorizations"`
		ClearRevokedScopes  bool                              `json:"clear_revoked_scopes,omitempty"`
		RemoveRevokedScopes []cardpolicy.RevokedScopeSelector `json:"remove_revoked_scopes,omitempty"`
	}
	if err := json.Unmarshal(value, &wire); err != nil {
		return nil, err
	}
	if wire.Revision == nil || wire.Authorizations == nil {
		return nil, errors.New("value must contain revision and authorizations")
	}
	before, err := Read(ctx, p)
	if err != nil {
		return nil, err
	}
	if _, ok := p.Store().(casStore); !ok {
		return nil, errors.New("standing authorizations need a persistent revision-aware database")
	}
	after, removedSelected, err := prepareStandingChangeWith(before, StandingAuthorizations{
		Revision:       *wire.Revision,
		Authorizations: *wire.Authorizations,
	}, time.Now(), wire.ClearRevokedScopes, wire.RemoveRevokedScopes, identityReader(ctx, p))
	if err != nil {
		return nil, err
	}
	clearedRevoked := wire.ClearRevokedScopes && len(before.RevokedScopes) > 0
	if reflect.DeepEqual(before.Authorizations, after.Authorizations) && !clearedRevoked && len(removedSelected) == 0 {
		return nil, nil
	}
	removed, added, machines := grantDiff(before.Authorizations, after.Authorizations)
	return &Change{
		before:          before,
		after:           after,
		removed:         removed,
		added:           added,
		machines:        machines,
		clearRevoked:    wire.ClearRevokedScopes,
		removeRevoked:   wire.RemoveRevokedScopes,
		removedSelected: removedSelected,
		clearedRevoked:  clearedRevoked,
		decisionClass:   DecisionClass(before.Authorizations, after.Authorizations),
	}, nil
}

// Preview returns the exact JSON used by the setting proposal and digest.
func (c *Change) Preview() (before, after string, machines []string, class proto.DecisionClass) {
	oldJSON, _ := json.MarshalIndent(c.before, "", "  ")
	newJSON, _ := json.MarshalIndent(c.after, "", "  ")
	return string(oldJSON), string(newJSON), slices.Clone(c.machines), c.decisionClass
}

// Card renders the approval card diff.
func (c *Change) Card(l i18n.Lang, names map[string]string) settings.CardDiffGroup {
	group := authorizationCard(l, c.removed, c.added, names)
	for _, desc := range cardpolicy.RevokedHistoryRemovalDescriptions(c.clearedRevoked, len(c.before.RevokedScopes), c.removedSelected) {
		group.Fields = append(group.Fields, settings.CardDiffField{Label: settings.DiffLabel(l, "removed"), Before: desc})
	}
	return group
}

// Text renders the approval card text.
func (c *Change) Text(l i18n.Lang, names map[string]string) string {
	group := c.Card(l, names)
	var msgScopes, fields [][2]string
	for _, grant := range c.added {
		if grant.Messages != nil {
			msgScopes = append(msgScopes, [2]string{MessageScopeText(l, *grant.Messages), grant.Quote})
		}
	}
	for _, f := range group.Fields {
		fields = append(fields, [2]string{f.Label, f.Before})
	}
	return cardpolicy.StandingFormatCardLines(group.Title, group.Note, settings.DiffLabel(l, "added"), msgScopes, fields)
}

// Apply persists a prepared change under the same lock as revocation and dispatch.
func (b *Book) Apply(ctx context.Context, p Source, c *Change) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	applyRead := identityReader(ctx, p)
	save := c.after
	save.Authorizations = slices.Clone(c.after.Authorizations)
	for i := range save.Authorizations {
		if g := &save.Authorizations[i]; g.Messages == nil && g.Identity == nil {
			g.Identity = cardpolicy.CarryForwardGrantIdentity(g.MachineID, g.Directory, standingRevokedInputs(c.removed), applyRead)
		}
	}
	nextRevoked, err := cardpolicy.VerifyAndApplyStandingApproval(
		c.before.RevokedScopes, standingRevokedInputs(c.removed), standingRevokedInputs(c.added),
		standingRevokedInputs(save.Authorizations), c.clearRevoked, c.removeRevoked, applyRead, approvalops.ErrStale,
	)
	if err != nil {
		return "", err
	}
	save.RevokedScopes = nextRevoked
	if err := b.save(ctx, p, c.before.Revision, save); errors.Is(err, ErrConflict) {
		return "", fmt.Errorf("%w: %w", approvalops.ErrStale, err)
	} else if err != nil {
		return "", err
	}
	return ReadJSON(ctx, p)
}

// Revoke deletes one grant and records its revoked scope.
func (b *Book) Revoke(p platform.Base, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	b.mu.Lock()
	defer b.mu.Unlock()

	before, err := Read(ctx, p)
	if err != nil || p.Store() == nil {
		apierr.Write(w, http.StatusServiceUnavailable, i18n.Err("http-status.unavailable"))
		return
	}
	if i := slices.IndexFunc(before.Authorizations, func(grant StandingAuthorization) bool { return grant.ID == r.PathValue("id") }); i >= 0 {
		after := StandingAuthorizations{
			Revision:       before.Revision + 1,
			Authorizations: slices.Delete(slices.Clone(before.Authorizations), i, i+1),
			RevokedScopes: cardpolicy.UpdateRevokedScopesWithSnapshots(
				before.RevokedScopes,
				standingRevokedInputs(before.Authorizations[i:i+1]),
				nil,
				identityReader(ctx, p),
			),
		}
		if err := b.save(ctx, p, before.Revision, after); err != nil {
			status, key := http.StatusServiceUnavailable, "http-status.unavailable"
			if errors.Is(err, ErrConflict) {
				status, key = http.StatusConflict, "assistant-standing_authorizations.conflict"
			}
			apierr.Write(w, status, i18n.Err(key))
			return
		}
		before = after
	}
	apierr.WriteJSON(w, map[string]any{"ok": true, "revision": before.Revision})
}

// GrantRule appends a suggested rule if it is not already covered.
func (b *Book) GrantRule(ctx context.Context, p Source, grant StandingAuthorization, gone error) (StandingAuthorizations, error) {
	var readIdentity func(machine, dir string) (proto.RepositoryIdentity, bool)
	if grant.Messages == nil {
		id, ok := ReadIdentity(ctx, p, grant.MachineID, grant.Directory)
		readIdentity = func(machine, dir string) (proto.RepositoryIdentity, bool) {
			if machine == grant.MachineID && dir == grant.Directory {
				return id, ok
			}
			return ReadIdentity(ctx, p, machine, dir)
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	before, err := Read(ctx, p)
	if err != nil {
		return StandingAuthorizations{}, err
	}
	if grant.Messages != nil {
		if CoversMessage(before, *grant.Messages) {
			return StandingAuthorizations{}, gone
		}
	} else if Covers(before, grant.MachineID, grant.Directory, grant.Actions[0]) {
		return StandingAuthorizations{}, gone
	}
	in := StandingAuthorizations{
		Revision:       before.Revision,
		Authorizations: append(slices.Clone(before.Authorizations), grant),
	}
	after, _, err := prepareStandingChangeWith(before, in, time.Now(), false, nil, readIdentity)
	if err != nil {
		return StandingAuthorizations{}, err
	}
	if err := b.save(ctx, p, before.Revision, after); err != nil {
		return after, err
	}
	return after, nil
}

// CheckLaunch performs the final revision read for a launch without a plan edit.
func (b *Book) CheckLaunch(ctx context.Context, p Source, revision int64) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	current, err := Read(ctx, p)
	if err != nil {
		return false, err
	}
	if current.Revision != revision {
		return true, db.ErrSettingRevisionConflict
	}
	return true, nil
}

// Revoked reports whether any revoked scope matches the task paths.
func Revoked(ctx context.Context, p Source, list StandingAuthorizations, machine string, skipped bool, paths, confirmed []string, aliases map[string]string) (bool, []string) {
	if len(list.RevokedScopes) == 0 || skipped || machine == "" {
		return false, nil
	}
	state, keys := cardpolicy.MatchedRevokedScopeKeysWithAliases(
		cardpolicy.FilterRevokedScopes(list.RevokedScopes, confirmed),
		confirmed,
		machine,
		paths,
		aliases,
		func(directory string) (proto.RepositoryIdentity, bool) {
			return ReadIdentity(ctx, p, machine, directory)
		},
	)
	return state != cardpolicy.ScopeNoMatch, keys
}

// Covers reports whether an authorization already allows the directory action.
func Covers(list StandingAuthorizations, machineID, directory, action string) bool {
	return slices.ContainsFunc(list.Authorizations, func(g StandingAuthorization) bool {
		return g.MachineID == machineID && slices.Contains(g.Actions, action) && directoryContains(g.Directory, directory)
	})
}

// CoversMessage reports whether a non-delegated message grant already covers scope.
func CoversMessage(list StandingAuthorizations, m MessageAuthorization) bool {
	return slices.ContainsFunc(list.Authorizations, func(g StandingAuthorization) bool {
		return g.Messages != nil && g.Messages.Delegation == nil && g.ID != "" && !g.GrantedAt.IsZero() &&
			checkStandingGrant(g) == nil && g.Messages.Channel == m.Channel && g.Messages.Scenario == m.Scenario &&
			g.Messages.Identity == m.Identity && (g.Messages.Target == "" || g.Messages.Target == m.Target)
	})
}

// DecisionClass classifies the change for the owner card.
func DecisionClass(before, after []StandingAuthorization) proto.DecisionClass {
	class := proto.DecisionDirection
	for _, g := range after {
		if !slices.ContainsFunc(before, func(old StandingAuthorization) bool { return grantEqualModuloIdentity(old, g) }) {
			class = cardpolicy.StandingGrantDecisionClass(class, g.Messages != nil, g.Reversible, g.Actions)
		}
	}
	return class
}

func standingRevokedInputs(grants []StandingAuthorization) (out []cardpolicy.RevokedScopeInput) {
	for _, g := range grants {
		if g.Messages == nil {
			out = append(out, cardpolicy.NewRevokedScopeInput(g.MachineID, g.Directory, g.Identity))
		}
	}
	return out
}

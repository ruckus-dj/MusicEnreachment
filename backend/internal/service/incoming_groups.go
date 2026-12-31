package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

var ErrIncomingGroupingInvalid = errors.New("incoming grouping correction is invalid")

type incomingGroupingStore interface {
	ReadVisibleCount(context.Context) (int, bool, error)
	ReadPartition(context.Context) (persistence.IncomingGroupingPartition, error)
	Refresh(context.Context, persistence.IncomingGroupingCompute) error
	RefreshIfNeeded(context.Context, persistence.IncomingGroupingCompute) error
	Confirm(context.Context, int64, persistence.IncomingGroupingCompute) error
}

type IncomingGroupingSnapshot struct {
	Epoch  int64
	Groups []IncomingGroup
	Files  []IncomingFile
}

// IncomingGroupingAction is a client-requested edit, replayed against the
// server's current partition for both preview and confirmation.
type IncomingGroupingAction struct {
	Kind          string
	GroupIDs      []uuid.UUID
	GroupID       uuid.UUID
	MemberIDs     []domain.IncomingMemberID
	TargetGroupID uuid.UUID
}

// IncomingGroups provides stateless previews and persisted refresh/confirmation.
// Draft operations are always calculated from a caller's snapshot; this service
// never writes page drafts.
type IncomingGroups struct {
	store            incomingGroupingStore
	scheduledRefresh func(context.Context) error
	changeObserver   func()
}

func NewIncomingGroups(store incomingGroupingStore) *IncomingGroups {
	return &IncomingGroups{store: store}
}

// SetChangeObserver installs the dashboard wake-up for committed grouping
// passes and confirmations.
func (groups *IncomingGroups) SetChangeObserver(observer func()) {
	if groups == nil {
		return
	}
	groups.changeObserver = observer
}

func (groups *IncomingGroups) notifyChange() {
	if groups != nil && groups.changeObserver != nil {
		groups.changeObserver()
	}
}

// WithScheduledRefresh returns a copy that waits for the grouping worker
// instead of recomputing a dirty snapshot inline. Explicit corrections still
// use the store directly.
func (groups *IncomingGroups) WithScheduledRefresh(refresh func(context.Context) error) *IncomingGroups {
	return &IncomingGroups{
		store: groups.store, scheduledRefresh: refresh, changeObserver: groups.changeObserver,
	}
}

func (groups *IncomingGroups) Snapshot(ctx context.Context) (IncomingGroupingSnapshot, error) {
	return groups.snapshot(ctx, true)
}

// snapshot never initiates a refresh. Strict callers defer while the persisted
// grouping is dirty; reads can render its current, reconciled projection.
func (groups *IncomingGroups) snapshot(ctx context.Context, allowDirty bool) (IncomingGroupingSnapshot, error) {
	if groups == nil || groups.store == nil {
		return IncomingGroupingSnapshot{}, fmt.Errorf("incoming grouping store is unavailable")
	}
	partition, err := groups.store.ReadPartition(ctx)
	if err != nil {
		return IncomingGroupingSnapshot{}, err
	}
	if partition.State.NeedsRefresh && !allowDirty {
		return IncomingGroupingSnapshot{}, ErrMatchingGroupingDirty
	}
	return buildIncomingSnapshot(partition.State.Revision, partition.Captures, partition.Groups)
}

// Count returns the number of visible groups without refreshing or writing the
// stored partition. When invalidated, use the same reconciliation as the list.
func (groups *IncomingGroups) Count(ctx context.Context) (int, error) {
	if groups == nil || groups.store == nil {
		return 0, fmt.Errorf("incoming grouping store is unavailable")
	}
	count, current, err := groups.store.ReadVisibleCount(ctx)
	if err != nil || current {
		return count, err
	}
	snapshot, err := groups.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	return len(snapshot.Groups), nil
}

func buildIncomingSnapshot(epoch int64, captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup) (IncomingGroupingSnapshot, error) {
	view, err := incomingGroupingCaptureView(captures, persisted)
	if err != nil {
		return IncomingGroupingSnapshot{}, err
	}
	current, err := reconcileActiveIncomingGroups(view, persisted)
	if err != nil {
		return IncomingGroupingSnapshot{}, err
	}
	groups := visibleIncomingGroups(current)
	files := slices.DeleteFunc(view.Files, func(file IncomingFile) bool { return view.Dormant[domain.MediaMember(file.VariantID)] })
	return IncomingGroupingSnapshot{Epoch: epoch, Groups: groups, Files: files}, nil
}

// Refresh keeps committed memberships with surviving inventory identities and
// groups only newly ready, unassigned files.
func (groups *IncomingGroups) Refresh(ctx context.Context) error {
	if groups == nil || groups.store == nil {
		return fmt.Errorf("incoming grouping store is unavailable")
	}
	if err := groups.store.Refresh(ctx, computeIncomingGroups); err != nil {
		return err
	}
	groups.notifyChange()
	return nil
}

func computeIncomingGroups(captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
	return new(incomingCaptureView).compute(captures, persisted)
}

func (view *incomingCaptureView) compute(captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
	var err error
	*view, err = incomingGroupingCaptureView(captures, persisted)
	if err != nil {
		return nil, err
	}
	merged, err := reconcileIncomingGroups(*view, persisted)
	if err != nil {
		return nil, err
	}
	return persistableIncomingGroups(merged, view.Locations, view.Files)
}

// Compare the selected inputs, without rerunning reconciliation. Display
// corrections never enter the raw tags or member revision.
func (before *incomingCaptureView) compareGroupingView(ctx context.Context, p persistence.IncomingGroupingPartition, persistedChanged bool) string {
	if before.Ready == nil || ctx.Err() != nil {
		return "unconfirmed"
	}
	after, err := incomingGroupingCaptureViewContext(ctx, p.Captures, p.Groups)
	if err != nil || ctx.Err() != nil {
		return "unconfirmed"
	}
	if persistedChanged || !maps.Equal(before.Ready, after.Ready) || !maps.Equal(before.Blocked, after.Blocked) || !maps.Equal(before.Pending, after.Pending) ||
		len(before.Locations) != len(after.Locations) || len(before.Files) != len(after.Files) {
		return "significant"
	}
	// Linked may affect fresh album eligibility without advancing the epoch.
	uncertain := !maps.Equal(before.Dormant, after.Dormant)
	for member, locations := range before.Locations {
		if ctx.Err() != nil {
			return "unconfirmed"
		}
		current := after.Locations[member]
		if len(locations) != len(current) {
			return "significant"
		}
		byID := make(map[uuid.UUID]IncomingLocation, len(locations))
		for _, l := range locations {
			byID[l.LocationID] = l
		}
		for _, l := range current {
			if ctx.Err() != nil {
				return "unconfirmed"
			}
			old, ok := byID[l.LocationID]
			// Only the physical fence survives for an unready member. A
			// ready duplicate brings all selected locations into revision.
			technical := old.WorkID != l.WorkID || old.TechnicalIdentity != l.TechnicalIdentity
			old.WorkID, old.TechnicalIdentity = l.WorkID, l.TechnicalIdentity
			if !ok || old != l {
				return "significant"
			}
			if technical && before.Ready[member] {
				if !before.Blocked[member] {
					return "significant"
				}
				uncertain = true
			}
		}
	}
	for i, file := range before.Files {
		if ctx.Err() != nil {
			return "unconfirmed"
		}
		current := after.Files[i]
		if file.CaptureAnalysisID != current.CaptureAnalysisID || file.CaptureIdentity != current.CaptureIdentity {
			// Blocked files may supply album context only if a fresh set
			// exists. Whether they are retained also depends on reconciliation.
			if !before.Blocked[domain.MediaMember(file.VariantID)] {
				return "significant"
			}
			uncertain = true
		}
	}
	if uncertain {
		return "unconfirmed"
	}
	return "incidental"
}

// RefreshIfNeeded completes a durable invalidation without doing any source IO.
func (groups *IncomingGroups) RefreshIfNeeded(ctx context.Context) error {
	if groups == nil || groups.store == nil {
		return fmt.Errorf("incoming grouping store is unavailable")
	}
	var err error
	if groups.scheduledRefresh != nil {
		err = groups.scheduledRefresh(ctx)
	} else {
		var view incomingCaptureView
		err = groups.store.RefreshIfNeeded(persistence.WithGroupingViewComparison(ctx, view.compareGroupingView), view.compute)
	}
	if err != nil {
		return err
	}
	groups.notifyChange()
	return nil
}

func ReplayIncomingGroupingActions(groups []IncomingGroup, baseRevision string, actions []IncomingGroupingAction) (IncomingGroupDraft, error) {
	if err := validateIncomingGroupsRevision(groups, baseRevision); err != nil {
		return IncomingGroupDraft{}, persistence.ErrIncomingGroupingConflict
	}
	current := cloneIncomingGroups(groups)
	for _, action := range actions {
		revision, err := IncomingGroupsRevision(current)
		if err != nil {
			return IncomingGroupDraft{}, err
		}
		var draft IncomingGroupDraft
		switch action.Kind {
		case "merge":
			draft, err = DraftIncomingMerge(current, revision, action.GroupIDs...)
		case "split":
			draft, err = DraftIncomingSplit(current, revision, action.GroupID, action.MemberIDs)
		case "move":
			draft, err = DraftIncomingMove(current, revision, action.MemberIDs, action.TargetGroupID)
		default:
			return IncomingGroupDraft{}, ErrIncomingGroupingInvalid
		}
		if err != nil {
			if errors.Is(err, persistence.ErrIncomingGroupingConflict) {
				return IncomingGroupDraft{}, err
			}
			return IncomingGroupDraft{}, fmt.Errorf("%w: %v", ErrIncomingGroupingInvalid, err)
		}
		current = draft.Groups
	}
	return IncomingGroupDraft{BaseRevision: baseRevision, Groups: current}, nil
}

// Confirm applies a stateless page draft only if its base and draft revisions
// match a fresh snapshot and its inputs are still current at publication.
func (groups *IncomingGroups) Confirm(ctx context.Context, epoch int64, draft IncomingGroupDraft, baseRevision, draftRevision string) error {
	if groups == nil || groups.store == nil {
		return fmt.Errorf("incoming grouping store is unavailable")
	}
	err := groups.store.Confirm(ctx, epoch, func(captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		view, err := incomingGroupingCaptureView(captures, persisted)
		if err != nil {
			return nil, err
		}
		raw, err := reconcileIncomingGroups(view, persisted)
		if err != nil {
			return nil, err
		}
		current := projectActiveIncomingGroups(raw, view.Dormant)
		visible := visibleIncomingGroups(current)
		actualBase, err := IncomingGroupsRevision(visible)
		if err != nil {
			return nil, err
		}
		if baseRevision == "" || draft.BaseRevision != baseRevision || actualBase != baseRevision {
			return nil, persistence.ErrIncomingGroupingConflict
		}
		actualDraft, err := IncomingGroupsRevision(draft.Groups)
		if err != nil {
			return nil, err
		}
		if draftRevision == "" || actualDraft != draftRevision {
			return nil, persistence.ErrIncomingGroupingConflict
		}
		if err := validateIncomingPartition(visible, draft.Groups); err != nil {
			return nil, err
		}
		confirmed, err := applyIncomingDraft(visible, draft.Groups)
		if err != nil {
			return nil, err
		}
		confirmed = retainUnreadyMembers(current, confirmed)
		confirmed = retainDormantMembers(raw, view.Dormant, confirmed)
		return persistableIncomingGroups(confirmed, view.Locations, view.Files)
	})
	if err != nil {
		return err
	}
	groups.notifyChange()
	return nil
}

func (groups *IncomingGroups) ConfirmActions(ctx context.Context, epoch int64, baseRevision, draftRevision string, actions []IncomingGroupingAction) error {
	if groups == nil || groups.store == nil {
		return fmt.Errorf("incoming grouping store is unavailable")
	}
	err := groups.store.Confirm(ctx, epoch, func(captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup) ([]persistence.IncomingGroupingGroup, error) {
		view, err := incomingGroupingCaptureView(captures, persisted)
		if err != nil {
			return nil, err
		}
		raw, err := reconcileIncomingGroups(view, persisted)
		if err != nil {
			return nil, err
		}
		current := projectActiveIncomingGroups(raw, view.Dormant)
		visible := visibleIncomingGroups(current)
		draft, err := ReplayIncomingGroupingActions(visible, baseRevision, actions)
		if err != nil {
			return nil, err
		}
		actualDraft, err := IncomingGroupsRevision(draft.Groups)
		if err != nil {
			return nil, err
		}
		if draftRevision == "" || actualDraft != draftRevision {
			return nil, persistence.ErrIncomingGroupingConflict
		}
		if err := validateIncomingPartition(visible, draft.Groups); err != nil {
			return nil, err
		}
		confirmed, err := applyIncomingDraft(visible, draft.Groups)
		if err != nil {
			return nil, err
		}
		confirmed = retainUnreadyMembers(current, confirmed)
		confirmed = retainDormantMembers(raw, view.Dormant, confirmed)
		return persistableIncomingGroups(confirmed, view.Locations, view.Files)
	})
	if err != nil {
		return err
	}
	groups.notifyChange()
	return nil
}

type incomingCaptureView struct {
	Files     []IncomingFile
	Locations map[domain.IncomingMemberID][]IncomingLocation
	Ready     map[domain.IncomingMemberID]bool
	Blocked   map[domain.IncomingMemberID]bool
	Pending   map[domain.IncomingMemberID]bool
	// Dormant marks members whose canonical media identity already has a live
	// track_source association. The raw partition keeps them and their exact
	// location fences; only the active read projection hides them.
	Dormant map[domain.IncomingMemberID]bool
}

func incomingFilesFromCaptures(captures []persistence.IncomingGroupingCapture) (incomingCaptureView, error) {
	return buildIncomingCaptureView(context.Background(), captures, pendingIncomingFolders(captures))
}

func pendingIncomingFolders(captures []persistence.IncomingGroupingCapture) map[incomingAnalysisFolder]bool {
	return pendingIncomingFoldersContext(context.Background(), captures)
}

func pendingIncomingFoldersContext(ctx context.Context, captures []persistence.IncomingGroupingCapture) map[incomingAnalysisFolder]bool {
	pending := make(map[incomingAnalysisFolder]bool)
	for _, capture := range captures {
		if ctx.Err() != nil {
			return nil
		}
		if !capture.RootStale && !capture.NonAudioAnalysisSettled && !incomingCaptureReady(capture) {
			pending[incomingDirectFolder(capture.RootID, capture.RelativePath)] = true
		}
	}
	return pending
}

func incomingCaptureReady(capture persistence.IncomingGroupingCapture) bool {
	return capture.VariantID != nil && capture.Ready && capture.CaptureAnalysisID != nil
}

// Scope captures before reading evidence. In particular, a ready duplicate in
// another folder cannot supply tags or readiness for an existing membership.
func incomingGroupingCaptureView(
	captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup,
) (incomingCaptureView, error) {
	return incomingGroupingCaptureViewContext(context.Background(), captures, persisted)
}

// Only the optional diagnostic rebuild has a deadline. The original callers
// still finish their entire projection independently of the observer.
func incomingGroupingCaptureViewContext(
	ctx context.Context, captures []persistence.IncomingGroupingCapture, persisted []persistence.IncomingGroupingGroup,
) (incomingCaptureView, error) {
	pending := pendingIncomingFoldersContext(ctx, captures)
	if err := ctx.Err(); err != nil {
		return incomingCaptureView{}, err
	}
	saved := make(map[domain.IncomingMemberID][]persistence.IncomingGroupingMemberLocation)
	for _, group := range persisted {
		for _, location := range group.Locations {
			if err := ctx.Err(); err != nil {
				return incomingCaptureView{}, err
			}
			saved[location.VariantID] = append(saved[location.VariantID], location)
		}
	}

	// A temporary loss of selected SHA evidence may expose the work's
	// provisional ID. The canonical anchor can still identify an unready
	// member, but only when its saved physical witness also survives.
	scoped := make([]persistence.IncomingGroupingCapture, 0, len(captures))
	surviving := make(map[domain.IncomingMemberID]bool)
	protected := make([]bool, len(captures))
	for i, capture := range captures {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		if capture.RootStale {
			continue
		}
		member := capture.MemberID()
		location := incomingInventoryLocation(capture)
		exact := hasSurvivingLocation(member, saved[member], []IncomingLocation{location})
		provisional := capture.VariantID == nil
		if !exact && provisional && !incomingCaptureReady(capture) && capture.MediaVariantID != nil {
			capture.VariantID = capture.MediaVariantID
			member = capture.MemberID()
			exact = hasSurvivingLocation(member, saved[member], []IncomingLocation{location})
		}
		if exact {
			scoped = append(scoped, capture)
			surviving[member] = true
			protected[i] = true
		}
	}

	folders := make(map[domain.IncomingMemberID]incomingAnalysisFolder)
	for _, capture := range captures {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		if surviving[capture.MemberID()] || capture.RootStale || !incomingCaptureReady(capture) {
			continue
		}
		folder := incomingDirectFolder(capture.RootID, capture.RelativePath)
		prior, selected := folders[capture.MemberID()]
		if !selected || (pending[prior] && !pending[folder]) ||
			(pending[prior] == pending[folder] && folder.less(prior)) {
			folders[capture.MemberID()] = folder
		}
	}
	for i, capture := range captures {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		if folder, selected := folders[capture.MemberID()]; selected && !protected[i] && !capture.RootStale &&
			folder == incomingDirectFolder(capture.RootID, capture.RelativePath) {
			scoped = append(scoped, capture)
		}
	}
	return buildIncomingCaptureView(ctx, scoped, pending)
}

func incomingInventoryLocation(capture persistence.IncomingGroupingCapture) IncomingLocation {
	return IncomingLocation{
		RootID: capture.RootID, WorkID: capture.WorkID, LocationID: capture.LocationID,
		ConfiguredPath: capture.ConfiguredPath, InventoryPath: capture.InventoryPath,
		RelativePath: capture.RelativePath, SizeBytes: capture.SizeBytes, Mtime: normalizedIncomingMtime(capture.Mtime),
	}
}

func buildIncomingCaptureView(
	ctx context.Context, captures []persistence.IncomingGroupingCapture, pendingFolders map[incomingAnalysisFolder]bool,
) (incomingCaptureView, error) {
	filesByID := make(map[domain.IncomingMemberID]*IncomingFile)
	locations := make(map[domain.IncomingMemberID][]IncomingLocation)
	ready := make(map[domain.IncomingMemberID]bool)
	dormant := make(map[domain.IncomingMemberID]bool)
	blocked := make(map[domain.IncomingMemberID]bool)
	pending := make(map[domain.IncomingMemberID]bool)
	for _, capture := range captures {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		// A provisional path blocks its folder, but cannot supply content.
		if capture.VariantID == nil {
			continue
		}
		technicalIdentity, err := incomingTechnicalIdentity(capture)
		if err != nil {
			return incomingCaptureView{}, err
		}
		if capture.Linked {
			dormant[capture.MemberID()] = true
		}
		location := incomingInventoryLocation(capture)
		location.TechnicalIdentity = technicalIdentity
		locations[capture.MemberID()] = append(locations[capture.MemberID()], location)
		folder := incomingDirectFolder(capture.RootID, capture.RelativePath)
		if !capture.RootStale && pendingFolders[folder] {
			blocked[capture.MemberID()] = true
		}
		if !incomingCaptureReady(capture) {
			if !capture.RootStale && !capture.NonAudioAnalysisSettled {
				pending[capture.MemberID()] = true
			}
			continue
		}
		file := filesByID[capture.MemberID()]
		var tags map[string][]string
		if err := json.Unmarshal(capture.Tags, &tags); err != nil {
			return incomingCaptureView{}, fmt.Errorf("decode captured incoming tags: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		identity, err := incomingCaptureIdentity(capture)
		if err != nil {
			return incomingCaptureView{}, err
		}
		displayTags, correction := incomingTagDisplay(tags, capture.TagEncoding)
		if file == nil {
			file = &IncomingFile{VariantID: *capture.VariantID, CaptureAnalysisID: *capture.CaptureAnalysisID, CaptureIdentity: identity, Tags: tags, DisplayTags: displayTags, TagCorrection: correction}
			filesByID[capture.MemberID()] = file
		} else if file.CaptureAnalysisID != *capture.CaptureAnalysisID || file.CaptureIdentity != identity {
			return incomingCaptureView{}, fmt.Errorf("incoming variant has conflicting selected metadata captures")
		}
		file.Locations = append(file.Locations, location)
		ready[capture.MemberID()] = true
	}
	files := make([]IncomingFile, 0, len(filesByID))
	for variantID, file := range filesByID {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		file.Locations = uniqueIncomingLocations(locations[variantID])
		files = append(files, *file)
	}
	for variant := range locations {
		if err := ctx.Err(); err != nil {
			return incomingCaptureView{}, err
		}
		locations[variant] = uniqueIncomingLocations(locations[variant])
	}
	if err := ctx.Err(); err != nil {
		return incomingCaptureView{}, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].VariantID.String() < files[j].VariantID.String() })
	return incomingCaptureView{Files: files, Locations: locations, Ready: ready, Blocked: blocked, Pending: pending, Dormant: dormant}, nil
}

// Membership is projected after applying the same grouping and folder
// readiness rules as refresh. A saved link must not synthesize a new group ID
// or bypass a readiness block that the persisted matching target still sees.
func reconcileActiveIncomingGroups(view incomingCaptureView, persisted []persistence.IncomingGroupingGroup) ([]IncomingGroup, error) {
	current, err := reconcileIncomingGroups(view, persisted)
	if err != nil {
		return current, err
	}
	return projectActiveIncomingGroups(current, view.Dormant), nil
}

func projectActiveIncomingGroups(raw []IncomingGroup, dormant map[domain.IncomingMemberID]bool) []IncomingGroup {
	if len(dormant) == 0 {
		return raw
	}
	current := cloneIncomingGroups(raw)
	isDormant := func(member domain.IncomingMemberID) bool { return dormant[member] }
	for i := range current {
		group := &current[i]
		readyCount := len(group.Members)
		group.Members = slices.DeleteFunc(group.Members, isDormant)
		group.UnreadyMembers = slices.DeleteFunc(group.UnreadyMembers, isDormant)
		group.Revision = persistence.IncomingActiveRevision(group.Revision, readyCount, group.Members)
	}
	trimIncomingDiagnostics(current)
	return current
}

// trimIncomingDiagnostics keeps only diagnostics belonging to the group's
// current members, so a dormant member does not leak through a manual group's
// stored diagnostics.
func trimIncomingDiagnostics(groups []IncomingGroup) {
	for i := range groups {
		members := make(map[domain.IncomingMemberID]bool, len(groups[i].Members)+len(groups[i].UnreadyMembers))
		for _, member := range groups[i].Members {
			members[member] = true
		}
		for _, member := range groups[i].UnreadyMembers {
			members[member] = true
		}
		kept := groups[i].Diagnostics[:0]
		for _, diagnostic := range groups[i].Diagnostics {
			if members[diagnostic.VariantID] {
				kept = append(kept, diagnostic)
			}
		}
		if len(kept) == 0 {
			groups[i].Diagnostics = nil
		} else {
			groups[i].Diagnostics = kept
		}
	}
}

// incomingTagDisplay projects the saved automatic tag-encoding corrections onto
// the raw captured tags for presentation. Tags are never modified, and the
// projection does not participate in grouping or revisions. A missing report,
// an unsupported schema, or one that no longer matches the captured values
// falls back to the raw text rather than failing the read-only snapshot.
func incomingTagDisplay(tags map[string][]string, encoded json.RawMessage) (map[string][]string, *IncomingTagCorrection) {
	if len(tags) == 0 {
		return nil, nil
	}
	display, report, err := tagencoding.ProjectSaved(tags, encoded)
	if err != nil {
		return nil, nil
	}
	automatic, candidates := len(report.Automatic.Entries), len(report.Candidates)
	if automatic == 0 && candidates == 0 {
		return nil, nil
	}
	correction := &IncomingTagCorrection{Automatic: automatic, Candidates: candidates}
	if automatic == 0 {
		return nil, correction
	}
	return display, correction
}

func incomingCaptureIdentity(capture persistence.IncomingGroupingCapture) (string, error) {
	identity := struct {
		MetadataWinner *uuid.UUID             `json:"metadata_winner"`
		ObservedAt     string                 `json:"observed_at"`
		Provenance     json.RawMessage        `json:"provenance"`
		Tags           json.RawMessage        `json:"tags"`
		SHA256         *domain.MediaVariantID `json:"sha256,omitempty"`
	}{capture.MetadataWinner, incomingTimeValue(capture.MetadataObservedAt), capture.MetadataProvenance, capture.Tags, capture.VariantID}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode incoming capture identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func incomingTechnicalIdentity(capture persistence.IncomingGroupingCapture) (string, error) {
	identity := struct {
		Probe              json.RawMessage `json:"probe"`
		ProbeWinner        *uuid.UUID      `json:"probe_winner,omitempty"`
		ProbeVersion       *string         `json:"probe_version,omitempty"`
		ProbePolicy        *int            `json:"probe_policy,omitempty"`
		ProbeInspectedAt   string          `json:"probe_inspected_at,omitempty"`
		Fingerprint        *string         `json:"fingerprint,omitempty"`
		FingerprintID      *uuid.UUID      `json:"fingerprint_winner,omitempty"`
		Duration           *float64        `json:"fingerprint_duration,omitempty"`
		Version            *string         `json:"fingerprint_version,omitempty"`
		Banner             *string         `json:"fingerprint_banner,omitempty"`
		AlgorithmNamespace *string         `json:"fingerprint_algorithm_namespace,omitempty"`
		AlgorithmID        *int16          `json:"fingerprint_algorithm_id,omitempty"`
		CalculatedAt       string          `json:"fingerprint_calculated_at,omitempty"`
		ParserVersion      *int            `json:"fingerprint_parser_version,omitempty"`
	}{capture.ProbeResult, capture.ProbeWinner, capture.ProbeVersion, capture.ProbePolicy, incomingTimeValue(capture.ProbeInspectedAt),
		capture.Fingerprint, capture.FingerprintWinner, capture.FingerprintDuration, capture.FingerprintVersion, capture.FingerprintBanner,
		capture.FingerprintAlgorithmNamespace, capture.FingerprintAlgorithmID, incomingTimeValue(capture.FingerprintCalculatedAt), capture.FingerprintParserVersion}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode incoming technical identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func incomingTimeValue(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func normalizedIncomingMtime(value time.Time) string {
	return fileversion.NormalizeMTime(value).Format(time.RFC3339Nano)
}

func reconcileIncomingGroups(view incomingCaptureView, persisted []persistence.IncomingGroupingGroup) ([]IncomingGroup, error) {
	return reconcileIncomingGroupsWith(view, persisted, func(fresh []IncomingFile) ([]IncomingGroup, error) {
		return groupIncomingFilesWithAlbumSequences(fresh, view.Files, view.Dormant)
	})
}

func reconcileIncomingGroupsWith(
	view incomingCaptureView,
	persisted []persistence.IncomingGroupingGroup,
	groupFresh func([]IncomingFile) ([]IncomingGroup, error),
) ([]IncomingGroup, error) {
	filesByID := incomingFilesByVariant(view.Files)
	occupied := make(map[domain.IncomingMemberID]bool)
	retained := make([]IncomingGroup, 0, len(persisted))
	for _, group := range persisted {
		kept := make([]domain.IncomingMemberID, 0, len(group.Members))
		unready := make([]domain.IncomingMemberID, 0, len(group.UnreadyMembers))
		allMembers := slices.Concat(group.Members, group.UnreadyMembers)
		manualBlocked := false
		for _, member := range allMembers {
			currentLocations, current := view.Locations[member]
			if !current || !hasSurvivingLocation(member, group.Locations, currentLocations) {
				continue
			}
			occupied[member] = true
			// An already ready correction depends on its saved witnesses.
			// A correction still awaiting analysis keeps the folder barrier.
			if group.Manual && (view.Pending[member] || len(group.UnreadyMembers) != 0 && view.Blocked[member]) {
				manualBlocked = true
			}
			if view.Ready[member] {
				if _, hasReadyCapture := filesByID[member]; hasReadyCapture {
					kept = append(kept, member)
					continue
				}
			}
			unready = append(unready, member)
		}
		if manualBlocked {
			unready = append(unready, kept...)
			kept = nil
		}
		if len(kept) == 0 && len(unready) == 0 {
			continue
		}
		sort.Slice(kept, func(i, j int) bool { return kept[i].String() < kept[j].String() })
		sort.Slice(unready, func(i, j int) bool { return unready[i].String() < unready[j].String() })
		revision := group.Revision
		if len(kept) > 0 {
			var err error
			revision, err = incomingGroupRevision(kept, filesByID)
			if err != nil {
				return nil, err
			}
		}
		diagnostics := make([]IncomingGroupingDiagnostic, 0)
		_ = json.Unmarshal(group.Diagnostics, &diagnostics)
		if !group.Manual {
			diagnostics = slices.DeleteFunc(diagnostics, func(diagnostic IncomingGroupingDiagnostic) bool {
				return !slices.Contains(unready, diagnostic.VariantID)
			})
			for _, member := range kept {
				diagnostics = append(diagnostics, incomingEditionDiagnostics(filesByID[member])...)
			}
		}
		sortIncomingDiagnostics(diagnostics)
		retained = append(retained, IncomingGroup{
			ID: group.ID, Revision: revision, Manual: group.Manual,
			Members: kept, UnreadyMembers: unready, Diagnostics: diagnostics,
		})
	}
	trimIncomingDiagnostics(retained)

	fresh := make([]IncomingFile, 0, len(view.Files))
	for _, file := range view.Files {
		if !occupied[domain.MediaMember(file.VariantID)] && !view.Blocked[domain.MediaMember(file.VariantID)] {
			fresh = append(fresh, file)
		}
	}
	derived, err := groupFresh(fresh)
	if err != nil {
		return nil, err
	}
	return append(derived, retained...), nil
}

func visibleIncomingGroups(groups []IncomingGroup) []IncomingGroup {
	visible := make([]IncomingGroup, 0, len(groups))
	for _, group := range groups {
		if len(group.Members) > 0 {
			visible = append(visible, group)
		}
	}
	return visible
}

func retainUnreadyMembers(previous, proposed []IncomingGroup) []IncomingGroup {
	byID := make(map[uuid.UUID]IncomingGroup, len(proposed))
	for _, group := range proposed {
		byID[group.ID] = group
	}
	for _, prior := range previous {
		if len(prior.UnreadyMembers) == 0 {
			continue
		}
		if group, exists := byID[prior.ID]; exists {
			group.UnreadyMembers = append(group.UnreadyMembers, prior.UnreadyMembers...)
			byID[prior.ID] = group
			continue
		}
		byID[prior.ID] = IncomingGroup{ID: prior.ID, Revision: prior.Revision, Manual: prior.Manual, UnreadyMembers: slices.Clone(prior.UnreadyMembers), Diagnostics: prior.Diagnostics}
	}
	result := make([]IncomingGroup, 0, len(byID))
	for _, group := range byID {
		result = append(result, group)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID.String() < result[j].ID.String() })
	return result
}

// retainDormantMembers re-attaches raw membership hidden by a live
// track_source association to the group that owns it. A confirmed draft only
// edits active membership, so dormant members must never be deleted or moved
// merely because their association exists. When the active part of a group was
// reassigned or merged, its dormant members retain the original group identity
// and become invisible until their source identity is unlinked again.
func retainDormantMembers(raw []IncomingGroup, dormant map[domain.IncomingMemberID]bool, confirmed []IncomingGroup) []IncomingGroup {
	if len(dormant) == 0 {
		return confirmed
	}
	byID := make(map[uuid.UUID]IncomingGroup, len(confirmed))
	order := make([]uuid.UUID, 0, len(confirmed))
	for _, group := range confirmed {
		byID[group.ID] = group
		order = append(order, group.ID)
	}
	for _, prior := range raw {
		var ready, unready []domain.IncomingMemberID
		for _, member := range prior.Members {
			if dormant[member] {
				ready = append(ready, member)
			}
		}
		for _, member := range prior.UnreadyMembers {
			if dormant[member] {
				unready = append(unready, member)
			}
		}
		if len(ready) == 0 && len(unready) == 0 {
			continue
		}
		diagnostics := dormantIncomingDiagnostics(prior.Diagnostics, dormant)
		group, exists := byID[prior.ID]
		if exists {
			group.Members = uniqueMembers(append(append([]domain.IncomingMemberID(nil), group.Members...), ready...))
			group.UnreadyMembers = uniqueMembers(append(append([]domain.IncomingMemberID(nil), group.UnreadyMembers...), unready...))
			sort.Slice(group.Members, func(i, j int) bool { return group.Members[i].String() < group.Members[j].String() })
			sort.Slice(group.UnreadyMembers, func(i, j int) bool { return group.UnreadyMembers[i].String() < group.UnreadyMembers[j].String() })
			group.Diagnostics = append(group.Diagnostics, diagnostics...)
			byID[prior.ID] = group
			continue
		}
		byID[prior.ID] = IncomingGroup{
			ID:             prior.ID,
			Revision:       prior.Revision,
			Manual:         prior.Manual,
			Members:        ready,
			UnreadyMembers: unready,
			Diagnostics:    diagnostics,
		}
		order = append(order, prior.ID)
	}
	result := make([]IncomingGroup, 0, len(byID))
	for _, id := range order {
		result = append(result, byID[id])
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID.String() < result[j].ID.String() })
	return result
}

func dormantIncomingDiagnostics(diagnostics []IncomingGroupingDiagnostic, dormant map[domain.IncomingMemberID]bool) []IncomingGroupingDiagnostic {
	var kept []IncomingGroupingDiagnostic
	for _, diagnostic := range diagnostics {
		if dormant[diagnostic.VariantID] {
			kept = append(kept, diagnostic)
		}
	}
	return kept
}

func hasSurvivingLocation(member domain.IncomingMemberID, old []persistence.IncomingGroupingMemberLocation, current []IncomingLocation) bool {
	for _, prior := range old {
		if prior.VariantID != member {
			continue
		}
		for _, location := range current {
			if prior.LocationID == location.LocationID && prior.RootID == location.RootID &&
				prior.ConfiguredPath == location.ConfiguredPath && prior.InventoryPath == location.InventoryPath &&
				prior.RelativePath == location.RelativePath {
				stamp, err := time.Parse(time.RFC3339Nano, location.Mtime)
				if err == nil && fileversion.Same(prior.SizeBytes, prior.Mtime, location.SizeBytes, stamp) {
					return true
				}
			}
		}
	}
	return false
}

func incomingMemberLocations(member domain.IncomingMemberID, locations []IncomingLocation) []persistence.IncomingGroupingMemberLocation {
	result := make([]persistence.IncomingGroupingMemberLocation, 0, len(locations))
	for _, location := range locations {
		stamp, _ := time.Parse(time.RFC3339Nano, location.Mtime)
		result = append(result, persistence.IncomingGroupingMemberLocation{
			VariantID: member, RootID: location.RootID, WorkID: location.WorkID, LocationID: location.LocationID,
			ConfiguredPath: location.ConfiguredPath, InventoryPath: location.InventoryPath,
			RelativePath: location.RelativePath, SizeBytes: location.SizeBytes, Mtime: fileversion.NormalizeMTime(stamp),
		})
	}
	return result
}

func validateIncomingPartition(current, proposed []IncomingGroup) error {
	want := make(map[domain.IncomingMemberID]struct{})
	for _, group := range current {
		for _, member := range group.Members {
			if member == (domain.IncomingMemberID{}) {
				return fmt.Errorf("current incoming grouping contains an invalid member")
			}
			want[member] = struct{}{}
		}
	}
	got := make(map[domain.IncomingMemberID]struct{}, len(want))
	for _, group := range proposed {
		if len(group.Members) == 0 {
			return fmt.Errorf("incoming group draft contains an empty group")
		}
		for _, member := range group.Members {
			if _, exists := want[member]; !exists {
				return fmt.Errorf("incoming group draft contains a new member")
			}
			if _, duplicate := got[member]; duplicate {
				return fmt.Errorf("incoming group draft duplicates a member")
			}
			got[member] = struct{}{}
		}
	}
	if len(got) != len(want) {
		return fmt.Errorf("incoming group draft omits current members")
	}
	return nil
}

func applyIncomingDraft(current, proposed []IncomingGroup) ([]IncomingGroup, error) {
	oldByMembers := make(map[string]IncomingGroup, len(current))
	for _, group := range current {
		oldByMembers[stringsJoinMembers(group.Members)] = group
	}
	result := cloneIncomingGroups(proposed)
	for i := range result {
		result[i].UnreadyMembers = nil
		if old, unchanged := oldByMembers[stringsJoinMembers(result[i].Members)]; unchanged {
			result[i].ID = old.ID
			result[i].Revision = old.Revision
			result[i].Manual = old.Manual
			continue
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return nil, fmt.Errorf("create confirmed manual group identity: %w", err)
		}
		result[i].ID = id
		result[i].Manual = true
	}
	return result, nil
}

func stringsJoinMembers(ids []domain.IncomingMemberID) string { return fmt.Sprint(memberStrings(ids)) }

func persistableIncomingGroups(groups []IncomingGroup, physical map[domain.IncomingMemberID][]IncomingLocation, files []IncomingFile) ([]persistence.IncomingGroupingGroup, error) {
	filesByID := incomingFilesByVariant(files)
	result := make([]persistence.IncomingGroupingGroup, 0, len(groups))
	for _, group := range groups {
		revision := group.Revision
		if len(group.Members) > 0 {
			var err error
			revision, err = incomingGroupRevision(group.Members, filesByID)
			if err != nil {
				return nil, err
			}
		}
		diagnostics, err := json.Marshal(group.Diagnostics)
		if err != nil {
			return nil, fmt.Errorf("encode incoming diagnostics: %w", err)
		}
		locations := make([]persistence.IncomingGroupingMemberLocation, 0)
		allMembers := append(append([]domain.IncomingMemberID(nil), group.Members...), group.UnreadyMembers...)
		for _, member := range allMembers {
			locations = append(locations, incomingMemberLocations(member, physical[member])...)
		}
		result = append(result, persistence.IncomingGroupingGroup{
			ID: group.ID, Manual: group.Manual, Revision: revision,
			Members: append([]domain.IncomingMemberID(nil), group.Members...), UnreadyMembers: append([]domain.IncomingMemberID(nil), group.UnreadyMembers...),
			Diagnostics: diagnostics, Locations: locations,
		})
	}
	return result, nil
}

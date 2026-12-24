package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/compilation"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
)

// IncomingLocation describes one physical inventory location.
type IncomingLocation struct {
	RootID            uuid.UUID
	WorkID            uuid.UUID
	LocationID        uuid.UUID
	ConfiguredPath    string
	InventoryPath     string
	TechnicalIdentity string
	RelativePath      string
	SizeBytes         int64
	Mtime             string
}

// IncomingFile is the service-layer snapshot needed for pure grouping. Tags
// are authoritative captured analysis results; grouping performs no source IO.
// DisplayTags applies the saved automatic tag-encoding corrections and is
// presentation-only: Tags, grouping, and revisions always use the raw values.
type IncomingFile struct {
	VariantID         domain.MediaVariantID
	CaptureAnalysisID uuid.UUID
	CaptureIdentity   string
	Locations         []IncomingLocation
	Tags              map[string][]string
	DisplayTags       map[string][]string
	TagCorrection     *IncomingTagCorrection
}

// IncomingTagCorrection reports the saved tag-encoding corrections for one
// selected capture. Automatic corrections are already reflected in
// IncomingFile.DisplayTags; candidates still require explicit confirmation.
type IncomingTagCorrection struct {
	Automatic  int `json:"automatic"`
	Candidates int `json:"candidates"`
}

type IncomingGroup = domain.IncomingGroup
type IncomingGroupingDiagnostic = domain.IncomingGroupingDiagnostic

type incomingTagFields struct {
	Album       []string `json:"album"`
	Artist      []string `json:"artist"`
	Date        []string `json:"date"`
	Catalog     []string `json:"catalog"`
	Country     []string `json:"country"`
	ReleaseMBID []string `json:"release_mbid"`
}

var incomingTagAliases = map[string]string{
	"ALBUM": "album", "ARTIST": "artist", "ALBUMARTIST": "album_artist", "ALBUM ARTIST": "album_artist", "ALBUM_ARTIST": "album_artist",
	"DATE": "date", "YEAR": "date", "ALBUMDATE": "date",
	"CATALOGNUMBER": "catalog", "CATALOG": "catalog", "CATALOG NO": "catalog",
	"RELEASECOUNTRY": "country", "RELEASE_COUNTRY": "country", "MUSICBRAINZ ALBUM RELEASE COUNTRY": "country", "MUSICBRAINZ_RELEASECOUNTRY": "country", "MUSICBRAINZ_ALBUM_RELEASE_COUNTRY": "country",
	"RELEASEMBID": "release_mbid", "MUSICBRAINZ_ALBUMID": "release_mbid", "MUSICBRAINZ ALBUM ID": "release_mbid", "MUSICBRAINZ_ALBUM_ID": "release_mbid", "MUSICBRAINZ_RELEASEID": "release_mbid",
	"MUSICBRAINZ RELEASE ID": "release_mbid", "MUSICBRAINZ_RELEASE_ID": "release_mbid", "MUSICBRAINZ_RELEASEMBID": "release_mbid",
}

type incomingGroupKey struct {
	Kind    string            `json:"kind"`
	Root    string            `json:"root,omitempty"`
	Folder  string            `json:"folder,omitempty"`
	Variant string            `json:"variant,omitempty"`
	Fields  incomingTagFields `json:"fields,omitempty"`
	MBID    string            `json:"mbid,omitempty"`
	Disc    int               `json:"disc,omitempty"`
}

// GroupIncomingFiles uses a complete track sequence to group a direct
// folder/disc when its album and release evidence permit it. Other files use
// ordinary edition keys within their source folder.
func GroupIncomingFiles(files []IncomingFile) ([]IncomingGroup, error) {
	return groupIncomingFilesWithAlbumSequences(files, files, nil)
}

func groupIncomingFilesWithAlbumSequences(
	fresh, contextFiles []IncomingFile, linked map[domain.IncomingMemberID]bool,
) ([]IncomingGroup, error) {
	if len(fresh) == 0 {
		return nil, nil
	}
	assessments, err := AssessIncomingAlbumSequences(contextFiles)
	if err != nil {
		return nil, err
	}

	eligible := make(map[domain.IncomingMemberID]bool, len(fresh))
	for _, file := range fresh {
		eligible[domain.MediaMember(file.VariantID)] = !linked[domain.MediaMember(file.VariantID)]
	}
	albumSequenceKeys := make(map[domain.IncomingMemberID]incomingGroupKey)
	for _, assessment := range assessments {
		if assessment.Outcome != IncomingAlbumSequenceStrongCandidate {
			continue
		}
		// Assess the whole folder/disc, but only override grouping for a fully fresh, unlinked set.
		if slices.ContainsFunc(assessment.Members, func(member domain.IncomingMemberID) bool { return !eligible[member] }) {
			continue
		}
		key := incomingGroupKey{
			Kind:   "album_sequence",
			Root:   assessment.RootID.String(),
			Folder: assessment.Folder,
			Fields: incomingTagFields{Album: []string{assessment.Album}},
			MBID:   assessment.ReleaseMBID,
			Disc:   assessment.Disc,
		}
		for _, member := range assessment.Members {
			albumSequenceKeys[member] = key
		}
	}
	return groupIncomingFilesByEdition(fresh, albumSequenceKeys)
}

// groupIncomingFilesByEdition uses ordinary edition keys when no overrides are supplied.
func groupIncomingFilesByEdition(
	files []IncomingFile, albumSequenceKeys map[domain.IncomingMemberID]incomingGroupKey,
) ([]IncomingGroup, error) {
	keys := make(map[string][]domain.IncomingMemberID)
	diagnostics := make(map[domain.IncomingMemberID][]IncomingGroupingDiagnostic)
	filesByVariant := make(map[domain.IncomingMemberID]IncomingFile, len(files))
	for _, file := range files {
		if _, exists := filesByVariant[domain.MediaMember(file.VariantID)]; exists {
			return nil, fmt.Errorf("incoming file variant %s is duplicated", domain.MediaMember(file.VariantID))
		}
		folder, err := incomingAlbumSequenceFolder(file)
		if err != nil {
			return nil, err
		}
		locations := make([]IncomingLocation, 0, len(file.Locations))
		for _, location := range file.Locations {
			if incomingDirectFolder(location.RootID, location.RelativePath) == folder {
				locations = append(locations, location)
			}
		}
		file.Locations = locations
		filesByVariant[domain.MediaMember(file.VariantID)] = file
		key, issues := incomingEditionKey(file, folder)
		if albumSequenceKey, ok := albumSequenceKeys[domain.MediaMember(file.VariantID)]; ok {
			key = albumSequenceKey
		}
		diagnostics[domain.MediaMember(file.VariantID)] = issues
		encoded, err := json.Marshal(key)
		if err != nil {
			return nil, fmt.Errorf("encode incoming grouping key: %w", err)
		}
		keys[string(encoded)] = append(keys[string(encoded)], domain.MediaMember(file.VariantID))
	}

	orderedKeys := make([]string, 0, len(keys))
	for key := range keys {
		orderedKeys = append(orderedKeys, key)
	}
	sort.Strings(orderedKeys)
	groups := make([]IncomingGroup, 0, len(orderedKeys))
	for _, encoded := range orderedKeys {
		members := keys[encoded]
		sort.Slice(members, func(i, j int) bool { return members[i].String() < members[j].String() })
		id, err := initialIncomingGroupID(encoded, members, filesByVariant)
		if err != nil {
			return nil, err
		}
		revision, err := incomingGroupRevision(members, filesByVariant)
		if err != nil {
			return nil, err
		}
		group := IncomingGroup{ID: id, Revision: revision, Members: members}
		for _, member := range members {
			group.Diagnostics = append(group.Diagnostics, diagnostics[member]...)
		}
		sortIncomingDiagnostics(group.Diagnostics)
		groups = append(groups, group)
	}
	return groups, nil
}

func incomingEditionKey(file IncomingFile, folder incomingAnalysisFolder) (incomingGroupKey, []IncomingGroupingDiagnostic) {
	fields := incomingFields(file.Tags)
	mbids, invalid := incomingMBIDs(fields.ReleaseMBID)
	// Malformed MBIDs are diagnostics, not edition evidence.
	fields.ReleaseMBID = nil
	key := incomingGroupKey{Kind: "folder", Root: folder.root.String(), Folder: folder.dir, Fields: fields}
	switch {
	case len(mbids) == 1:
		key.Kind, key.MBID = "mbid", mbids[0]
	case len(mbids) > 1:
		key.Kind, key.Variant = "unresolved_mbid", domain.MediaMember(file.VariantID).String()
		key.Fields = incomingTagFields{}
	}
	if folder.root == uuid.Nil {
		key.Variant = domain.MediaMember(file.VariantID).String()
	}
	return key, incomingMBIDDiagnostics(domain.MediaMember(file.VariantID), mbids, invalid)
}

func incomingEditionDiagnostics(file IncomingFile) []IncomingGroupingDiagnostic {
	mbids, invalid := incomingMBIDs(incomingFields(file.Tags).ReleaseMBID)
	return incomingMBIDDiagnostics(domain.MediaMember(file.VariantID), mbids, invalid)
}

func incomingMBIDDiagnostics(variant domain.IncomingMemberID, mbids, invalid []string) []IncomingGroupingDiagnostic {
	var diagnostics []IncomingGroupingDiagnostic
	if len(invalid) > 0 {
		diagnostics = append(diagnostics, IncomingGroupingDiagnostic{
			VariantID: variant, Code: "invalid_release_mbid", Values: invalid,
		})
	}
	if len(mbids) > 1 {
		diagnostics = append(diagnostics, IncomingGroupingDiagnostic{
			VariantID: variant, Code: "multiple_release_mbids", Values: mbids,
		})
	}
	return diagnostics
}

func incomingFields(tags map[string][]string) incomingTagFields {
	values := make(map[string][]string)
	names := make([]string, 0, len(tags))
	for name := range tags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		raw := tags[name]
		canonical, ok := incomingTagAliases[strings.ToUpper(strings.TrimSpace(name))]
		if !ok {
			continue
		}
		for _, value := range raw {
			normalized := normalizeIncomingTag(value)
			if normalized != "" {
				values[canonical] = append(values[canonical], normalized)
			}
		}
		values[canonical] = uniqueStrings(values[canonical])
	}
	albumArtist := values["album_artist"]
	if albumArtist == nil {
		albumArtist = values["artist"]
	}
	return incomingTagFields{Album: values["album"], Artist: albumArtist, Date: values["date"], Catalog: values["catalog"], Country: values["country"], ReleaseMBID: values["release_mbid"]}
}

func normalizeIncomingTag(value string) string {
	return compilation.Normalize(value)
}

func incomingMBIDs(values []string) (valid, invalid []string) {
	seenValid, seenInvalid := make(map[string]bool), make(map[string]bool)
	for _, value := range values {
		id, err := uuid.Parse(strings.TrimSpace(value))
		if err != nil {
			if !seenInvalid[value] {
				invalid = append(invalid, value)
				seenInvalid[value] = true
			}
			continue
		}
		canonical := id.String()
		if !seenValid[canonical] {
			valid = append(valid, canonical)
			seenValid[canonical] = true
		}
	}
	sort.Strings(valid)
	return valid, invalid
}

type incomingAnalysisFolder struct {
	root uuid.UUID
	dir  string
}

func incomingDirectFolder(root uuid.UUID, relativePath string) incomingAnalysisFolder {
	folder := path.Dir(strings.TrimPrefix(path.Clean("/"+relativePath), "/"))
	if folder == "." {
		folder = ""
	}
	return incomingAnalysisFolder{root: root, dir: folder}
}

func (folder incomingAnalysisFolder) less(other incomingAnalysisFolder) bool {
	if folder.root != other.root {
		return folder.root.String() < other.root.String()
	}
	return folder.dir < other.dir
}

// validateIncomingLocation rejects locations whose relative path cannot be
// resolved inside its root. An empty or absolute path and any path that escapes
// the root via ".." are invalid rather than silently normalized by path.Clean.
func validateIncomingLocation(location IncomingLocation) error {
	if location.RelativePath == "" {
		return fmt.Errorf("relative path is required")
	}
	if path.IsAbs(location.RelativePath) {
		return fmt.Errorf("relative path must not be absolute")
	}
	cleaned := path.Clean(location.RelativePath)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("relative path escapes its root")
	}
	return nil
}

func deterministicIncomingGroupID(key incomingGroupKey) uuid.UUID {
	encoded, _ := json.Marshal(key)
	return incomingGroupHashID("melotrove:incoming-group:v1:", encoded)
}

func initialIncomingGroupID(key string, members []domain.IncomingMemberID, files map[domain.IncomingMemberID]IncomingFile) (uuid.UUID, error) {
	type initialMember struct {
		ID        domain.IncomingMemberID `json:"id"`
		Locations []string                `json:"locations"`
	}
	identities := make([]initialMember, 0, len(members))
	for _, member := range members {
		file := files[member]
		locations := make([]string, 0, len(file.Locations))
		for _, location := range file.Locations {
			// Analysis and work selection may change while this physical
			// identity remains in inventory.
			location.WorkID = uuid.Nil
			location.TechnicalIdentity = ""
			encoded, err := json.Marshal(location)
			if err != nil {
				return uuid.Nil, fmt.Errorf("encode initial incoming location: %w", err)
			}
			locations = append(locations, string(encoded))
		}
		sort.Strings(locations)
		identities = append(identities, initialMember{ID: member, Locations: slices.Compact(locations)})
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return uuid.Nil, fmt.Errorf("encode initial incoming membership: %w", err)
	}
	return incomingGroupHashID("melotrove:incoming-group:v2:"+key+"\n", encoded), nil
}

func incomingGroupHashID(domain string, encoded []byte) uuid.UUID {
	hash := sha256.Sum256(append([]byte(domain), encoded...))
	var id uuid.UUID
	copy(id[:], hash[:16])
	id[6] = (id[6] & 0x0f) | 0x50
	id[8] = (id[8] & 0x3f) | 0x80
	return id
}

type incomingMemberIdentity struct {
	Variant   string             `json:"variant"`
	Analysis  string             `json:"analysis"`
	Capture   string             `json:"capture,omitempty"`
	Locations []IncomingLocation `json:"locations"`
}

func incomingFilesByVariant(files []IncomingFile) map[domain.IncomingMemberID]IncomingFile {
	byID := make(map[domain.IncomingMemberID]IncomingFile, len(files))
	for _, file := range files {
		byID[domain.MediaMember(file.VariantID)] = file
	}
	return byID
}

func incomingGroupRevision(members []domain.IncomingMemberID, filesByVariant map[domain.IncomingMemberID]IncomingFile) (string, error) {
	identities := make([]incomingMemberIdentity, 0, len(members))
	for _, member := range members {
		file, ok := filesByVariant[member]
		if !ok {
			continue
		}
		locations := uniqueIncomingLocations(file.Locations)
		sort.Slice(locations, func(i, j int) bool {
			a, b := locations[i], locations[j]
			if a.RootID != b.RootID {
				return a.RootID.String() < b.RootID.String()
			}
			if a.RelativePath != b.RelativePath {
				return a.RelativePath < b.RelativePath
			}
			if a.SizeBytes != b.SizeBytes {
				return a.SizeBytes < b.SizeBytes
			}
			return a.Mtime < b.Mtime
		})
		identities = append(identities, incomingMemberIdentity{Variant: member.String(), Analysis: file.CaptureAnalysisID.String(), Capture: file.CaptureIdentity, Locations: locations})
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return "", fmt.Errorf("encode incoming group revision: %w", err)
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

func uniqueIncomingLocations(locations []IncomingLocation) []IncomingLocation {
	seen := make(map[IncomingLocation]bool, len(locations))
	result := make([]IncomingLocation, 0, len(locations))
	for _, location := range locations {
		if !seen[location] {
			seen[location] = true
			result = append(result, location)
		}
	}
	return result
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// sortIncomingDiagnostics orders diagnostics deterministically by variant then
// code, independent of the order groups or members were visited.
func sortIncomingDiagnostics(diagnostics []IncomingGroupingDiagnostic) {
	sort.Slice(diagnostics, func(i, j int) bool {
		if diagnostics[i].VariantID != diagnostics[j].VariantID {
			return diagnostics[i].VariantID.String() < diagnostics[j].VariantID.String()
		}
		return diagnostics[i].Code < diagnostics[j].Code
	})
}

// incomingDiagnosticsPool indexes every diagnostic in a grouping snapshot by
// the variant it belongs to.
func incomingDiagnosticsPool(groups []IncomingGroup) map[domain.IncomingMemberID][]IncomingGroupingDiagnostic {
	pool := make(map[domain.IncomingMemberID][]IncomingGroupingDiagnostic)
	for _, group := range groups {
		for _, diagnostic := range group.Diagnostics {
			pool[diagnostic.VariantID] = append(pool[diagnostic.VariantID], diagnostic)
		}
	}
	return pool
}

// applyIncomingDiagnostics rewrites each group's diagnostics from its current
// membership so merge/split/move never retain diagnostics of variants the group
// no longer contains and never drop diagnostics of variants it gained.
func applyIncomingDiagnostics(groups []IncomingGroup, pool map[domain.IncomingMemberID][]IncomingGroupingDiagnostic) {
	for i := range groups {
		var diagnostics []IncomingGroupingDiagnostic
		for _, member := range groups[i].Members {
			diagnostics = append(diagnostics, pool[member]...)
		}
		sortIncomingDiagnostics(diagnostics)
		groups[i].Diagnostics = diagnostics
	}
}

func uniqueMembers(values []domain.IncomingMemberID) []domain.IncomingMemberID {
	seen := make(map[domain.IncomingMemberID]bool, len(values))
	result := make([]domain.IncomingMemberID, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

// IncomingGroupDraft is an in-memory correction proposal. These helpers never
// persist or mutate their input groups.
type IncomingGroupDraft struct {
	BaseRevision string
	Groups       []IncomingGroup
}

// IncomingGroupsRevision returns a stable aggregate revision for a grouping
// snapshot, independent of group order.
func IncomingGroupsRevision(groups []IncomingGroup) (string, error) {
	ordered := cloneIncomingGroups(groups)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID.String() < ordered[j].ID.String() })
	identities := make([]struct {
		ID       string   `json:"id"`
		Revision string   `json:"revision"`
		Members  []string `json:"members"`
	}, len(ordered))
	for i, group := range ordered {
		identities[i].ID = group.ID.String()
		identities[i].Revision = group.Revision
		identities[i].Members = memberStrings(group.Members)
	}
	encoded, err := json.Marshal(identities)
	if err != nil {
		return "", fmt.Errorf("encode incoming groups revision: %w", err)
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

func validateIncomingGroupsRevision(groups []IncomingGroup, baseRevision string) error {
	if baseRevision == "" {
		return fmt.Errorf("base group revision is required")
	}
	actual, err := IncomingGroupsRevision(groups)
	if err != nil {
		return err
	}
	if actual != baseRevision {
		return fmt.Errorf("incoming groups revision is stale")
	}
	return nil
}

func DraftIncomingMerge(groups []IncomingGroup, baseRevision string, groupIDs ...uuid.UUID) (IncomingGroupDraft, error) {
	if err := validateIncomingGroupsRevision(groups, baseRevision); err != nil {
		return IncomingGroupDraft{}, err
	}
	diagnostics := incomingDiagnosticsPool(groups)
	selected, rest, err := selectIncomingGroups(groups, groupIDs)
	if err != nil {
		return IncomingGroupDraft{}, err
	}
	if len(selected) < 2 {
		return IncomingGroupDraft{}, fmt.Errorf("merge requires at least two groups")
	}
	merged := selected[0]
	merged.Members = nil
	for _, group := range selected {
		merged.Members = append(merged.Members, group.Members...)
	}
	merged.Members = uniqueMembers(merged.Members)
	sort.Slice(merged.Members, func(i, j int) bool { return merged.Members[i].String() < merged.Members[j].String() })
	merged.ID = deterministicIncomingGroupID(incomingGroupKey{Kind: "manual_merge", Variant: strings.Join(memberStrings(merged.Members), ",")})
	rest = append(rest, merged)
	applyIncomingDiagnostics(rest, diagnostics)
	return IncomingGroupDraft{BaseRevision: baseRevision, Groups: rest}, nil
}

func DraftIncomingSplit(groups []IncomingGroup, baseRevision string, groupID uuid.UUID, memberIDs []domain.IncomingMemberID) (IncomingGroupDraft, error) {
	if err := validateIncomingGroupsRevision(groups, baseRevision); err != nil {
		return IncomingGroupDraft{}, err
	}
	diagnostics := incomingDiagnosticsPool(groups)
	selected, rest, err := selectIncomingGroups(groups, []uuid.UUID{groupID})
	if err != nil {
		return IncomingGroupDraft{}, err
	}
	selectedMembers := make(map[domain.IncomingMemberID]bool, len(memberIDs))
	for _, id := range memberIDs {
		selectedMembers[id] = true
	}
	left, right := make([]domain.IncomingMemberID, 0), make([]domain.IncomingMemberID, 0)
	for _, id := range selected[0].Members {
		if selectedMembers[id] {
			right = append(right, id)
		} else {
			left = append(left, id)
		}
	}
	if len(left) == 0 || len(right) == 0 || len(right) != len(selectedMembers) {
		return IncomingGroupDraft{}, fmt.Errorf("split members must be a non-empty proper subset of the group")
	}
	for _, part := range [][]domain.IncomingMemberID{left, right} {
		group := selected[0]
		group.Members = append([]domain.IncomingMemberID(nil), part...)
		group.ID = deterministicIncomingGroupID(incomingGroupKey{Kind: "manual_split", Variant: strings.Join(memberStrings(part), ",")})
		rest = append(rest, group)
	}
	applyIncomingDiagnostics(rest, diagnostics)
	return IncomingGroupDraft{BaseRevision: baseRevision, Groups: rest}, nil
}

func DraftIncomingMove(groups []IncomingGroup, baseRevision string, memberIDs []domain.IncomingMemberID, targetGroupID uuid.UUID) (IncomingGroupDraft, error) {
	if err := validateIncomingGroupsRevision(groups, baseRevision); err != nil {
		return IncomingGroupDraft{}, err
	}
	diagnostics := incomingDiagnosticsPool(groups)
	if len(memberIDs) == 0 {
		return IncomingGroupDraft{}, fmt.Errorf("move requires members")
	}
	result := cloneIncomingGroups(groups)
	target := -1
	for i := range result {
		if result[i].ID == targetGroupID {
			target = i
			break
		}
	}
	if target < 0 {
		return IncomingGroupDraft{}, fmt.Errorf("target group not found")
	}
	selected := make(map[domain.IncomingMemberID]bool, len(memberIDs))
	for _, id := range memberIDs {
		selected[id] = true
	}
	found := make(map[domain.IncomingMemberID]bool)
	for i := range result {
		kept := result[i].Members[:0]
		for _, id := range result[i].Members {
			if selected[id] {
				found[id] = true
			} else {
				kept = append(kept, id)
			}
		}
		result[i].Members = kept
	}
	if len(found) != len(selected) {
		return IncomingGroupDraft{}, fmt.Errorf("move member not found")
	}
	result[target].Members = append(result[target].Members, memberIDs...)
	result[target].Members = uniqueMembers(result[target].Members)
	sort.Slice(result[target].Members, func(i, j int) bool { return result[target].Members[i].String() < result[target].Members[j].String() })
	filtered := result[:0]
	for _, group := range result {
		if len(group.Members) > 0 {
			filtered = append(filtered, group)
		}
	}
	applyIncomingDiagnostics(filtered, diagnostics)
	return IncomingGroupDraft{BaseRevision: baseRevision, Groups: filtered}, nil
}

func selectIncomingGroups(groups []IncomingGroup, ids []uuid.UUID) ([]IncomingGroup, []IncomingGroup, error) {
	wanted := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	selected, rest := make([]IncomingGroup, 0, len(wanted)), make([]IncomingGroup, 0, len(groups))
	for _, group := range groups {
		if wanted[group.ID] {
			selected = append(selected, cloneIncomingGroups([]IncomingGroup{group})[0])
			delete(wanted, group.ID)
		} else {
			rest = append(rest, cloneIncomingGroups([]IncomingGroup{group})[0])
		}
	}
	if len(wanted) > 0 {
		return nil, nil, fmt.Errorf("group reference not found")
	}
	return selected, rest, nil
}

func cloneIncomingGroups(groups []IncomingGroup) []IncomingGroup {
	result := make([]IncomingGroup, len(groups))
	for i, group := range groups {
		result[i] = group
		result[i].Members = append([]domain.IncomingMemberID(nil), group.Members...)
		result[i].UnreadyMembers = append([]domain.IncomingMemberID(nil), group.UnreadyMembers...)
		result[i].Diagnostics = append([]IncomingGroupingDiagnostic(nil), group.Diagnostics...)
	}
	return result
}

func memberStrings(ids []domain.IncomingMemberID) []string {
	result := make([]string, len(ids))
	for i, id := range ids {
		result[i] = id.String()
	}
	sort.Strings(result)
	return result
}

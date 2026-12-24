package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

// incomingGroupingWriteBatchSize bounds one INSERT statement so a grouping
// replacement never sends an unbounded row set to PostgreSQL.
const incomingGroupingWriteBatchSize = 500

type incomingGroupingGroupWriteRow struct {
	ID          uuid.UUID       `json:"id"`
	Manual      bool            `json:"manual"`
	Revision    string          `json:"revision"`
	Diagnostics json.RawMessage `json:"diagnostics"`
}

type incomingGroupingMemberWriteRow struct {
	GroupID   uuid.UUID               `json:"group_id"`
	VariantID domain.IncomingMemberID `json:"variant_id"`
	Ready     bool                    `json:"ready"`
}

type incomingGroupingLocationWriteRow struct {
	GroupID        uuid.UUID               `json:"group_id"`
	VariantID      domain.IncomingMemberID `json:"variant_id"`
	SourceRootID   uuid.UUID               `json:"source_root_id"`
	LocationID     uuid.UUID               `json:"location_id"`
	ConfiguredPath string                  `json:"configured_path"`
	InventoryPath  string                  `json:"inventory_path"`
	RelativePath   string                  `json:"relative_path"`
	SizeBytes      int64                   `json:"size_bytes"`
	Mtime          time.Time               `json:"mtime"`
}

// incomingGroupingRows is the prepared, pure payload of one grouping
// replacement. Validation and JSON recordset encoding happen in
// prepareIncomingGroupingRows, before the writer transaction, so insert only
// executes bounded statements under the grouping lock.
type incomingGroupingRows struct {
	groupBatches    []string
	memberBatches   []string
	locationBatches []string
}

// prepareIncomingGroupingRows keeps the single-insert contract: diagnostics
// default to an empty array, ready and unready members share one sorted
// identity space, and repeated or nil members are rejected per group. Each
// location fence must carry every identity and path the row stores. Groups and
// locations keep their caller order; members keep the sorted order the
// original point writer used.
func prepareIncomingGroupingRows(groups []IncomingGroupingGroup) (incomingGroupingRows, error) {
	groupRows := make([]incomingGroupingGroupWriteRow, 0, len(groups))
	var memberRows []incomingGroupingMemberWriteRow
	var locationRows []incomingGroupingLocationWriteRow
	for _, group := range groups {
		diagnostics := group.Diagnostics
		if len(diagnostics) == 0 || string(diagnostics) == "null" {
			diagnostics = json.RawMessage(`[]`)
		}
		groupRows = append(groupRows, incomingGroupingGroupWriteRow{
			ID: group.ID, Manual: group.Manual, Revision: group.Revision, Diagnostics: diagnostics,
		})

		members := make([]domain.IncomingMemberID, 0, len(group.Members)+len(group.UnreadyMembers))
		members = append(members, group.Members...)
		members = append(members, group.UnreadyMembers...)
		slices.SortFunc(members, func(left, right domain.IncomingMemberID) int {
			return strings.Compare(left.String(), right.String())
		})
		unready := make(map[domain.IncomingMemberID]bool, len(group.UnreadyMembers))
		for _, member := range group.UnreadyMembers {
			unready[member] = true
		}
		for index, member := range members {
			if member == (domain.IncomingMemberID{}) || index > 0 && member == members[index-1] {
				return incomingGroupingRows{}, fmt.Errorf("incoming group member identity is invalid")
			}
			memberRows = append(memberRows, incomingGroupingMemberWriteRow{
				GroupID: group.ID, VariantID: member, Ready: !unready[member],
			})
		}
		for _, location := range group.Locations {
			if location.VariantID == (domain.IncomingMemberID{}) || location.RootID == uuid.Nil ||
				location.LocationID == uuid.Nil || location.ConfiguredPath == "" || location.InventoryPath == "" ||
				location.RelativePath == "" {
				return incomingGroupingRows{}, fmt.Errorf("incoming group location fence is invalid")
			}
			locationRows = append(locationRows, incomingGroupingLocationWriteRow{
				GroupID: group.ID, VariantID: location.VariantID, SourceRootID: location.RootID,
				LocationID:     location.LocationID,
				ConfiguredPath: location.ConfiguredPath, InventoryPath: location.InventoryPath,
				RelativePath: location.RelativePath, SizeBytes: location.SizeBytes,
				Mtime: fileversion.NormalizeMTime(location.Mtime),
			})
		}
	}

	var rows incomingGroupingRows
	var err error
	if rows.groupBatches, err = encodeIncomingGroupingBatches(groupRows); err != nil {
		return incomingGroupingRows{}, fmt.Errorf("encode incoming group batch: %w", err)
	}
	if rows.memberBatches, err = encodeIncomingGroupingBatches(memberRows); err != nil {
		return incomingGroupingRows{}, fmt.Errorf("encode incoming group member batch: %w", err)
	}
	if rows.locationBatches, err = encodeIncomingGroupingBatches(locationRows); err != nil {
		return incomingGroupingRows{}, fmt.Errorf("encode incoming group location batch: %w", err)
	}
	return rows, nil
}

func encodeIncomingGroupingBatches[T any](rows []T) ([]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	batches := make([]string, 0, (len(rows)+incomingGroupingWriteBatchSize-1)/incomingGroupingWriteBatchSize)
	for start := 0; start < len(rows); start += incomingGroupingWriteBatchSize {
		end := min(start+incomingGroupingWriteBatchSize, len(rows))
		payload, err := json.Marshal(rows[start:end])
		if err != nil {
			return nil, err
		}
		batches = append(batches, string(payload))
	}
	return batches, nil
}

// insert writes the prepared batches as bounded JSON recordsets. Group rows
// come first because both child tables reference them; members come before
// locations because a location references its member.
func (rows incomingGroupingRows) insert(ctx context.Context, tx bun.Tx) error {
	for _, payload := range rows.groupBatches {
		var groupIDs []uuid.UUID
		if err := artistSearchWriteReturning(tx, artistSearchGroupMutation, `INSERT INTO incoming_group (id, manual, revision, diagnostics)
			SELECT batch.id, batch.manual, batch.revision, batch.diagnostics
			FROM jsonb_to_recordset(?::jsonb) AS batch(id uuid, manual boolean, revision text, diagnostics jsonb)`,
			`new.id AS group_id`, `group_id`, payload).Scan(ctx, &groupIDs); err != nil {
			return fmt.Errorf("insert incoming group: %w", err)
		}
		if err := notifyIncomingGroups(ctx, tx, true, true, groupIDs...); err != nil {
			return err
		}
	}
	for _, payload := range rows.memberBatches {
		if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `INSERT INTO incoming_group_member (group_id, variant_id, ready)
			SELECT batch.group_id, decode(replace(batch.variant_id, '-', ''), 'hex'), batch.ready
			FROM jsonb_to_recordset(?::jsonb) AS batch(group_id uuid, variant_id text, ready boolean)`, payload).Exec(ctx); err != nil {
			return fmt.Errorf("insert incoming group member: %w", err)
		}
	}
	for _, payload := range rows.locationBatches {
		if _, err := artistSearchWrite(tx, artistSearchGroupChildMutation, `INSERT INTO incoming_group_member_location
			(group_id, variant_id, source_root_id, location_id, configured_path, inventory_path, relative_path, size_bytes, mtime)
			SELECT batch.group_id, decode(replace(batch.variant_id, '-', ''), 'hex'), batch.source_root_id, batch.location_id,
				batch.configured_path, batch.inventory_path, batch.relative_path, batch.size_bytes, batch.mtime
			FROM jsonb_to_recordset(?::jsonb) AS batch(group_id uuid, variant_id text, source_root_id uuid,
				location_id uuid, configured_path text, inventory_path text, relative_path text, size_bytes bigint, mtime timestamptz)`, payload).Exec(ctx); err != nil {
			return fmt.Errorf("insert incoming group location fence: %w", err)
		}
	}
	return nil
}

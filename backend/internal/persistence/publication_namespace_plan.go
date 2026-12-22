package persistence

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
)

// ErrPublicationNamespaceChanged means a native namespace plan must be made
// again from fresh claims. It is also an admission conflict.
var ErrPublicationNamespaceChanged = fmt.Errorf("publication namespace changed: %w", ErrPublicationAdmissionConflict)

type publicationNamespaceConflict struct {
	cause  error
	reason string
}

func (err publicationNamespaceConflict) Error() string { return err.cause.Error() }
func (err publicationNamespaceConflict) Unwrap() error { return err.cause }

// PublicationNamespacePlan witnesses the identities observed by native planning
// and the complete sibling sets under parents where it selected new keys.
type PublicationNamespacePlan struct {
	claims   map[PublicationNamespaceNode]uuid.UUID
	siblings map[string][]string
}

// CapturePublicationNamespacePlan must receive the full snapshot of claims used
// to plan manifest, not a later read or only the claims selected in the manifest.
func CapturePublicationNamespacePlan(manifest []PublicationNamespaceNode, claims []PublicationNamespaceClaim) *PublicationNamespacePlan {
	plan := &PublicationNamespacePlan{
		claims:   make(map[PublicationNamespaceNode]uuid.UUID, len(manifest)),
		siblings: make(map[string][]string),
	}
	byKey := make(map[string]PublicationNamespaceNode, len(manifest))
	for _, node := range manifest {
		byKey[node.CanonicalKey] = node
		plan.claims[node] = uuid.Nil
	}
	for _, claim := range claims {
		if node, planned := byKey[claim.CanonicalKey]; planned {
			plan.claims[node] = claim.ID
		}
	}
	for _, node := range manifest {
		if plan.claims[node] == uuid.Nil {
			plan.siblings[parentPath(node.RelativePath)] = nil
		}
	}
	for _, claim := range claims {
		parent := parentPath(claim.RelativePath)
		if siblings, ok := plan.siblings[parent]; ok {
			plan.siblings[parent] = append(siblings, claim.ID.String())
		}
	}
	for _, siblings := range plan.siblings {
		slices.Sort(siblings)
	}
	return plan
}

func fencePublicationNamespacePlan(ctx context.Context, tx bun.Tx, request PublicationAdmission) error {
	plan := request.NamespacePlan
	if plan == nil {
		return nil
	}
	// Acquire all relevant parent write fences in the same order, before
	// inserting any claims. Established keys do not fence their parents.
	for _, parent := range slices.Sorted(maps.Keys(plan.siblings)) {
		// Read the sibling set and revision in one statement snapshot. If
		// another creator commits while the write waits, the CAS sees its
		// newer revision rather than relying on that earlier snapshot.
		var siblingsMatch, revisionAdvanced bool
		err := tx.NewRaw(`WITH target AS (
			SELECT ?::uuid AS epoch, ?::text COLLATE "C" AS parent_path
		), scope AS (
			SELECT epoch,parent_path,sha256(replace(parent_path,chr(92),repeat(chr(92),2))::bytea) AS parent_digest
			FROM target
		), observed AS (
			SELECT scope.epoch,scope.parent_digest,COALESCE(previous.revision,0) AS revision
			FROM scope LEFT JOIN publication_namespace_parent_revision previous USING (epoch,parent_digest)
			WHERE ARRAY(
				SELECT c.id FROM publication_namespace_claim c
				WHERE c.epoch=scope.epoch
					AND sha256(replace(regexp_replace(c.relative_path COLLATE "C",'(^|/)[^/]*$',''),chr(92),repeat(chr(92),2))::bytea)=scope.parent_digest
					AND regexp_replace(c.relative_path COLLATE "C",'(^|/)[^/]*$','')=scope.parent_path
				ORDER BY c.id
			)=COALESCE(?::uuid[],'{}'::uuid[])
		), bumped AS (
			INSERT INTO publication_namespace_parent_revision AS p (epoch,parent_digest,revision)
			SELECT epoch,parent_digest,revision+1 FROM observed
			ON CONFLICT (epoch,parent_digest) DO UPDATE SET revision=EXCLUDED.revision
			WHERE p.revision=EXCLUDED.revision-1
			RETURNING 1
		)
		SELECT EXISTS(SELECT 1 FROM observed), EXISTS(SELECT 1 FROM bumped)`,
			request.ExpectedEpoch, parent, pgdialect.Array(plan.siblings[parent])).Scan(ctx, &siblingsMatch, &revisionAdvanced)
		if err != nil {
			return fmt.Errorf("admit publication: fence namespace parent: %w", err)
		}
		if !siblingsMatch {
			return publicationNamespaceConflict{ErrPublicationNamespaceChanged, "namespace_sibling_set_changed"}
		}
		if !revisionAdvanced {
			return publicationNamespaceConflict{ErrPublicationNamespaceChanged, "namespace_sibling_revision_cas"}
		}
	}
	return nil
}

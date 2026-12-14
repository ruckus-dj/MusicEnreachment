package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/uptrace/bun"
)

func validatePublicationRewriteNamespace(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, relativePath string) error {
	return checkPublicationRewriteNamespace(ctx, tx, attempt, relativePath, true)
}

func checkPublicationRewriteNamespace(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, relativePath string, lock bool) error {
	var manifest struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}
	if decodeStrictJSON(attempt.NamespaceManifest, &manifest) != nil || manifest.Version != 1 || validatePublicationManifest(manifest.Nodes) != nil {
		return sql.ErrNoRows
	}
	var target *PublicationNamespaceNode
	for _, node := range manifest.Nodes {
		if node.NodeKind == "file" && node.RelativePath == relativePath {
			if target != nil {
				return sql.ErrNoRows
			}
			copy := node
			target = &copy
		}
	}
	if target == nil {
		return sql.ErrNoRows
	}
	return checkPublicationTargetNamespace(ctx, tx, attempt, target.CanonicalKey, relativePath, lock)
}

func validatePublicationTargetNamespace(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, targetCanonicalKey, targetRelativePath string) error {
	return checkPublicationTargetNamespace(ctx, tx, attempt, targetCanonicalKey, targetRelativePath, true)
}

func checkPublicationTargetNamespace(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, targetCanonicalKey, targetRelativePath string, lock bool) error {
	var manifest struct {
		Version int                        `json:"version"`
		Nodes   []PublicationNamespaceNode `json:"nodes"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(attempt.NamespaceManifest)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&manifest) != nil || decoder.Decode(new(any)) != io.EOF || manifest.Version != 1 || validatePublicationManifest(manifest.Nodes) != nil {
		return sql.ErrNoRows
	}
	var target *PublicationNamespaceNode
	for n := range manifest.Nodes {
		if manifest.Nodes[n].CanonicalKey == targetCanonicalKey && manifest.Nodes[n].RelativePath == targetRelativePath && manifest.Nodes[n].NodeKind == "file" {
			target = &manifest.Nodes[n]
		}
	}
	if target == nil {
		return sql.ErrNoRows
	}
	keys := []string{targetCanonicalKey}
	for parent := parentPath(targetCanonicalKey); parent != ""; parent = parentPath(parent) {
		keys = append(keys, parent)
	}
	// Match namespace admission and retirement: ancestors before the leaf.
	slices.Reverse(keys)
	for _, key := range keys {
		var node *PublicationNamespaceNode
		for _, n := range manifest.Nodes {
			if n.CanonicalKey == key {
				copy := n
				node = &copy
			}
		}
		if node == nil || (key != targetCanonicalKey && node.NodeKind != "dir") || (key == targetCanonicalKey && node.NodeKind != "file") {
			return sql.ErrNoRows
		}
		digest := sha256.Sum256([]byte(key))
		var claim PublicationNamespaceClaim
		mode := "UPDATE"
		if key != targetCanonicalKey {
			// The ancestor's identity is read-only. Independent files in the
			// same album or artist directory can pin the same ancestor.
			mode = "SHARE"
		}
		query := tx.NewSelect().Model(&claim).Where("epoch=? AND key_digest=?", attempt.Epoch, digest[:])
		if lock {
			query.For(mode)
		}
		err := query.Scan(ctx)
		if err != nil {
			return err
		}
		if claim.CanonicalKey != key || claim.RelativePath != node.RelativePath || claim.NodeKind != node.NodeKind {
			return sql.ErrNoRows
		}
		if node.NodeKind == "file" {
			if claim.OwnerPositionID == nil {
				return sql.ErrNoRows
			}
			if *claim.OwnerPositionID != attempt.PositionID {
				// A same-path cross-position install keeps the predecessor as
				// the claim owner until settlement. It is accepted only through
				// the exact durable adoption receipt, never by owner relaxation.
				adopted, err := publicationNamespaceAdoptionProvesClaim(ctx, tx, attempt, claim)
				if err != nil {
					return err
				}
				if !adopted {
					return sql.ErrNoRows
				}
			}
		} else if claim.OwnerPositionID != nil {
			return sql.ErrNoRows
		}
		if node.NodeKind == "dir" && (claim.DirectoryScopeKey == nil || *claim.DirectoryScopeKey != node.DirectoryScope) {
			return sql.ErrNoRows
		}
		if node.NodeKind == "file" && claim.DirectoryScopeKey != nil {
			return sql.ErrNoRows
		}
		var reserved int
		reservation := `SELECT 1 FROM publication_namespace_reservation WHERE namespace_claim_id=? AND position_id=? AND generation=?`
		if lock {
			reservation += ` FOR SHARE`
		}
		if err := tx.NewRaw(reservation,
			claim.ID, attempt.PositionID, attempt.CandidateGeneration).Scan(ctx, &reserved); err != nil {
			return err
		}
	}
	return nil
}

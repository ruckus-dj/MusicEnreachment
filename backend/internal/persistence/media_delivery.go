package persistence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/uptrace/bun"
)

type mediaCheckpoint struct {
	Stage     string `json:"stage"`
	Outcome   string `json:"outcome"`
	Version   string `json:"version"`
	Config    string `json:"config"`
	Policy    string `json:"policy"`
	Front     string `json:"front"`
	CAA       string `json:"caa"`
	Original  string `json:"original"`
	Remaining int    `json:"remaining"`
}

type mediaDeliveryKey struct{}

type mediaDelivery struct {
	db      *bun.DB
	client  RiverInserter
	job     *rivertype.JobRow
	album   bool
	kind    string
	mbid    string
	op      uuid.UUID
	attempt int
	check   mediaCheckpoint
	moved   bool
}

var (
	ErrMediaHandoff = errors.New("media lookup handed off")
	ErrMediaStorage = errors.New("media checkpoint unavailable")
)

func mediaFrom(ctx context.Context) *mediaDelivery {
	d, _ := ctx.Value(mediaDeliveryKey{}).(*mediaDelivery)
	return d
}

func MediaDeliveryID(ctx context.Context) int64 {
	if d := mediaFrom(ctx); d != nil {
		return d.job.ID
	}
	return 0
}

func MediaTransferred(ctx context.Context) bool {
	d := mediaFrom(ctx)
	return d != nil && d.moved
}

func mediaDigest(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

// The owner is the original media job until both its ACK (or loss) and the
// provider outcome are known. A redelivery of that owner must only ACK.
func WithMediaDelivery(ctx context.Context, db *bun.DB, client RiverInserter, job *rivertype.JobRow) (context.Context, error) {
	d := &mediaDelivery{db: db, client: client, job: job, kind: "release"}
	switch job.Kind {
	case (LibraryArtistPhotoArgs{}).Kind():
		var a LibraryArtistPhotoArgs
		if json.Unmarshal(job.EncodedArgs, &a) != nil || job.Queue != LibraryArtistPhotoQueue {
			return ctx, ErrMediaStorage
		}
		d.kind, d.mbid = "artist", a.ArtistMBID
	case (LibraryEditionArtworkArgs{}).Kind():
		var a LibraryEditionArtworkArgs
		if json.Unmarshal(job.EncodedArgs, &a) != nil || job.Queue != LibraryReleaseCoversQueue {
			return ctx, ErrMediaStorage
		}
		if a.GalleryRetry != nil {
			return ctx, nil
		}
		d.mbid = a.ReleaseMBID
	case (AutomaticAlbumFirstCoverArgs{}).Kind():
		var a AutomaticAlbumFirstCoverArgs
		if json.Unmarshal(job.EncodedArgs, &a) != nil || job.Queue != LibraryFirstCoversQueue && job.Queue != LibraryReleaseCoversQueue {
			return ctx, ErrMediaStorage
		}
		if a.Fallback || a.EditionID == uuid.Nil {
			return ctx, nil
		}
		d.album, d.mbid = true, a.EditionID.String()
	default:
		return ctx, nil
	}
	if job.AttemptedAt == nil || job.Attempt < 1 || job.MaxAttempts < job.Attempt || job.ID < 1 {
		return ctx, ErrMediaStorage
	}
	owner := `river_job j LEFT JOIN library_artwork_delivery d ON j.id=d.river_job_id AND j.kind=d.job_kind AND j.args=d.job_args`
	filter := " AND (d.river_job_id IS NOT NULL OR NOT jsonb_exists(j.metadata,'media_handoff'))"
	if d.album {
		filter = ""
		owner = `publication_automatic_album_cover_demand d JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
			JOIN river_job j ON j.id=d.job_id AND NOT d.exhausted AND NOT d.fallback
			AND j.args->>'apply_operation_id'=d.apply_operation_id::text AND j.args->>'delivery'=d.album_delivery::text
			AND j.args->>'release_id'=album.release_id::text AND j.args->>'position_id'=d.position_id::text
			AND j.args->>'edition_id'=d.edition_id::text AND ` + automaticAlbumDispatchPositionAvailableSQL
	}
	var raw []byte
	err := db.NewRaw(`SELECT d.mb_checkpoint, d.mb_operation_id, COALESCE(d.mb_attempt,0) FROM `+owner+`
		WHERE j.id=? AND j.kind=? AND j.queue=? AND j.args=?::jsonb AND j.state='running'
		AND NOT jsonb_exists(j.metadata,'cancel_attempted_at')
		AND j.attempt=? AND j.attempted_at=?`+filter, job.ID, job.Kind, job.Queue, string(job.EncodedArgs), job.Attempt, job.AttemptedAt).
		Scan(ctx, &raw, &d.op, &d.attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, ErrMediaHandoff
	}
	if err != nil {
		return ctx, err
	}
	if len(raw) != 0 {
		if json.Unmarshal(raw, &d.check) != nil {
			return ctx, ErrMediaStorage
		}
		if d.check.Stage != "resume" {
			return ctx, ErrMediaHandoff
		}
		if job.Attempt > 1 {
			// Catch up after a rescued execution that did not return to middleware.
			if err := d.limitAttempts(ctx, job.MaxAttempts-job.Attempt+1); err != nil {
				return ctx, err
			}
		}
	} else {
		d.check.CAA = "unvisited"
	}
	return context.WithValue(ctx, mediaDeliveryKey{}, d), nil
}

// An absolute bound is idempotent on duplicate settlement and never refunds
// an attempt when a claim is replayed.
func (d *mediaDelivery) limitAttempts(ctx context.Context, remaining int) error {
	j, owner := d.job, d.owner()
	result, err := d.db.ExecContext(ctx, `UPDATE `+owner.table+` SET mb_checkpoint=jsonb_set(mb_checkpoint,'{remaining}',
		to_jsonb(LEAST((mb_checkpoint->>'remaining')::int,?::int)))
		WHERE `+owner.id+`=? AND mb_checkpoint->>'stage'='resume' AND mb_operation_id=? AND mb_attempt=?
		AND EXISTS (SELECT 1 FROM river_job WHERE id=? AND state='running' AND attempt=? AND attempted_at=?)`,
		remaining, j.ID, d.op, d.attempt, j.ID, j.Attempt, j.AttemptedAt)
	if err != nil {
		return err
	}
	return requireRowsAffected(result, 1, "record remaining media attempts")
}

// Persist the spent attempt before River can acknowledge failure and prune
// its row. Snoozes and successful handoffs never enter this path.
func FailMediaDelivery(ctx context.Context) error {
	d := mediaFrom(ctx)
	if d == nil || d.check.Stage != "resume" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if left := d.job.MaxAttempts - d.job.Attempt; left > 0 {
		return d.limitAttempts(ctx, left)
	}
	if !d.album {
		return FinishMediaDelivery(ctx)
	}
	// The automatic worker normally settled the demand itself. Only an
	// uncommitted last failure still owes the existing terminal fallback.
	var a AutomaticAlbumFirstCoverArgs
	if json.Unmarshal(d.job.EncodedArgs, &a) != nil {
		return ErrMediaStorage
	}
	return d.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var current bool
		if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM publication_automatic_album_cover_demand
			WHERE job_id=? AND mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'='resume' FOR UPDATE)`,
			d.job.ID, d.op, d.attempt).Scan(ctx, &current); err != nil || !current {
			return err
		}
		row, scope, err := readAutomaticAlbumDispatchSnapshot(ctx, tx, a.ApplyOperationID, a.Delivery)
		if err != nil || row == nil || len(scope) == 0 || row.ReleaseID != a.ReleaseID {
			return err
		}
		demand := row.FirstCoverDemand
		if demand == nil || demand.MediaStage != "resume" || demand.JobID != d.job.ID ||
			demand.MediaOp != d.op || demand.MediaTry != d.attempt || demand.EditionID != a.EditionID || demand.PositionID != a.PositionID {
			return nil
		}
		if err := tx.NewRaw(`SELECT EXISTS (SELECT FROM river_job WHERE id=? AND state='running'
			AND NOT jsonb_exists(metadata,'cancel_attempted_at') AND attempt=? AND attempted_at=? FOR UPDATE)`,
			d.job.ID, d.job.Attempt, d.job.AttemptedAt).Scan(ctx, &current); err != nil || !current {
			return err
		}
		return insertAutomaticFirstCoverDelivery(ctx, tx, row, demand.PositionID, demand.EditionID, true, d.client)
	})
}

func (d *mediaDelivery) owner() mediaOwner {
	if d.album {
		return albumMedia
	}
	return libraryMedia
}

// Check the owner again at the write boundary. A reader may have spent the
// entire provider timeout outside the transaction since its eligibility read.
func guardMediaWrite(ctx context.Context, tx bun.Tx) error {
	d := mediaFrom(ctx)
	if d == nil {
		return nil
	}
	j := d.job
	var current bool
	if err := tx.NewRaw(`SELECT EXISTS (SELECT 1 FROM river_job WHERE id=? AND kind=? AND queue=? AND args=?::jsonb
		AND state='running' AND NOT jsonb_exists(metadata,'cancel_attempted_at')
		AND attempt=? AND attempted_at=?)`, j.ID, j.Kind, j.Queue, string(j.EncodedArgs),
		j.Attempt, j.AttemptedAt).Scan(ctx, &current); err != nil {
		return err
	}
	if !current {
		return ErrCoverFrontStale
	}
	if d.check.Stage == "resume" {
		var identity string
		if err := tx.NewRaw(`SELECT setting_value FROM app_setting WHERE setting_name='musicbrainz_config_identity'`).Scan(ctx, &identity); err != nil {
			return err
		}
		if mediaDigest(identity) != d.check.Config {
			return ErrCoverFrontStale
		}
	}
	if d.album {
		var a AutomaticAlbumFirstCoverArgs
		if json.Unmarshal(j.EncodedArgs, &a) != nil {
			return ErrMediaStorage
		}
		linked, ok, err := readReleaseMusicBrainzReleaseID(ctx, tx, a.ReleaseID)
		if err != nil {
			return err
		}
		if !ok || linked != d.mbid {
			return ErrPublicationAlbumEditionChanged
		}
		err = tx.NewRaw(`SELECT EXISTS (SELECT FROM publication_automatic_album_cover_demand d
			JOIN publication_automatic_album album USING (apply_operation_id,album_delivery)
			WHERE d.job_id=? AND d.apply_operation_id=? AND d.album_delivery=? AND d.position_id=? AND d.edition_id=?
			AND album.release_id=? AND NOT d.exhausted AND NOT d.fallback
			AND NOT EXISTS (SELECT FROM release_publication_cover c WHERE c.release_id=album.release_id AND c.mode='manual')
			AND `+automaticAlbumDispatchPositionAvailableSQL+")", j.ID, a.ApplyOperationID, a.Delivery, a.PositionID,
			a.EditionID, a.ReleaseID).Scan(ctx, &current)
		if err != nil {
			return err
		}
		if !current {
			return ErrCoverFrontStale
		}
	}
	if d.kind == "artist" {
		var a LibraryArtistPhotoArgs
		if json.Unmarshal(j.EncodedArgs, &a) != nil {
			return ErrMediaStorage
		}
		repo := LibraryRepository{db: tx}
		binding, err := repo.ReadLibraryArtistPhotoBinding(ctx, a.ArtistID)
		if err != nil {
			return err
		}
		if !binding.ArtistExists || CanonicalMusicBrainzArtistMBID(binding.ProviderKeys) != d.mbid {
			return ErrCoverFrontStale
		}
		var policy string
		if err := tx.NewRaw(`SELECT COALESCE((SELECT setting_value FROM app_setting WHERE setting_name=?),'')`,
			settings.MediaPolicyKey).Scan(ctx, &policy); err != nil {
			return err
		}
		values := map[string]string{}
		if policy != "" {
			values[settings.MediaPolicyKey] = policy
		}
		p, err := settings.ParseMediaPolicy(values)
		if err != nil || mediaDigest("", strings.Join(p.ArtistImages, ",")) != d.check.Policy {
			return ErrCoverFrontStale
		}
	}
	return nil
}

// MediaPolicy binds the evidence to the exact order and the front write fence.
func MediaPolicy(ctx context.Context, order []string) error {
	d := mediaFrom(ctx)
	if d == nil {
		return nil
	}
	g := currentFrontGuard(ctx)
	policy := mediaDigest(g.policy, strings.Join(order, ","))
	front := mediaDigest(d.mbid, g.checkpoint)
	if d.check.Stage == "resume" && (d.check.Policy != policy || d.check.Front != front) {
		return ErrCoverFrontStale
	}
	d.check.Policy, d.check.Front = policy, front
	return nil
}

// Recording our own error changes front evidence. Advance only this execution's fence
// while the guarded front row is still locked by the same transaction.
func advanceMediaFront(ctx context.Context, tx bun.Tx, mbid string) error {
	d := mediaFrom(ctx)
	if d == nil || d.check.Stage != "resume" {
		return nil
	}
	var checkpoint string
	if err := tx.NewRaw(`SELECT `+frontCheckpointSQL+` FROM cover_art_archive_release r WHERE release_mbid=?`, mbid).Scan(ctx, &checkpoint); err != nil {
		return err
	}
	j, owner := d.job, d.owner()
	result, err := tx.ExecContext(ctx, `UPDATE `+owner.table+` d SET mb_checkpoint=jsonb_set(mb_checkpoint,'{front}',to_jsonb(?::text))
		FROM river_job j WHERE d.`+owner.id+`=j.id AND j.id=? AND j.attempt=? AND j.attempted_at=? AND j.state='running'
		AND NOT jsonb_exists(j.metadata,'cancel_attempted_at') AND d.mb_operation_id=? AND d.mb_attempt=?
		AND d.mb_checkpoint->>'stage'='resume' AND d.mb_checkpoint->>'front'=?`,
		mediaDigest(mbid, checkpoint), j.ID, j.Attempt, j.AttemptedAt, d.op, d.attempt, d.check.Front)
	if err != nil {
		return err
	}
	applied, err := coverArtArchiveWriteApplied(result)
	if err == nil && !applied {
		return ErrCoverFrontStale
	}
	return err
}

func MediaArchiveResult(ctx context.Context) (string, string) {
	if d := mediaFrom(ctx); d != nil {
		return d.check.CAA, d.check.Original
	}
	return "unvisited", ""
}

func RecordMediaArchive(ctx context.Context, unresolved bool, original string) error {
	d := mediaFrom(ctx)
	if d == nil {
		return nil
	}
	d.check.Original, d.check.CAA = original, "absent"
	if unresolved {
		d.check.CAA = "unresolved"
	}
	if d.check.Stage != "resume" {
		// In the CAA-first order the transfer itself persists this proof.
		return nil
	}
	// In the Apple-first order a later front write or settlement may fail.
	// A repeated media delivery must not repeat the completed archive step.
	j, owner := d.job, d.owner()
	result, err := d.db.ExecContext(ctx, `UPDATE `+owner.table+` d SET mb_checkpoint=mb_checkpoint ||
		jsonb_build_object('caa',?::text,'original',?::text) FROM river_job j
		WHERE d.`+owner.id+`=j.id AND j.id=? AND j.attempt=? AND j.attempted_at=? AND j.state='running'
		AND mb_operation_id=? AND mb_attempt=? AND mb_checkpoint->>'stage'='resume'
		AND mb_checkpoint->>'caa'='unvisited'`, d.check.CAA, original, j.ID, j.Attempt, j.AttemptedAt, d.op, d.attempt)
	if err != nil {
		return errors.Join(ErrMediaStorage, err)
	}
	if err := requireRowsAffected(result, 1, "record media archive result"); err != nil {
		return errors.Join(ErrMediaStorage, err)
	}
	return nil
}

// An empty payload with handled=true and no error denotes a saved refusal.
// Neither outcome permits a fresh lookup in this delivery.
func MediaLookupResult(ctx context.Context, identity, kind, mbid string) ([]byte, bool, error) {
	d := mediaFrom(ctx)
	if d == nil || d.check.Stage != "resume" {
		return nil, false, nil
	}
	if d.kind != kind || d.mbid != mbid || d.check.Config != mediaDigest(identity) {
		return nil, true, ErrCoverFrontStale
	}
	if d.check.Outcome == "failure" {
		return nil, true, nil
	}
	raw, err := ReadMediaLookupVersion(ctx, d.db, d.op, d.attempt, d.check.Version, identity, kind, mbid)
	var relations struct {
		Items json.RawMessage `json:"relations"`
	}
	if err != nil || json.Unmarshal(raw, &relations) != nil || len(relations.Items) == 0 {
		return nil, true, errors.Join(ErrMediaStorage, err)
	}
	return raw, true, nil
}

func DeferMediaLookup(ctx context.Context, source uuid.UUID, identity, kind, mbid string, cutoff time.Time) error {
	d := mediaFrom(ctx)
	if d == nil || d.kind != kind || d.mbid != mbid || d.check.Stage != "" || d.check.Policy == "" {
		return ErrMediaStorage
	}
	j := d.job
	c := d.check
	c.Stage, c.Outcome, c.Config = "waiting", "pending", mediaDigest(identity)
	c.Remaining = j.MaxAttempts - j.Attempt + 1
	raw, err := json.Marshal(c)
	if err != nil {
		return ErrMediaStorage
	}
	err = d.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		op, attempt, err := AttachMediaLookup(ctx, tx, d.client, source, identity, kind, mbid, j.ID, cutoff)
		if err != nil {
			return err
		}
		if kind == "release" {
			if err := guardFrontWrite(ctx, tx, mbid); err != nil {
				return err
			}
		} else if err := guardMediaWrite(ctx, tx); err != nil {
			return err
		}
		table, match := "library_artwork_delivery", "d.river_job_id=j.id AND d.job_kind=j.kind AND d.job_args=j.args"
		if !d.album {
			if _, err := tx.ExecContext(ctx, `INSERT INTO library_artwork_delivery(river_job_id,job_kind,job_args,priority)
				SELECT id,kind,args,priority FROM river_job WHERE id=? AND NOT jsonb_exists(metadata,'media_handoff')
				ON CONFLICT (river_job_id) DO NOTHING`, j.ID); err != nil {
				return err
			}
		}
		if d.album {
			table = "publication_automatic_album_cover_demand"
			match = `d.job_id=j.id AND NOT d.exhausted AND NOT d.fallback AND d.edition_id::text=j.args->>'edition_id'
				AND d.position_id::text=j.args->>'position_id' AND d.apply_operation_id::text=j.args->>'apply_operation_id'
				AND d.album_delivery::text=j.args->>'delivery' AND EXISTS (SELECT 1 FROM publication_automatic_album album
					WHERE album.apply_operation_id=d.apply_operation_id AND album.album_delivery=d.album_delivery
					AND album.release_id::text=j.args->>'release_id' AND ` + automaticAlbumDispatchPositionAvailableSQL + ")"
		}
		result, err := tx.ExecContext(ctx, `UPDATE `+table+` d SET mb_operation_id=?,mb_attempt=?,mb_checkpoint=?::jsonb
			FROM river_job j WHERE `+match+` AND d.mb_checkpoint IS NULL AND j.id=? AND j.kind=? AND j.queue=?
			AND j.args=?::jsonb AND j.attempt=? AND j.attempted_at=? AND j.state='running'`,
			op, attempt, string(raw), j.ID, j.Kind, j.Queue, string(j.EncodedArgs), j.Attempt, j.AttemptedAt)
		if err != nil {
			return err
		}
		if err := requireRowsAffected(result, 1, "attach media lookup"); err != nil {
			return err
		}
		if d.album {
			if err := guardMediaWrite(ctx, tx); err != nil {
				return err
			}
		}
		var locked int64
		if err := tx.NewRaw(`UPDATE river_job SET metadata=metadata || '{"media_handoff":true}'::jsonb
			WHERE id=? AND state='running' AND attempt=? AND attempted_at=? AND NOT jsonb_exists(metadata,'cancel_attempted_at')
			RETURNING id`,
			j.ID, j.Attempt, j.AttemptedAt).Scan(ctx, &locked); err != nil {
			return err
		}
		return SettleAttachedMediaLookup(ctx, tx, d.client, op, attempt)
	})
	if err != nil {
		return errors.Join(ErrMediaStorage, err)
	}
	d.moved = true
	return ErrMediaHandoff
}
